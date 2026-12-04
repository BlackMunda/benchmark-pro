package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"benchmarkpro/internal/compare"
	"benchmarkpro/internal/ghclient"
)

// fakeReporter records every SetStatus/PostComment call instead of hitting
// the real GitHub API, so tests assert on exactly what would have been sent.
type fakeReporter struct {
	mu       sync.Mutex
	statuses []string // "state: description"
	comments []string
}

func (f *fakeReporter) SetStatus(owner, repo, sha string, state ghclient.StatusState, desc, ctx string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, fmt.Sprintf("%s: %s", state, desc))
	return nil
}

func (f *fakeReporter) PostComment(owner, repo string, pr int, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = append(f.comments, body)
	return nil
}

func (f *fakeReporter) snapshot() (statuses, comments []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.statuses...), append([]string(nil), f.comments...)
}

// waitForFinalStatus polls until the background run has set a non-pending
// status (processEvent runs in a goroutine after the 202).
func waitForFinalStatus(t *testing.T, r *fakeReporter) (statuses, comments []string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		statuses, comments = r.snapshot()
		if n := len(statuses); n >= 2 && !strings.HasPrefix(statuses[n-1], "pending") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for a final status, got %v", statuses)
	return
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// writeFile and mkdirAll fail the test on error: a fixture that silently
// failed to build would make later assertions fail for confusing reasons.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

const testSchema = `
DROP TABLE IF EXISTS logs;
DROP TABLE IF EXISTS users;
CREATE TABLE users (id INTEGER PRIMARY KEY, email VARCHAR(255) NOT NULL, name VARCHAR(100) NOT NULL, created_at TIMESTAMP NOT NULL);
CREATE TABLE logs (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL, message TEXT NOT NULL, created_at TIMESTAMP NOT NULL);
`

// specFor builds a benchmarks.yaml with one benchmark, "count_query".
func specFor(sql string) string {
	return fmt.Sprintf(`version: 1
database:
  engine: sqlite
  dsn: ignored-by-server
  schema: db/schema.sql
benchmarks:
  - name: count_query
    sql: %q
    runs: 5
    warmup: 1
`, sql)
}

const (
	fastSQL = "SELECT COUNT(*) FROM users WHERE id = 1"                  // primary-key lookup: microseconds
	slowSQL = "SELECT COUNT(*) FROM logs WHERE message = 'no-such-text'" // full scan of 50k rows: milliseconds
)

// buildFixtureRepo creates a local repo that behaves like a GitHub repo with
// one open PR (#5). The main branch carries baseSpec (empty = no
// benchmarks.yaml yet, i.e. the PR that introduces benchmarking); the PR head
// carries headSpec. The PR commit is reachable only via refs/pull/5/head, as
// on GitHub.
func buildFixtureRepo(t *testing.T, baseSpec, headSpec string) (repoDir, baseSHA, headSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	gitRun(t, repoDir, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repoDir, "README.md"), "hi\n")
	mkdirAll(t, filepath.Join(repoDir, "db"))
	writeFile(t, filepath.Join(repoDir, "db", "schema.sql"), testSchema)
	if baseSpec != "" {
		writeFile(t, filepath.Join(repoDir, "benchmarks.yaml"), baseSpec)
	}
	gitRun(t, repoDir, "add", ".")
	gitRun(t, repoDir, "commit", "-q", "-m", "base")
	baseSHA = gitRun(t, repoDir, "rev-parse", "HEAD")

	gitRun(t, repoDir, "checkout", "-q", "-b", "feature")
	writeFile(t, filepath.Join(repoDir, "benchmarks.yaml"), headSpec)
	// An unrelated file, so the PR is a real commit even when its spec is
	// identical to the base's (git refuses an empty commit).
	writeFile(t, filepath.Join(repoDir, "CHANGELOG.md"), "a change\n")
	gitRun(t, repoDir, "add", ".")
	gitRun(t, repoDir, "commit", "-q", "-m", "pr change")
	headSHA = gitRun(t, repoDir, "rev-parse", "HEAD")

	gitRun(t, repoDir, "update-ref", "refs/pull/5/head", "feature")
	gitRun(t, repoDir, "checkout", "-q", "main")
	gitRun(t, repoDir, "branch", "-D", "feature")
	return repoDir, baseSHA, headSHA
}

func prPayload(action, repoDir, baseSHA, headSHA string) []byte {
	return []byte(fmt.Sprintf(`{
		"action": %q,
		"number": 5,
		"pull_request": {
			"head": {"sha": %q, "ref": "feature"},
			"base": {"sha": %q, "ref": "main"}
		},
		"repository": {
			"name": "fixture", "full_name": "tester/fixture",
			"clone_url": "file://%s",
			"owner": {"login": "tester"}
		}
	}`, action, headSHA, baseSHA, repoDir))
}

func signedRequest(t *testing.T, url, secret string, body []byte, event string) *http.Request {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("Content-Type", "application/json")
	return req
}

// post sends a request and returns the status code, closing the body.
func post(t *testing.T, req *http.Request) int {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("closing response body: %v", err)
		}
	}()
	return resp.StatusCode
}

// startServer returns a webhook URL backed by a Server using fake reporting.
func startServer(t *testing.T, opts compare.Options) (url string, reporter *fakeReporter) {
	t.Helper()
	reporter = &fakeReporter{}
	srv := NewServer("test-secret", reporter)
	srv.WorkDir = t.TempDir()
	srv.Compare = opts
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	return httpSrv.URL + "/webhook", reporter
}

// The first PR to add benchmarks.yaml: the base branch has none, so there is
// nothing to compare against. It must run, say so, and not invent a verdict.
func TestEndToEndNoBaseline(t *testing.T) {
	repoDir, baseSHA, headSHA := buildFixtureRepo(t, "", specFor(fastSQL))
	url, reporter := startServer(t, compare.Options{ThresholdPct: 10, MinDeltaUS: compare.DefaultMinDeltaUS})

	req := signedRequest(t, url, "test-secret", prPayload("opened", repoDir, baseSHA, headSHA), "pull_request")
	if code := post(t, req); code != http.StatusAccepted {
		t.Fatalf("want 202 Accepted, got %d", code)
	}

	statuses, comments := waitForFinalStatus(t, reporter)
	if statuses[0] != "pending: Running benchmarks..." {
		t.Errorf("first status should be pending, got %q", statuses[0])
	}
	if last := statuses[len(statuses)-1]; !strings.HasPrefix(last, "success:") || !strings.Contains(last, "no baseline") {
		t.Errorf("want a success status that admits there was no baseline, got %q", last)
	}
	if len(comments) != 1 || !strings.Contains(comments[0], "No baseline to compare against") ||
		!strings.Contains(comments[0], "count_query") {
		t.Fatalf("comment should show the query and explain the missing baseline, got %v", comments)
	}
}

// The core V1 behaviour: a PR whose query got much slower must be flagged and
// must set a failing status (what branch protection turns into a blocked merge).
func TestEndToEndRegressionIsFlaggedAndBlocks(t *testing.T) {
	repoDir, baseSHA, headSHA := buildFixtureRepo(t, specFor(fastSQL), specFor(slowSQL))
	url, reporter := startServer(t, compare.Options{ThresholdPct: 10, MinDeltaUS: compare.DefaultMinDeltaUS})

	req := signedRequest(t, url, "test-secret", prPayload("synchronize", repoDir, baseSHA, headSHA), "pull_request")
	if code := post(t, req); code != http.StatusAccepted {
		t.Fatalf("want 202, got %d", code)
	}

	statuses, comments := waitForFinalStatus(t, reporter)
	last := statuses[len(statuses)-1]
	if !strings.HasPrefix(last, "failure:") || !strings.Contains(last, "count_query") {
		t.Fatalf("a regression must set a failing status naming the query, got %q", last)
	}
	if len(comments) != 1 {
		t.Fatalf("want one comment, got %d", len(comments))
	}
	for _, want := range []string{"REGRESSION", "count_query", "Merge blocked", "base commit `" + baseSHA[:7] + "`"} {
		if !strings.Contains(comments[0], want) {
			t.Errorf("comment missing %q:\n%s", want, comments[0])
		}
	}
}

// The same query on both sides must pass. The threshold is raised well above
// any timing jitter so this test cannot flake on a loaded machine.
func TestEndToEndUnchangedPasses(t *testing.T) {
	repoDir, baseSHA, headSHA := buildFixtureRepo(t, specFor(slowSQL), specFor(slowSQL))
	url, reporter := startServer(t, compare.Options{ThresholdPct: 1000})

	req := signedRequest(t, url, "test-secret", prPayload("opened", repoDir, baseSHA, headSHA), "pull_request")
	if code := post(t, req); code != http.StatusAccepted {
		t.Fatalf("want 202, got %d", code)
	}

	statuses, comments := waitForFinalStatus(t, reporter)
	if last := statuses[len(statuses)-1]; !strings.HasPrefix(last, "success:") || !strings.Contains(last, "no regressions") {
		t.Fatalf("unchanged code should pass, got %q", last)
	}
	if strings.Contains(comments[0], "REGRESSION") {
		t.Errorf("unchanged code must not be flagged:\n%s", comments[0])
	}
}

func TestHandlerRejectsBadSignature(t *testing.T) {
	url, _ := startServer(t, compare.Options{})
	req := signedRequest(t, url, "wrong-secret", []byte(`{}`), "pull_request")
	if code := post(t, req); code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", code)
	}
}

func TestHandlerIgnoresNonPullRequestEvents(t *testing.T) {
	url, _ := startServer(t, compare.Options{})
	req := signedRequest(t, url, "test-secret", []byte(`{}`), "ping")
	if code := post(t, req); code != http.StatusOK {
		t.Fatalf("want 200 for an ignored event type, got %d", code)
	}
}

func TestHandlerIgnoresNonTriggeringActions(t *testing.T) {
	url, reporter := startServer(t, compare.Options{})
	payload := prPayload("closed", "/nonexistent", "aaa", "bbb")
	req := signedRequest(t, url, "test-secret", payload, "pull_request")
	if code := post(t, req); code != http.StatusOK {
		t.Fatalf("want 200 for a non-triggering action, got %d", code)
	}
	time.Sleep(100 * time.Millisecond)
	if statuses, _ := reporter.snapshot(); len(statuses) != 0 {
		t.Fatalf("a 'closed' action must not trigger a run, got statuses: %v", statuses)
	}
}
