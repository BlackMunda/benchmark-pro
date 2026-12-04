// Package compare diffs two benchmark reports (a baseline and a current one)
// and decides whether the current one regressed. This is the V1 headline
// feature: "block the merge if a query got more than 10% slower".
//
// It works on report.Report values only — no database, no git, no GitHub —
// so the decision logic can be tested exhaustively on its own.
package compare

import (
	"fmt"
	"sort"

	"benchmarkpro/internal/report"
)

type Verdict string

const (
	Improved   Verdict = "improved"   // faster by at least the threshold
	Unchanged  Verdict = "unchanged"  // within the threshold either way
	Regression Verdict = "regression" // slower by at least the threshold
	New        Verdict = "new"        // in current, no usable baseline to compare
	Removed    Verdict = "removed"    // in baseline, gone from current
	Error      Verdict = "error"      // current run failed to execute
)

// DefaultThresholdPct is the V1 brief's rule: block if slower than 10%.
const DefaultThresholdPct = 10.0

// DefaultMinDeltaUS is the noise floor the CLI and server apply by default.
// Measured, not guessed: on identical code, ~10us queries moved by 40-80%
// between runs (see docs/EVALUATION.md), so a bare percentage rule fires on
// pure jitter. Below 50us absolute change, scheduler and cache noise
// dominate. Tuned on the development machine; raise it for noisier hosts.
const DefaultMinDeltaUS = 50.0

// Stat picks which single number per benchmark is compared.
type Stat string

const (
	StatMedian Stat = "median" // robust to a few slow outliers
	StatMin    Stat = "min"    // timing noise only ever adds time, so the fastest run is the cleanest estimate of true cost
)

// DefaultStat is the statistic used unless asked otherwise. The evidence for
// min over median is mixed: in the server path (base and head in one process)
// min wrongly blocked fewer clean PRs (18% vs 28% at a 10% threshold, 50
// trials); in the CLI path (baseline from an earlier process) it blocked more
// (see docs/EVALUATION.md). Median is the conventional, outlier-robust choice,
// so it stays the default; --stat / STAT selects min.
const DefaultStat = StatMedian

type Options struct {
	// Stat is the per-benchmark statistic compared; default DefaultStat.
	Stat Stat
	// ThresholdPct: a query this many percent slower (or more) is a regression.
	ThresholdPct float64
	// MinDeltaUS is a noise floor: a change smaller than this many microseconds
	// is never called a regression or improvement, whatever its percentage.
	// Without it, a 30µs query that wobbles to 34µs reads as "+13%". Default 0
	// (off) so the plain 10% rule from the brief applies unless you opt in.
	MinDeltaUS float64
}

type Item struct {
	Name       string
	Verdict    Verdict
	BaselineUS float64 // median of the baseline's samples
	CurrentUS  float64 // median of the current samples
	ChangePct  float64 // (current-baseline)/baseline*100; positive = slower
	Note       string  // e.g. the error text for Verdict==Error
}

type Result struct {
	Items        []Item
	ThresholdPct float64
	MinDeltaUS   float64
	Stat         Stat
	Counts       map[Verdict]int
}

// Failed reports whether this comparison should block a merge: any
// regression, or any query that failed to run at all.
func (r Result) Failed() bool {
	return r.Counts[Regression] > 0 || r.Counts[Error] > 0
}

// Passed is the number of queries that did not regress or fail.
func (r Result) Passed() int {
	return len(r.Items) - r.Counts[Regression] - r.Counts[Error] - r.Counts[Removed]
}

// Statistic is the single number compared per benchmark: the median of the
// raw samples. The median, not the mean, because one slow outlier run
// (a GC pause, a noisy neighbour) moves a mean of 10 samples a lot and a
// median barely at all — and a merge gate must not flap on one bad sample.
// Falls back to the stored average for reports that carry no samples.
func Statistic(b report.BenchmarkJSON) float64 {
	if len(b.SamplesUS) == 0 {
		return b.AvgUS
	}
	s := append([]float64(nil), b.SamplesUS...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// statOf returns the benchmark's value under the chosen statistic.
func statOf(b report.BenchmarkJSON, st Stat) float64 {
	if st == StatMin {
		if len(b.SamplesUS) == 0 {
			return b.MinUS
		}
		m := b.SamplesUS[0]
		for _, v := range b.SamplesUS {
			if v < m {
				m = v
			}
		}
		return m
	}
	return Statistic(b)
}

const eps = 1e-9 // float slack so exactly-10% counts as 10%

// Compare matches benchmarks by name and classifies each one.
func Compare(baseline, current report.Report, opt Options) Result {
	if opt.ThresholdPct <= 0 {
		opt.ThresholdPct = DefaultThresholdPct
	}
	if opt.Stat == "" {
		opt.Stat = DefaultStat
	}
	res := Result{ThresholdPct: opt.ThresholdPct, MinDeltaUS: opt.MinDeltaUS, Stat: opt.Stat, Counts: map[Verdict]int{}}

	base := map[string]report.BenchmarkJSON{}
	for _, b := range baseline.Benchmarks {
		base[b.Name] = b
	}
	seen := map[string]bool{}

	for _, cur := range current.Benchmarks {
		seen[cur.Name] = true
		it := Item{Name: cur.Name}

		switch b, ok := base[cur.Name]; {
		case cur.Error != "":
			it.Verdict, it.Note = Error, cur.Error
		case !ok:
			it.Verdict, it.CurrentUS = New, statOf(cur, opt.Stat)
			it.Note = "not in baseline"
		case b.Error != "":
			it.Verdict, it.CurrentUS = New, statOf(cur, opt.Stat)
			it.Note = "baseline run failed, nothing to compare to"
		default:
			it.BaselineUS, it.CurrentUS = statOf(b, opt.Stat), statOf(cur, opt.Stat)
			it.Verdict = classify(it.BaselineUS, it.CurrentUS, opt, &it.ChangePct)
		}
		res.Items = append(res.Items, it)
		res.Counts[it.Verdict]++
	}

	for _, b := range baseline.Benchmarks {
		if !seen[b.Name] {
			it := Item{Name: b.Name, Verdict: Removed, BaselineUS: statOf(b, opt.Stat), Note: "in baseline, not in current"}
			res.Items = append(res.Items, it)
			res.Counts[Removed]++
		}
	}
	return res
}

func classify(baseUS, curUS float64, opt Options, pct *float64) Verdict {
	if baseUS <= 0 {
		return Unchanged // cannot take a percentage of zero
	}
	delta := curUS - baseUS
	*pct = delta / baseUS * 100
	if abs(delta) < opt.MinDeltaUS {
		return Unchanged
	}
	switch {
	case *pct >= opt.ThresholdPct-eps:
		return Regression
	case *pct <= -opt.ThresholdPct+eps:
		return Improved
	}
	return Unchanged
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// OneLine is a short summary for a commit-status description, which GitHub
// truncates at about 140 characters.
func (r Result) OneLine() string {
	if r.Counts[Regression] > 0 {
		worst := Item{}
		for _, it := range r.Items {
			if it.Verdict == Regression && it.ChangePct > worst.ChangePct {
				worst = it
			}
		}
		return fmt.Sprintf("%d regression(s), worst: %s %+.1f%%", r.Counts[Regression], worst.Name, worst.ChangePct)
	}
	if r.Counts[Error] > 0 {
		return fmt.Sprintf("%d query(ies) failed to run", r.Counts[Error])
	}
	return fmt.Sprintf("no regressions (%d improved, %d unchanged)", r.Counts[Improved], r.Counts[Unchanged])
}
