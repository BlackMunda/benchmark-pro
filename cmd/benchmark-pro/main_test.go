package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCLIRunEndToEnd builds the binary and runs it against a temp SQLite DB,
// exercising spec loading, DB init, seeding, benchmarking, and the JSON report.
func TestCLIRunEndToEnd(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "benchmark-pro")
	build := exec.Command("go", "build", "-o", binPath, ".")
	build.Env = os.Environ()
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}

	outJSON := filepath.Join(dir, "results.json")
	dsn := filepath.Join(dir, "t.db")
	cmd := exec.Command(binPath, "run", "--spec", "../../benchmarks.yaml",
		"--dsn", dsn, "--init", "--out", outJSON)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, out)
	}

	data, err := os.ReadFile(outJSON)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		SchemaVersion int `json:"schema_version"`
		Benchmarks    []struct {
			Name      string    `json:"name"`
			SamplesUS []float64 `json:"samples_us"`
			MinUS     float64   `json:"min_us"`
			AvgUS     float64   `json:"avg_us"`
			MaxUS     float64   `json:"max_us"`
		} `json:"benchmarks"`
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.SchemaVersion != 1 {
		t.Fatalf("want schema_version 1, got %d", rep.SchemaVersion)
	}
	want := map[string]bool{"user_lookup_by_email": true, "logs_for_user": true,
		"batch_delete_logs": true, "create_user": true}
	if len(rep.Benchmarks) != len(want) {
		t.Fatalf("want %d benchmarks, got %d", len(want), len(rep.Benchmarks))
	}
	for _, b := range rep.Benchmarks {
		if !want[b.Name] {
			t.Errorf("unexpected benchmark: %s", b.Name)
		}
		if len(b.SamplesUS) != 10 {
			t.Errorf("%s: want 10 samples, got %d", b.Name, len(b.SamplesUS))
		}
		if !(b.MinUS <= b.AvgUS && b.AvgUS <= b.MaxUS) {
			t.Errorf("%s: min/avg/max out of order: %v/%v/%v", b.Name, b.MinUS, b.AvgUS, b.MaxUS)
		}
	}
}

func TestCLIMissingSpecExits2(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "benchmark-pro")
	build := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	cmd := exec.Command(binPath, "run", "--spec", filepath.Join(dir, "missing.yaml"))
	err := cmd.Run()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("want exit code 2, got err=%v", err)
	}
}

// writeReport saves a minimal report whose single benchmark "q" has a median
// of medianUS, in the JSON format the CLI reads back as a baseline.
func writeReport(t *testing.T, dir, name string, medianUS float64) string {
	t.Helper()
	body := fmt.Sprintf(`{"schema_version":1,"engine":"sqlite","benchmarks":[
	  {"name":"q","runs":3,"warmup":1,"avg_us":%[1]v,"min_us":%[1]v,"max_us":%[1]v,"p99_us":%[1]v,
	   "samples_us":[%[1]v,%[1]v,%[1]v]}]}`, medianUS)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "benchmark-pro")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	return bin
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("not an exit error: %v", err)
	}
	return ee.ExitCode()
}

// The exit codes are the contract CI scripts rely on:
// 0 ok, 2 bad usage, 3 regression.
func TestCompareExitCodes(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	base := writeReport(t, dir, "base.json", 10000)

	cases := []struct {
		name    string
		current float64
		args    []string
		want    int
		inOut   string
	}{
		{"slower than 10% is a regression", 12000, nil, 3, "REGRESSION"},
		{"within the threshold passes", 10500, nil, 0, "Overall: PASS"},
		{"faster passes", 5000, nil, 0, "FASTER"},
		{"custom threshold lets a 20% slowdown through", 12000, []string{"--threshold", "50"}, 0, "Overall: PASS"},
	}
	for _, c := range cases {
		cur := writeReport(t, dir, "cur.json", c.current)
		args := append([]string{"compare", "--baseline", base, "--current", cur}, c.args...)
		out, err := exec.Command(bin, args...).CombinedOutput()
		if got := exitCode(t, err); got != c.want {
			t.Errorf("%s: want exit %d, got %d\n%s", c.name, c.want, got, out)
		}
		if !strings.Contains(string(out), c.inOut) {
			t.Errorf("%s: output should contain %q, got:\n%s", c.name, c.inOut, out)
		}
	}
}

func TestCompareNeedsBothReports(t *testing.T) {
	bin := buildBinary(t)
	err := exec.Command(bin, "compare", "--baseline", "only-one.json").Run()
	if got := exitCode(t, err); got != 2 {
		t.Fatalf("missing --current should be a usage error (2), got %d", got)
	}
}

// run --baseline: the same sample spec against its own earlier report must
// not regress once the noise floor is applied, and a missing baseline file
// must fail before any benchmarking happens.
func TestRunWithBaselineFlag(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	dsn := filepath.Join(dir, "t.db")
	base := filepath.Join(dir, "base.json")

	first := exec.Command(bin, "run", "--spec", "../../benchmarks.yaml", "--dsn", dsn, "--init", "--out", base)
	if out, err := first.CombinedOutput(); err != nil {
		t.Fatalf("baseline run failed: %v\n%s", err, out)
	}

	missing := exec.Command(bin, "run", "--spec", "../../benchmarks.yaml", "--dsn", dsn, "--baseline", filepath.Join(dir, "nope.json"))
	if got := exitCode(t, missing.Run()); got != 2 {
		t.Errorf("a missing baseline file should be a usage error (2), got %d", got)
	}

	// A generous threshold so this stays stable on a loaded machine; the
	// point is that the wiring works and the comparison section is printed.
	second := exec.Command(bin, "run", "--spec", "../../benchmarks.yaml", "--dsn", dsn, "--init",
		"--baseline", base, "--threshold", "1000")
	out, err := second.CombinedOutput()
	if got := exitCode(t, err); got != 0 {
		t.Fatalf("want exit 0, got %d\n%s", got, out)
	}
	if !strings.Contains(string(out), "Comparison against") || !strings.Contains(string(out), "Results: 4 pass") {
		t.Errorf("expected a comparison section with 4 passes, got:\n%s", out)
	}
}

func TestCompareRejectsUnknownStat(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	r := writeReport(t, dir, "r.json", 100)
	err := exec.Command(bin, "compare", "--baseline", r, "--current", r, "--stat", "mean").Run()
	if got := exitCode(t, err); got != 2 {
		t.Fatalf("an unknown --stat is a usage error (2), got %d", got)
	}
}
