// Command benchmark-pro runs database query benchmarks defined in a YAML spec
// and, given a baseline report, flags queries that got slower.
//
// Exit codes: 0 ok · 1 a benchmark failed to run · 2 bad spec/config/flags ·
// 3 at least one regression against the baseline.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"benchmarkpro/internal/compare"
	"benchmarkpro/internal/dbadapter"
	"benchmarkpro/internal/report"
	"benchmarkpro/internal/runner"
	"benchmarkpro/internal/sampledata"
	"benchmarkpro/internal/spec"
)

const (
	exitOK         = 0
	exitBenchError = 1
	exitUsage      = 2
	exitRegression = 3
)

type config struct {
	specPath string
	engine   string
	dsn      string
	out      string
	initDB   bool
	users    int
	logs     int
	seed     int64

	baseline  string  // run + compare: report to compare against
	current   string  // compare: the new report
	threshold float64 // percent slower that counts as a regression
	minDelta  float64 // microsecond noise floor
	stat      string  // statistic compared: min or median
}

func flagSet(c *config, cmd string) *flag.FlagSet {
	def := sampledata.DefaultConfig()
	fs := flag.NewFlagSet("benchmark-pro "+cmd, flag.ContinueOnError)
	if cmd == "run" || cmd == "init-db" {
		fs.StringVar(&c.specPath, "spec", "benchmarks.yaml", "path to spec YAML")
		fs.StringVar(&c.engine, "engine", "", "override spec engine (sqlite|postgres)")
		fs.StringVar(&c.dsn, "dsn", "", "database DSN (or $BENCH_DSN)")
		fs.IntVar(&c.users, "users", def.Users, "number of users to seed")
		fs.IntVar(&c.logs, "logs", def.Logs, "number of logs to seed")
		fs.Int64Var(&c.seed, "seed", def.Seed, "random seed for seed data (same seed = same data)")
	}
	if cmd == "run" {
		fs.StringVar(&c.out, "out", "", "write JSON report to this path")
		fs.BoolVar(&c.initDB, "init", false, "reset + seed the database first")
	}
	if cmd == "run" || cmd == "compare" {
		fs.StringVar(&c.baseline, "baseline", "", "baseline JSON report to compare against")
		fs.Float64Var(&c.threshold, "threshold", compare.DefaultThresholdPct, "percent slower that counts as a regression")
		fs.StringVar(&c.stat, "stat", string(compare.DefaultStat), "statistic compared per query: median (default) or min")
		fs.Float64Var(&c.minDelta, "min-delta-us", compare.DefaultMinDeltaUS, "ignore changes smaller than this many microseconds (noise floor; 0 = off)")
	}
	if cmd == "compare" {
		fs.StringVar(&c.current, "current", "", "new JSON report")
	}
	return fs
}

func fmtUS(v float64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.2fms", v/1000)
	}
	return fmt.Sprintf("%.1fus", v)
}

func formatTable(rep report.Report) string {
	header := fmt.Sprintf("%-26s%5s%11s%11s%11s%11s", "benchmark", "runs", "avg", "min", "max", "p99")
	out := header + "\n" + strings.Repeat("-", len(header))
	for _, b := range rep.Benchmarks {
		if b.Error != "" {
			out += fmt.Sprintf("\n%-26s  ERROR: %s", b.Name, b.Error)
			continue
		}
		out += fmt.Sprintf("\n%-26s%5d%11s%11s%11s%11s",
			b.Name, b.Runs, fmtUS(b.AvgUS), fmtUS(b.MinUS), fmtUS(b.MaxUS), fmtUS(b.P99US))
	}
	return out
}

var verdictLabel = map[compare.Verdict]string{
	compare.Improved:   "FASTER",
	compare.Unchanged:  "ok",
	compare.Regression: "REGRESSION",
	compare.New:        "new",
	compare.Removed:    "removed",
	compare.Error:      "ERROR",
}

func formatComparison(res compare.Result) string {
	header := fmt.Sprintf("%-26s%12s%12s%10s  %s", "benchmark", "baseline", "new", "change", "verdict")
	out := header + "\n" + strings.Repeat("-", len(header))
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
		out += fmt.Sprintf("\n%-26s%12s%12s%10s  %s", it.Name, base, cur, change, verdictLabel[it.Verdict])
		if it.Note != "" {
			out += "  (" + it.Note + ")"
		}
	}
	out += fmt.Sprintf("\n\nResults: %d pass, %d regression (threshold %.0f%% slower, compared on %s of runs)",
		res.Passed(), res.Counts[compare.Regression], res.ThresholdPct, res.Stat)
	if n := res.Counts[compare.Error]; n > 0 {
		out += fmt.Sprintf(", %d failed to run", n)
	}
	if res.Failed() {
		out += "\nOverall: FAIL"
	} else {
		out += "\nOverall: PASS"
	}
	return out
}

func progressBar(done, total int) string {
	const width = 10
	filled := done * width / total
	return fmt.Sprintf("[%s%s] %3d%%", strings.Repeat("█", filled), strings.Repeat("░", width-filled), done*100/total)
}

func fail(format string, a ...any) int {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", a...)
	return exitUsage
}

func connect(c config, sp *spec.Spec) (string, *dbadapter.Adapter, error) {
	engine := c.engine
	if engine == "" {
		engine = sp.Database.Engine
	}
	dsn := c.dsn
	if dsn == "" {
		dsn = os.Getenv("BENCH_DSN")
	}
	if dsn == "" {
		dsn = sp.Database.DSN
	}
	if dsn == "" {
		return "", nil, fmt.Errorf("no database DSN: set database.dsn, --dsn or $BENCH_DSN")
	}
	a, err := dbadapter.Open(engine, dsn)
	return engine, a, err
}

func initDB(a *dbadapter.Adapter, sp *spec.Spec, c config) error {
	if sp.Database.Schema == "" {
		return fmt.Errorf("database.schema is required to initialise the database")
	}
	script, err := os.ReadFile(sp.Database.Schema)
	if err != nil {
		return err
	}
	if err := a.ExecuteScript(string(script)); err != nil {
		return err
	}
	return a.SeedWith(sampledata.Config{Users: c.users, Logs: c.logs, Seed: c.seed})
}

func closeAdapter(a *dbadapter.Adapter) {
	if err := a.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: closing database: %v\n", err)
	}
}

func (c config) compareOptions() (compare.Options, error) {
	st := compare.Stat(c.stat)
	if st != compare.StatMin && st != compare.StatMedian {
		return compare.Options{}, fmt.Errorf("--stat must be min or median, got %q", c.stat)
	}
	return compare.Options{ThresholdPct: c.threshold, MinDeltaUS: c.minDelta, Stat: st}, nil
}

func run(c config) int {
	sp, err := spec.Load(c.specPath)
	if err != nil {
		return fail("%v", err)
	}
	var baseline report.Report
	opts, err := c.compareOptions()
	if err != nil {
		return fail("%v", err)
	}
	if c.baseline != "" { // fail on a bad baseline path before spending time benchmarking
		if baseline, err = report.Load(c.baseline); err != nil {
			return fail("loading baseline: %v", err)
		}
	}
	engine, a, err := connect(c, sp)
	if err != nil {
		return fail("%v", err)
	}
	defer closeAdapter(a)

	if c.initDB {
		if err := initDB(a, sp, c); err != nil {
			return fail("%v", err)
		}
	}

	fmt.Fprintf(os.Stderr, "Running %d benchmark(s) on %s...\n", len(sp.Benchmarks), engine)
	done := 0
	results := runner.RunAll(a, sp, func(b spec.Benchmark) {
		fmt.Fprintf(os.Stderr, "%s  %s\n", progressBar(done, len(sp.Benchmarks)), b.Name)
		done++
	})
	fmt.Fprintf(os.Stderr, "%s  done\n\n", progressBar(len(sp.Benchmarks), len(sp.Benchmarks)))

	rep := report.Build(results, engine)
	fmt.Println(formatTable(rep))

	if c.out != "" {
		if err := report.Write(rep, c.out); err != nil {
			return fail("%v", err)
		}
		fmt.Printf("\nResults written to %s\n", c.out)
	}

	code := exitOK
	for _, b := range rep.Benchmarks {
		if b.Error != "" {
			code = exitBenchError
		}
	}
	if c.baseline != "" {
		res := compare.Compare(baseline, rep, opts)
		fmt.Printf("\nComparison against %s:\n%s\n", c.baseline, formatComparison(res))
		if res.Counts[compare.Regression] > 0 {
			code = exitRegression
		}
	}
	return code
}

func runCompare(c config) int {
	if c.baseline == "" || c.current == "" {
		return fail("compare needs --baseline and --current")
	}
	base, err := report.Load(c.baseline)
	if err != nil {
		return fail("loading baseline: %v", err)
	}
	cur, err := report.Load(c.current)
	if err != nil {
		return fail("loading current: %v", err)
	}
	opts, err := c.compareOptions()
	if err != nil {
		return fail("%v", err)
	}
	res := compare.Compare(base, cur, opts)
	fmt.Println(formatComparison(res))
	switch {
	case res.Counts[compare.Regression] > 0:
		return exitRegression
	case res.Counts[compare.Error] > 0:
		return exitBenchError
	}
	return exitOK
}

func runInitDB(c config) int {
	sp, err := spec.Load(c.specPath)
	if err != nil {
		return fail("%v", err)
	}
	_, a, err := connect(c, sp)
	if err != nil {
		return fail("%v", err)
	}
	defer closeAdapter(a)
	if err := initDB(a, sp, c); err != nil {
		return fail("%v", err)
	}
	fmt.Printf("Database reset and seeded (%d users, %d logs, seed %d).\n", c.users, c.logs, c.seed)
	return exitOK
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: benchmark-pro <run|compare|init-db> [flags]")
		os.Exit(exitUsage)
	}
	cmd, rest := os.Args[1], os.Args[2:]

	var c config
	fs := flagSet(&c, cmd)
	if cmd != "run" && cmd != "compare" && cmd != "init-db" {
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", cmd)
		os.Exit(exitUsage)
	}
	if err := fs.Parse(rest); err != nil {
		os.Exit(exitUsage)
	}

	switch cmd {
	case "run":
		os.Exit(run(c))
	case "compare":
		os.Exit(runCompare(c))
	default:
		os.Exit(runInitDB(c))
	}
}
