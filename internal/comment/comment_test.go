package comment

import (
	"strings"
	"testing"

	"benchmarkpro/internal/compare"
	"benchmarkpro/internal/report"
)

func rep(pairs ...any) report.Report {
	r := report.Report{Engine: "sqlite"}
	for i := 0; i < len(pairs); i += 2 {
		v := pairs[i+1].(float64)
		r.Benchmarks = append(r.Benchmarks, report.BenchmarkJSON{
			Name: pairs[i].(string), Runs: 5, AvgUS: v, MinUS: v, MaxUS: v, SamplesUS: []float64{v, v, v, v, v},
		})
	}
	return r
}

// The three queries from the V1 brief's example comment.
func briefExample() (report.Report, *compare.Result) {
	base := rep("user_lookup", 45000.0, "batch_delete", 5000000.0, "create_user", 10000.0)
	cur := rep("user_lookup", 42000.0, "batch_delete", 5500000.0, "create_user", 10000.0)
	res := compare.Compare(base, cur, compare.Options{ThresholdPct: 10})
	return cur, &res
}

func TestFormatWithComparisonMatchesBriefLayout(t *testing.T) {
	cur, res := briefExample()
	out := Format(cur, res, "abc1234", "")
	for _, want := range []string{
		"## BenchmarkPro Results",
		"| Query | Baseline | New | Change | Result |",
		"`user_lookup` | 45.00ms | 42.00ms | -6.7%",
		"`batch_delete` | 5000.00ms | 5500.00ms | +10.0% | ⚠️ **REGRESSION**",
		"base commit `abc1234`",
		"Overall: ❌ REGRESSION",
		"Merge blocked",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("comment missing %q, got:\n%s", want, out)
		}
	}
}

func TestFormatCleanComparisonPasses(t *testing.T) {
	base := rep("q", 100.0)
	res := compare.Compare(base, rep("q", 100.0), compare.Options{})
	out := Format(rep("q", 100.0), &res, "abc1234", "")
	if !strings.Contains(out, "Overall: ✅") || strings.Contains(out, "Merge blocked") {
		t.Errorf("a clean comparison should pass without blocking, got:\n%s", out)
	}
}

func TestFormatStatesTheRuleItApplied(t *testing.T) {
	cur, res := briefExample()
	res.MinDeltaUS = 50
	out := Format(cur, res, "abc1234", "")
	if !strings.Contains(out, "10%+ slower") || !strings.Contains(out, "under 50.0us are ignored") {
		t.Errorf("comment should state its threshold and noise floor, got:\n%s", out)
	}
}

func TestFormatWithoutBaselineSaysSoAndWhy(t *testing.T) {
	out := Format(rep("q", 100.0), nil, "", "the base branch has no benchmarks.yaml yet")
	for _, want := range []string{"No baseline to compare against", "the base branch has no benchmarks.yaml yet", "no regression check was possible"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "REGRESSION") {
		t.Error("with no baseline the comment must never claim a regression")
	}
}

func TestFormatShowsErroredQueries(t *testing.T) {
	cur := rep("ok", 10.0, "broken", 10.0)
	cur.Benchmarks[1].Error = "no such table: nope"
	res := compare.Compare(rep("ok", 10.0, "broken", 10.0), cur, compare.Options{})
	out := Format(cur, &res, "abc1234", "")
	if !strings.Contains(out, "no such table: nope") || !strings.Contains(out, "failed to run") {
		t.Errorf("errored query not shown, got:\n%s", out)
	}
}

func TestSummary(t *testing.T) {
	cur, res := briefExample()

	if state, desc := Summary(cur, res); state != "failure" || !strings.Contains(desc, "batch_delete") {
		t.Errorf("regression should fail and name the query, got %s / %q", state, desc)
	}

	clean := compare.Compare(rep("q", 100.0), rep("q", 100.0), compare.Options{})
	if state, _ := Summary(rep("q", 100.0), &clean); state != "success" {
		t.Errorf("clean comparison should succeed, got %s", state)
	}

	if state, desc := Summary(rep("q", 100.0), nil); state != "success" || !strings.Contains(desc, "no baseline") {
		t.Errorf("no baseline: success but say so, got %s / %q", state, desc)
	}

	broken := rep("q", 10.0)
	broken.Benchmarks[0].Error = "boom"
	if state, desc := Summary(broken, nil); state != "failure" || !strings.Contains(desc, "q failed") {
		t.Errorf("an errored query must fail even with no baseline, got %s / %q", state, desc)
	}
}

func TestSummaryFitsGitHubLimit(t *testing.T) {
	long := rep("q", 10.0)
	long.Benchmarks[0].Error = strings.Repeat("very long driver error message ", 20)
	_, desc := Summary(long, nil)
	if len(desc) > 140 {
		t.Fatalf("description too long for GitHub's status field: %d chars", len(desc))
	}
}
