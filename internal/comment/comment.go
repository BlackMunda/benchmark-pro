// Package comment formats a benchmark run as GitHub-flavored Markdown for a PR
// comment, and as the one-line description of the commit status.
//
// With a baseline comparison it renders the layout from the V1 brief
// (baseline / new / change per query, then an overall verdict). Without one —
// the first PR to add benchmarks.yaml has nothing to compare against — it
// shows raw timings and says plainly that no regression check was possible.
package comment

import (
	"fmt"
	"strings"

	"benchmarkpro/internal/compare"
	"benchmarkpro/internal/report"
)

func fmtUS(v float64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.2fms", v/1000)
	}
	return fmt.Sprintf("%.1fus", v)
}

var verdictCell = map[compare.Verdict]string{
	compare.Improved:   "✅ faster",
	compare.Unchanged:  "✅ ok",
	compare.Regression: "⚠️ **REGRESSION**",
	compare.New:        "🆕 new",
	compare.Removed:    "➖ removed",
	compare.Error:      "❌ failed to run",
}

// Format renders the PR comment. res is nil when there was no baseline;
// note then explains why (shown to the reader), and baselineRef names the
// commit compared against when there was one.
func Format(rep report.Report, res *compare.Result, baselineRef, note string) string {
	var b strings.Builder
	b.WriteString("## BenchmarkPro Results\n\n")

	if res == nil {
		b.WriteString(fmt.Sprintf("Engine: `%s` · **No baseline to compare against** (%s), so this is this PR's raw timings only — no regression check was possible.\n\n", rep.Engine, note))
		b.WriteString("| Query | Runs | Median | Min | Max | Status |\n|---|---|---|---|---|---|\n")
		for _, bm := range rep.Benchmarks {
			if bm.Error != "" {
				b.WriteString(fmt.Sprintf("| `%s` | %d | - | - | - | ❌ %s |\n", bm.Name, bm.Runs, bm.Error))
				continue
			}
			b.WriteString(fmt.Sprintf("| `%s` | %d | %s | %s | %s | ✅ |\n",
				bm.Name, bm.Runs, fmtUS(compare.Statistic(bm)), fmtUS(bm.MinUS), fmtUS(bm.MaxUS)))
		}
		b.WriteString("\n")
		if anyError(rep) {
			b.WriteString("**Overall: ❌ one or more queries failed to run.**\n")
		} else {
			b.WriteString("**Overall: ✅ all queries ran** (nothing to compare against yet).\n")
		}
		return b.String()
	}

	b.WriteString(fmt.Sprintf("Engine: `%s` · compared against base commit `%s` · regression = **%.0f%%+ slower** (changes under %s are ignored as noise) · compared on the %s of %d runs\n\n",
		rep.Engine, baselineRef, res.ThresholdPct, fmtUS(res.MinDeltaUS), statWords(res.Stat), runsOf(rep)))
	b.WriteString("| Query | Baseline | New | Change | Result |\n|---|---|---|---|---|\n")
	for _, it := range res.Items {
		base, cur, change := "-", "-", "-"
		if it.Verdict != compare.New && it.Verdict != compare.Error {
			base = fmtUS(it.BaselineUS)
		}
		if it.Verdict != compare.Removed && it.Verdict != compare.Error {
			cur = fmtUS(it.CurrentUS)
		}
		if it.Verdict == compare.Improved || it.Verdict == compare.Unchanged || it.Verdict == compare.Regression {
			change = fmt.Sprintf("%+.1f%%", it.ChangePct)
		}
		cell := verdictCell[it.Verdict]
		if it.Verdict == compare.Error {
			cell += ": " + it.Note
		}
		b.WriteString(fmt.Sprintf("| `%s` | %s | %s | %s | %s |\n", it.Name, base, cur, change, cell))
	}
	b.WriteString("\n")

	switch {
	case res.Counts[compare.Regression] > 0:
		b.WriteString(fmt.Sprintf("**Overall: ❌ REGRESSION** — %s. Merge blocked until fixed.\n", res.OneLine()))
	case res.Counts[compare.Error] > 0:
		b.WriteString("**Overall: ❌ one or more queries failed to run.**\n")
	default:
		b.WriteString(fmt.Sprintf("**Overall: ✅ %s.**\n", res.OneLine()))
	}
	return b.String()
}

func statWords(s compare.Stat) string {
	if s == compare.StatMin {
		return "fastest"
	}
	return "median"
}

func runsOf(rep report.Report) int {
	if len(rep.Benchmarks) == 0 {
		return 0
	}
	return rep.Benchmarks[0].Runs
}

func anyError(rep report.Report) bool {
	for _, bm := range rep.Benchmarks {
		if bm.Error != "" {
			return true
		}
	}
	return false
}

// Summary returns the commit status state and its description (GitHub cuts
// the description off at about 140 characters, so it stays short).
func Summary(rep report.Report, res *compare.Result) (state, description string) {
	for _, bm := range rep.Benchmarks {
		if bm.Error != "" {
			return "failure", fmt.Sprintf("%s failed: %s", bm.Name, truncate(bm.Error, 80))
		}
	}
	if res == nil {
		return "success", fmt.Sprintf("%d quer%s ran; no baseline to compare against", len(rep.Benchmarks), plural(len(rep.Benchmarks)))
	}
	if res.Failed() {
		return "failure", truncate(res.OneLine(), 140)
	}
	return "success", truncate(res.OneLine(), 140)
}

func plural(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
