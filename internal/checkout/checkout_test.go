package checkout

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// writeFile fails the test on error: a fixture that silently
// failed to build would make later assertions fail for confusing reasons.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, dir string, args ...string) string {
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
	return string(out)
}

// buildFixtureRepo creates a local repo that behaves like a GitHub repo with
// one open PR: a main branch, a feature commit only reachable via
// refs/pull/<prNumber>/head (exactly how GitHub exposes PR heads), so
// FetchPR has to actually use that ref rather than just cloning main.
func buildFixtureRepo(t *testing.T, prNumber int) (repoDir string, headSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	run(t, repoDir, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repoDir, "README.md"), "main\n")
	run(t, repoDir, "add", ".")
	run(t, repoDir, "commit", "-q", "-m", "initial commit on main")

	run(t, repoDir, "checkout", "-q", "-b", "feature")
	writeFile(t, filepath.Join(repoDir, "benchmarks.yaml"), "version: 1\n")
	run(t, repoDir, "add", ".")
	run(t, repoDir, "commit", "-q", "-m", "feature commit")
	headSHA = run(t, repoDir, "rev-parse", "HEAD")
	headSHA = headSHA[:len(headSHA)-1] // trim trailing newline

	// Expose the feature commit the way GitHub exposes a PR head, and hide
	// the branch itself so a plain clone can't reach it any other way.
	run(t, repoDir, "update-ref", "refs/pull/"+itoa(prNumber)+"/head", "feature")
	run(t, repoDir, "checkout", "-q", "main") // must switch off "feature" before deleting it
	run(t, repoDir, "branch", "-D", "feature")

	return repoDir, headSHA
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func TestFetchPRChecksOutPRHead(t *testing.T) {
	repoDir, headSHA := buildFixtureRepo(t, 7)
	dest := t.TempDir()
	dest = filepath.Join(dest, "checkout") // FetchPR's git clone creates this dir

	if err := FetchPR(context.Background(), "file://"+repoDir, dest, 7); err != nil {
		t.Fatalf("FetchPR failed: %v", err)
	}

	gotSHA := run(t, dest, "rev-parse", "HEAD")
	gotSHA = gotSHA[:len(gotSHA)-1]
	if gotSHA != headSHA {
		t.Fatalf("checked out %s, want PR head %s", gotSHA, headSHA)
	}

	if _, err := os.Stat(filepath.Join(dest, "benchmarks.yaml")); err != nil {
		t.Fatalf("expected benchmarks.yaml from the feature commit to be present: %v", err)
	}
}

func TestFetchPRFailsForUnknownPR(t *testing.T) {
	repoDir, _ := buildFixtureRepo(t, 1)
	dest := filepath.Join(t.TempDir(), "checkout")
	if err := FetchPR(context.Background(), "file://"+repoDir, dest, 999); err == nil {
		t.Fatal("expected an error fetching a PR ref that doesn't exist")
	}
}

// A PR's baseline is its BASE commit, which is usually not the branch tip (the
// base branch may have moved on), so FetchCommit must reach an older commit.
func TestFetchCommitChecksOutExactOlderSHA(t *testing.T) {
	repoDir := t.TempDir()
	run(t, repoDir, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repoDir, "old.txt"), "1\n")
	run(t, repoDir, "add", ".")
	run(t, repoDir, "commit", "-q", "-m", "first")
	first := run(t, repoDir, "rev-parse", "HEAD")
	first = first[:len(first)-1]

	writeFile(t, filepath.Join(repoDir, "new.txt"), "2\n")
	run(t, repoDir, "add", ".")
	run(t, repoDir, "commit", "-q", "-m", "second (tip)")

	dest := filepath.Join(t.TempDir(), "checkout")
	if err := FetchCommit(context.Background(), "file://"+repoDir, dest, first); err != nil {
		t.Fatalf("FetchCommit failed: %v", err)
	}
	got := run(t, dest, "rev-parse", "HEAD")
	if got[:len(got)-1] != first {
		t.Fatalf("checked out %s, want the older commit %s", got, first)
	}
	if _, err := os.Stat(filepath.Join(dest, "old.txt")); err != nil {
		t.Errorf("old.txt should exist at the older commit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "new.txt")); err == nil {
		t.Error("new.txt must not exist: it was added after the requested commit")
	}
}

func TestFetchCommitFailsForUnknownSHA(t *testing.T) {
	repoDir, _ := buildFixtureRepo(t, 1)
	dest := filepath.Join(t.TempDir(), "checkout")
	err := FetchCommit(context.Background(), "file://"+repoDir, dest, "0123456789abcdef0123456789abcdef01234567")
	if err == nil {
		t.Fatal("expected an error for a commit that does not exist")
	}
}
