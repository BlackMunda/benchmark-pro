// The webhook server: receives GitHub pull_request events, benchmarks the PR's
// head commit AND its base commit, compares the two, and reports back as a
// commit status + PR comment. A regression sets the status to "failure",
// which branch protection can turn into a blocked merge.
//
// It calls the same spec/runner/dbadapter/compare packages the local CLI
// uses, so a result in CI means the same thing as one on a laptop.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"benchmarkpro/internal/checkout"
	"benchmarkpro/internal/comment"
	"benchmarkpro/internal/compare"
	"benchmarkpro/internal/dbadapter"
	"benchmarkpro/internal/ghclient"
	"benchmarkpro/internal/report"
	"benchmarkpro/internal/runner"
	"benchmarkpro/internal/sampledata"
	"benchmarkpro/internal/spec"
	"benchmarkpro/internal/webhook"
)

const statusContext = "benchmark-pro"
const maxBodyBytes = 1 << 20 // 1 MiB: pull_request payloads are small; refuse anything larger

// errNoSpec means the commit has no benchmarks.yaml at its root.
var errNoSpec = errors.New("no benchmarks.yaml in repo root")

// runError carries the message to show as the commit status when a run fails.
type runError struct {
	status string
	err    error
}

func (e *runError) Error() string { return e.err.Error() }
func (e *runError) Unwrap() error { return e.err }

// Server holds everything the handler needs. Reporter and the fetch functions
// are fields (not hardcoded calls) so tests can substitute fakes.
type Server struct {
	Secret      string
	Reporter    ghclient.Reporter
	WorkDir     string // base dir for per-PR checkouts; defaults to os.TempDir()
	FetchPR     func(ctx context.Context, cloneURL, dir string, prNumber int) error
	FetchCommit func(ctx context.Context, cloneURL, dir, sha string) error
	Compare     compare.Options
}

func NewServer(secret string, reporter ghclient.Reporter) *Server {
	return &Server{
		Secret:      secret,
		Reporter:    reporter,
		WorkDir:     os.TempDir(),
		FetchPR:     checkout.FetchPR,
		FetchCommit: checkout.FetchCommit,
		Compare:     compare.Options{ThresholdPct: compare.DefaultThresholdPct, MinDeltaUS: compare.DefaultMinDeltaUS, Stat: compare.DefaultStat},
	}
}

func (s *Server) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
		if err != nil {
			http.Error(w, "could not read body", http.StatusBadRequest)
			return
		}

		if !webhook.VerifySignature(s.Secret, body, r.Header.Get("X-Hub-Signature-256")) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}

		if r.Header.Get("X-GitHub-Event") != "pull_request" {
			w.WriteHeader(http.StatusOK)
			reply(w, "ignored: not a pull_request event")
			return
		}

		event, err := webhook.ParsePullRequestEvent(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if !event.ShouldRun() {
			w.WriteHeader(http.StatusOK)
			reply(w, fmt.Sprintf("ignored: action %q does not trigger a run", event.Action))
			return
		}

		// Ack immediately — GitHub expects a response within ~10s, and a
		// clone + two benchmark runs can take longer. The real work happens in
		// the background; results land as a status + comment on the PR.
		w.WriteHeader(http.StatusAccepted)
		reply(w, "accepted: benchmark run started")

		go func() {
			if err := s.processEvent(context.Background(), *event); err != nil {
				log.Printf("pull_request #%d (%s): %v", event.Number, event.Repository.FullName, err)
			}
		}()
	}
}

func reply(w http.ResponseWriter, msg string) {
	if _, err := fmt.Fprintln(w, msg); err != nil {
		log.Printf("writing response: %v", err)
	}
}

// runBenchmarks runs the benchmarks.yaml found in dir against a fresh
// in-memory SQLite database (isolated per run, so concurrent webhook
// deliveries never share state) and returns the report.
func runBenchmarks(dir string) (report.Report, error) {
	specPath := filepath.Join(dir, "benchmarks.yaml")
	if _, err := os.Stat(specPath); err != nil {
		return report.Report{}, &runError{"no benchmarks.yaml found in repo root", errNoSpec}
	}
	sp, err := spec.Load(specPath)
	if err != nil {
		return report.Report{}, &runError{"benchmarks.yaml is invalid: " + err.Error(), err}
	}
	if sp.Database.Engine != "sqlite" {
		// Postgres needs a dedicated, isolated database per run; wiring that
		// up for CI is left for a later iteration (see docs/DESIGN.md).
		return report.Report{}, &runError{"server currently only supports engine: sqlite",
			fmt.Errorf("unsupported engine for CI runs: %s", sp.Database.Engine)}
	}

	adapter, err := dbadapter.Open("sqlite", ":memory:")
	if err != nil {
		return report.Report{}, &runError{"internal error: could not open database", err}
	}
	defer func() {
		if err := adapter.Close(); err != nil {
			log.Printf("closing database: %v", err)
		}
	}()

	script, err := os.ReadFile(sp.Database.Schema)
	if err != nil {
		return report.Report{}, &runError{"internal error: could not read schema", err}
	}
	if err := adapter.ExecuteScript(string(script)); err != nil {
		return report.Report{}, &runError{"internal error: schema failed to apply", err}
	}
	if err := adapter.SeedWith(sampledata.DefaultConfig()); err != nil {
		return report.Report{}, &runError{"internal error: seeding failed", err}
	}
	return report.Build(runner.RunAll(adapter, sp, nil), "sqlite"), nil
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// checkoutBase fetches the PR's base commit. It never fails the run: when no
// baseline is possible it returns an empty dir plus a human-readable reason,
// and the comment says so instead of pretending a comparison happened.
func (s *Server) checkoutBase(ctx context.Context, event webhook.PullRequestEvent) (dir string, cleanup func(), note string) {
	cleanup = func() {}
	baseSHA := event.PullRequest.Base.SHA
	if baseSHA == "" {
		return "", cleanup, "the webhook payload had no base commit"
	}
	tmp, err := os.MkdirTemp(s.WorkDir, fmt.Sprintf("bp-base%d-", event.Number))
	if err != nil {
		return "", cleanup, "could not create a checkout directory for the base commit"
	}
	cleanup = func() {
		if err := os.RemoveAll(tmp); err != nil {
			log.Printf("removing %s: %v", tmp, err)
		}
	}
	dir = filepath.Join(tmp, "repo")
	if err := s.FetchCommit(ctx, event.Repository.CloneURL, dir, baseSHA); err != nil {
		log.Printf("fetch base commit: %v", err)
		return "", cleanup, "could not fetch the base commit " + shortSHA(baseSHA)
	}
	return dir, cleanup, ""
}

// measure benchmarks the PR's base commit and head commit, base first, and
// returns both reports (base is nil, with a note, when no baseline is
// possible). Callers should run one discarded warm-up pass first; see
// processEvent.
//
// An ABBA ordering (base, head, head, base, pooling each side) was tried and
// removed: it gave no measurable reduction in false alarms (4/30 vs 3/30) and
// cost about 60% more latency. See docs/EVALUATION.md.
func (s *Server) measure(ctx context.Context, event webhook.PullRequestEvent, headDir string) (base *report.Report, head report.Report, note string, err error) {
	baseDir, cleanup, note := s.checkoutBase(ctx, event)
	defer cleanup()

	if baseDir != "" {
		b, berr := runBenchmarks(baseDir)
		switch {
		case errors.Is(berr, errNoSpec):
			note = "the base branch has no benchmarks.yaml yet"
		case berr != nil:
			log.Printf("baseline run: %v", berr)
			note = "the baseline run failed: " + berr.Error()
		default:
			head, err = runBenchmarks(headDir)
			return &b, head, "", err
		}
	}
	head, err = runBenchmarks(headDir)
	return nil, head, note, err
}

// processEvent does the real work for one PR event. It is a plain function
// (not tied to the HTTP layer) so tests can call it directly.
func (s *Server) processEvent(ctx context.Context, event webhook.PullRequestEvent) error {
	owner := event.Repository.Owner.Login
	repoName := event.Repository.Name
	sha := event.PullRequest.Head.SHA

	setStatus := func(state ghclient.StatusState, desc string) {
		if err := s.Reporter.SetStatus(owner, repoName, sha, state, desc, statusContext); err != nil {
			log.Printf("SetStatus failed: %v", err)
		}
	}

	setStatus(ghclient.StatusPending, "Running benchmarks...")

	dir, err := os.MkdirTemp(s.WorkDir, fmt.Sprintf("bp-pr%d-", event.Number))
	if err != nil {
		setStatus(ghclient.StatusError, "internal error: could not create checkout dir")
		return err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("removing %s: %v", dir, err)
		}
	}()

	headDir := filepath.Join(dir, "head")
	if err := s.FetchPR(ctx, event.Repository.CloneURL, headDir, event.Number); err != nil {
		setStatus(ghclient.StatusError, "could not fetch PR code")
		return fmt.Errorf("fetch PR: %w", err)
	}
	// failRun reports a head-commit run error as the commit status.
	failRun := func(err error) error {
		var re *runError
		if errors.As(err, &re) {
			setStatus(ghclient.StatusError, re.status)
		} else {
			setStatus(ghclient.StatusError, "internal error")
		}
		return fmt.Errorf("benchmark PR head: %w", err)
	}

	// Pass 1 is a warm-up whose numbers are thrown away. Measured on unchanged
	// code, whichever run went first in the process was slower (cold heap and
	// caches), so with head first the PR was wrongly flagged 7 times in 30
	// (docs/EVALUATION.md). Discarding one full pass means both measured runs
	// start from the same warm state. It also validates the spec early.
	if _, err := runBenchmarks(headDir); err != nil {
		return failRun(err)
	}

	baseRep, headRep, note, err := s.measure(ctx, event, headDir)
	if err != nil {
		return failRun(err)
	}
	var res *compare.Result
	if baseRep != nil {
		r := compare.Compare(*baseRep, headRep, s.Compare)
		res = &r
	}

	body := comment.Format(headRep, res, shortSHA(event.PullRequest.Base.SHA), note)
	if err := s.Reporter.PostComment(owner, repoName, event.Number, body); err != nil {
		log.Printf("PostComment failed: %v", err)
	}

	state, desc := comment.Summary(headRep, res)
	setStatus(ghclient.StatusState(state), desc)
	return nil
}
