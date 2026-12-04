package compare

import (
	"strings"
	"testing"

	"benchmarkpro/internal/report"
)

// rep builds a report where each benchmark's samples are all the same value,
// so its median is exactly that value (in microseconds).
func rep(pairs ...any) report.Report {
	r := report.Report{SchemaVersion: 1}
	for i := 0; i < len(pairs); i += 2 {
		v := pairs[i+1].(float64)
		r.Benchmarks = append(r.Benchmarks, report.BenchmarkJSON{
			Name: pairs[i].(string), Runs: 5, AvgUS: v, SamplesUS: []float64{v, v, v, v, v},
		})
	}
	return r
}

func find(t *testing.T, res Result, name string) Item {
	t.Helper()
	for _, it := range res.Items {
		if it.Name == name {
			return it
		}
	}
	t.Fatalf("no item named %q in %+v", name, res.Items)
	return Item{}
}

// The three examples straight from the V1 brief's PR-comment mock-up.
func TestBriefExamples(t *testing.T) {
	base := rep("lookup", 45000.0, "delete", 5000000.0, "create", 10000.0)
	cur := rep("lookup", 42000.0, "delete", 5500000.0, "create", 10000.0)
	res := Compare(base, cur, Options{})

	if it := find(t, res, "lookup"); it.Verdict != Unchanged || it.ChangePct > -6.6 || it.ChangePct < -6.8 {
		t.Errorf("lookup 45ms->42ms should be about -6.7%% and not a regression, got %+v", it)
	}
	if it := find(t, res, "delete"); it.Verdict != Regression {
		t.Errorf("delete 5000ms->5500ms is exactly +10%% and the brief calls it a regression, got %+v", it)
	}
	if it := find(t, res, "create"); it.Verdict != Unchanged || it.ChangePct != 0 {
		t.Errorf("create unchanged, got %+v", it)
	}
	if !res.Failed() {
		t.Error("one regression must fail the comparison")
	}
}

func TestThresholdBoundary(t *testing.T) {
	cases := []struct {
		cur  float64
		want Verdict
	}{
		{109.99, Unchanged}, {110, Regression}, {150, Regression},
		{91, Unchanged}, {90, Improved}, {50, Improved}, {100, Unchanged},
	}
	for _, c := range cases {
		res := Compare(rep("q", 100.0), rep("q", c.cur), Options{ThresholdPct: 10})
		if got := res.Items[0].Verdict; got != c.want {
			t.Errorf("100 -> %v: want %s, got %s", c.cur, c.want, got)
		}
	}
}

func TestCustomThreshold(t *testing.T) {
	res := Compare(rep("q", 100.0), rep("q", 130.0), Options{ThresholdPct: 50})
	if res.Items[0].Verdict != Unchanged {
		t.Fatalf("+30%% under a 50%% threshold should pass, got %s", res.Items[0].Verdict)
	}
}

func TestMinDeltaNoiseFloor(t *testing.T) {
	// 30us -> 34us is +13%, but only 4us: below a 10us floor it is noise.
	noisy := Compare(rep("q", 30.0), rep("q", 34.0), Options{MinDeltaUS: 10})
	if noisy.Items[0].Verdict != Unchanged {
		t.Errorf("4us change under a 10us floor should be Unchanged, got %s", noisy.Items[0].Verdict)
	}
	real := Compare(rep("q", 3000.0), rep("q", 3400.0), Options{MinDeltaUS: 10})
	if real.Items[0].Verdict != Regression {
		t.Errorf("400us / +13%% change should still be a regression, got %s", real.Items[0].Verdict)
	}
}

func TestNewAndRemovedBenchmarks(t *testing.T) {
	res := Compare(rep("old", 10.0, "kept", 10.0), rep("kept", 10.0, "added", 10.0), Options{})
	if find(t, res, "added").Verdict != New {
		t.Error("a query missing from the baseline is New")
	}
	if find(t, res, "old").Verdict != Removed {
		t.Error("a query missing from current is Removed")
	}
	if res.Failed() {
		t.Error("new/removed queries alone must not fail the comparison")
	}
}

func TestErroredCurrentFails(t *testing.T) {
	cur := rep("q", 10.0)
	cur.Benchmarks[0].Error = "no such table"
	res := Compare(rep("q", 10.0), cur, Options{})
	if res.Items[0].Verdict != Error || !res.Failed() {
		t.Fatalf("a query that no longer runs must fail, got %+v", res.Items[0])
	}
}

func TestErroredBaselineIsNotARegression(t *testing.T) {
	base := rep("q", 10.0)
	base.Benchmarks[0].Error = "boom"
	res := Compare(base, rep("q", 9999.0), Options{})
	if res.Items[0].Verdict != New || res.Failed() {
		t.Fatalf("no usable baseline means nothing to regress against, got %+v", res.Items[0])
	}
}

func TestZeroBaselineDoesNotDivideByZero(t *testing.T) {
	res := Compare(rep("q", 0.0), rep("q", 5.0), Options{})
	if res.Items[0].Verdict != Unchanged {
		t.Fatalf("got %s", res.Items[0].Verdict)
	}
}

func TestMedianIgnoresOneOutlier(t *testing.T) {
	// One 10x outlier among five samples must not move the compared value.
	b := report.BenchmarkJSON{SamplesUS: []float64{100, 101, 99, 1000, 100}}
	if got := Statistic(b); got != 100 {
		t.Fatalf("median should be 100, got %v", got)
	}
	even := report.BenchmarkJSON{SamplesUS: []float64{1, 2, 3, 4}}
	if got := Statistic(even); got != 2.5 {
		t.Fatalf("even-length median should be 2.5, got %v", got)
	}
}

func TestStatisticFallsBackToAverage(t *testing.T) {
	if got := Statistic(report.BenchmarkJSON{AvgUS: 42}); got != 42 {
		t.Fatalf("got %v", got)
	}
}

func TestOneLine(t *testing.T) {
	bad := Compare(rep("a", 100.0, "b", 100.0), rep("a", 150.0, "b", 120.0), Options{})
	line := bad.OneLine()
	if !strings.Contains(line, "2 regression") || !strings.Contains(line, "a +50.0%") {
		t.Errorf("should name the worst regression, got %q", line)
	}
	good := Compare(rep("a", 100.0), rep("a", 100.0), Options{})
	if !strings.Contains(good.OneLine(), "no regressions") {
		t.Errorf("got %q", good.OneLine())
	}
	if len(bad.OneLine()) > 140 {
		t.Error("must fit GitHub's status description limit")
	}
}

func TestPassedCount(t *testing.T) {
	res := Compare(rep("a", 100.0, "b", 100.0, "c", 100.0), rep("a", 100.0, "b", 200.0, "c", 50.0), Options{})
	if res.Passed() != 2 || res.Counts[Regression] != 1 {
		t.Fatalf("want 2 pass / 1 regression, got %d / %d", res.Passed(), res.Counts[Regression])
	}
}

func withSamples(name string, samples ...float64) report.Report {
	return report.Report{Benchmarks: []report.BenchmarkJSON{{Name: name, Runs: len(samples), SamplesUS: samples, MinUS: samples[0]}}}
}

// Noise only adds time, so min ignores a session where most runs were slowed.
func TestMinStatIgnoresSlowedSamples(t *testing.T) {
	base := withSamples("q", 100, 100, 100, 100, 100)
	noisy := withSamples("q", 100, 300, 300, 300, 300) // one clean run, four disturbed ones
	if got := Compare(base, noisy, Options{Stat: StatMin}).Items[0].Verdict; got != Unchanged {
		t.Errorf("min should see through the disturbed runs, got %s", got)
	}
	if got := Compare(base, noisy, Options{Stat: StatMedian}).Items[0].Verdict; got != Regression {
		t.Errorf("median follows the disturbed runs, got %s", got)
	}
}

func TestMinStatStillCatchesARealRegression(t *testing.T) {
	// Every run got slower (a real change), so even the fastest run moved.
	res := Compare(withSamples("q", 100, 105, 110), withSamples("q", 200, 210, 220), Options{Stat: StatMin})
	if res.Items[0].Verdict != Regression || res.Stat != StatMin {
		t.Fatalf("got %+v", res.Items[0])
	}
}

func TestDefaultStatIsMedian(t *testing.T) {
	if res := Compare(withSamples("q", 1), withSamples("q", 1), Options{}); res.Stat != StatMedian || DefaultStat != StatMedian {
		t.Fatalf("default statistic should be median, got %s", res.Stat)
	}
}
