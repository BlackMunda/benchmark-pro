# BenchmarkPro (Go): Design Document (Weeks 1-2)

This mirrors `docs/DESIGN.md` in the Python version — same architecture, same spec format,
same JSON result schema — with the Go-specific implementation decisions below.

## 1. Goal

See the Python version's DESIGN.md §1. The Go port exists so the team can compare a
Go and a Python implementation of the same benchmark runner, or standardise on Go for the
GitHub webhook service in weeks 3-4.

## 2. Package layout

```mermaid
flowchart LR
    CLI[cmd/benchmark-pro] --> SPEC[spec]
    CLI --> RUN[runner]
    CLI --> CMP[compare]
    CLI --> REP[report]
    SRV[cmd/benchmark-pro-server] --> WH[webhook]
    SRV --> CO[checkout]
    SRV --> GH[ghclient]
    SRV --> CM[comment]
    SRV --> SPEC
    SRV --> RUN
    SRV --> CMP
    SRV --> REP
    CM --> CMP
    RUN --> ADP[dbadapter]
    RUN --> ST[stats]
    ADP --> SD[sampledata]
    ADP --> DB[(SQLite / Postgres)]
    CMP --> REP
```

`internal/` keeps these packages unimportable outside the module. `compare`, `stats`, `spec`,
`webhook` and `comment` do no I/O beyond reading their inputs, which is why they are tested
exhaustively on their own; `dbadapter`, `checkout` and `ghclient` hold all the side effects.

## 3. Dependency choices

The sandbox this was built in only allows outbound access to `github.com` and
`codeload.github.com` for Go — not `proxy.golang.org`, `sum.golang.org` or `gopkg.in`.
`GOPROXY=direct GOSUMDB=off` fetches modules straight from their Git host, so every
dependency had to (a) live on GitHub directly and (b) not pull in a transitive dependency
that doesn't. That ruled out `gopkg.in/yaml.v3` and pure-Go SQLite drivers vendored under
`modernc.org`. Confirm `go build` works the same way on your own network — with normal
proxy access any of those would work too, and there is nothing Go-specific about this
constraint once you're off this sandbox.

| Need | Package | Why this one |
|---|---|---|
| YAML | `github.com/goccy/go-yaml` | Hosted directly on GitHub, no transitive deps off GitHub |
| SQLite | `github.com/mattn/go-sqlite3` | The standard cgo driver; self-contained (bundled C source) |
| Postgres | `github.com/lib/pq` | Pure Go, no cgo, hosted on GitHub |

Both drivers implement `database/sql`, so `internal/dbadapter` is one implementation with an
`engine` switch, rather than two adapter types like the Python version's `SQLiteAdapter` /
`PostgresAdapter`. `%s` in the spec is rewritten per engine: `?` for SQLite, `$1, $2, ...`
for Postgres.

## 4. Measurement method

Same as the Python version: `time.Now()`/`time.Since()` (monotonic in Go) around
execute-and-fetch-all, inside a transaction that is rolled back by default, with 1 warm-up
run discarded before the measured runs. p99 is nearest-rank and equals max at `runs: 10` —
that's correct math, not a bug.

## 5. Result schema

Identical to the Python version's, field for field, except `"python"` becomes `"go_version"`.
This is deliberate: whichever language ends up running in CI, the JSON a baseline comparison
step reads doesn't change.

## 6. Testing

`go vet` is clean, 69 tests pass and `go test -race ./...` is clean. By area:

* **Core (weeks 1-2):** stats math, spec validation (invalid-spec cases), rollback behaviour, a broken
  query not crashing the run, deterministic seeding, and a full CLI run asserting on the JSON it writes.
* **Test data:** counts, determinism, unique emails, valid foreign keys, uneven (Zipf) distribution, and a
  guard that the sample spec's queries actually match rows in the seed data.
* **Comparison:** every verdict, the exact threshold boundary, the noise floor, new / removed / errored
  benchmarks, the median and min statistics, and the three examples from the V1 brief.
* **CLI:** exit codes 0 / 2 / 3, `--threshold`, `--stat`, and `run --baseline`.
* **Webhook and server:** signature accept / reject / tamper, payload parsing including the base commit,
  `git` checkout of a PR ref and of an older commit by SHA, the GitHub client's request shape, and three
  end-to-end scenarios (no baseline, real regression blocked, unchanged passes) using real signed HTTP
  requests, a real local git repository, real SQL and a fake GitHub.

## 6a. Weeks 3-4: GitHub webhook

```mermaid
flowchart TD
    GH[GitHub: PR opened/updated] -->|POST /webhook, signed| H[Handler: verify signature]
    H -->|202 Accepted, then async| P[processEvent]
    P --> ST1[SetStatus: pending]
    P --> FETCH[checkout: PR head + base commit]
    FETCH --> WARM[discarded warm-up pass]
    WARM --> RUNB[benchmark base: spec + schema + seed, in-memory SQLite]
    RUNB --> RUNH[benchmark head: same]
    RUNH --> CMP[compare.Compare: median, 10% threshold, 50us floor]
    CMP --> CMT[comment.Format] --> PC[PostComment]
    CMP --> SUM[comment.Summary] --> ST2[SetStatus: success / failure]
```

**Signature verification (`internal/webhook`).** HMAC-SHA256 over the raw request body,
compared with `hmac.Equal` (constant-time, avoids a timing side-channel). Checked before the
body is parsed or trusted for anything — an unverified payload could otherwise trigger
arbitrary clones and forged-looking comments.

**Why `refs/pull/<N>/head` instead of fetching by SHA.** GitHub always exposes a PR's head
commit under this ref, including PRs from forks where the SHA may not otherwise be reachable
from a plain clone. `internal/checkout` fetches this ref specifically rather than relying on
`git fetch <sha>` (which needs server-side support for fetching arbitrary SHAs that isn't
always enabled).

**Why in-memory SQLite, and why the server refuses Postgres specs.** Each webhook delivery
gets a fresh `:memory:` database, so concurrent PRs never share state and nothing needs
cleanup. Doing the same for Postgres needs either a pooled set of throwaway databases or a
schema-per-run strategy — real infrastructure, not a two-line change — so for now
`processEvent` checks `sp.Database.Engine` and fails clearly rather than quietly running
against a Postgres instance that might be shared across concurrent PRs. That's a deliberate
scope cut, not an oversight, and the README says so.

**Why commit-status API, not Checks API.** The Checks API gives richer UI (collapsible
sections, separate named checks) but requires a GitHub App installation token; the commit
status API works with a plain personal access token, simpler to set up for V1. Both go
through `internal/ghclient.Reporter`, so swapping to Checks later touches one file.

**The 202-then-background pattern.** GitHub expects a webhook response within about 10
seconds; cloning a repo and running benchmarks can take longer. The handler verifies the
signature and parses the event synchronously (fast, worth failing loudly on), then
acknowledges and does the clone/run/report in a goroutine. `processEvent` is a plain function
taking a parsed event, not tied to the HTTP layer, specifically so tests can call it directly
against a local git fixture without a real webhook delivery.

**When there is no baseline.** The first PR that adds `benchmarks.yaml` has no base-branch
benchmarks to compare against. The comment then says "No baseline to compare against" with the
reason, shows raw timings only, and the status is `success`. It never invents a verdict.

## 6b. Weeks 5-6: realistic test data

`internal/sampledata` (named to avoid Go's reserved `testdata` directory, which the toolchain
always excludes from builds) replaces the weeks 1-2 placeholder (1,000 users / 5,000 logs,
flat distribution) with:

- **Scale.** Defaults now 10,000 users / 50,000 logs, per the V1 brief's "insert realistic
  data (10K rows)".
- **Uneven log distribution.** Logs are assigned to users via `math/rand`'s built-in Zipf
  generator rather than `i % users`, so a small number of "active" users account for a
  disproportionate share of logs — closer to real traffic, and it actually changes which
  queries look slow: `logs_for_user` moved from roughly 130µs to the millisecond range once
  the table went from 5K flat rows to 50K Zipf-distributed rows, surfacing a missing-index
  cost the old seed data hid entirely.
- **Still deterministic.** Everything is seeded from a single `int64` (`Config.Seed`,
  default 42) and a fixed reference date (`2025-06-01`, not `time.Now()`) — same seed always
  produces byte-identical rows, verified by `TestGenerateIsDeterministic`.
- **CLI exposure.** `--users`, `--logs`, `--seed` flags let you shrink the dataset for fast
  local iteration or change the seed to test with a different random sample.

## 6c. Baseline comparison (the regression check)

`internal/compare` takes two `report.Report` values and classifies each benchmark, matched by
name, as improved, unchanged, **regression**, new, removed or error. It touches no database,
git or network, so every rule is unit-tested directly (including the three numbers from the
V1 brief: 45 to 42 ms passes, 5000 to 5500 ms is flagged at exactly +10%).

Design decisions and the alternative rejected for each:

* **Baseline = the base commit benchmarked now, not a stored file.** Both runs share a machine
  and a minute, and the base branch's own schema and queries are used. *Rejected:* committing a
  baseline JSON, which goes stale whenever the machine, data or schema changes.
* **Median of the runs, not the mean.** One slow run moves a mean of 10 samples a lot and a median
  barely at all. `--stat min` is available; neither beat the other consistently (EVALUATION.md).
* **Percentage threshold plus an absolute noise floor.** A bare 10% flagged identical code, because
  a 10 us query moves 40-80% between runs. A change under 50 us is never flagged. *Rejected:* a
  percentage alone (measured: 3-8 of 10 clean runs blocked).
* **Warm-up pass before measuring.** Without it the first run in the process was systematically
  slower, so the PR was wrongly flagged (7/30 on unchanged code, always "head slower").
* **ABBA ordering, tried and removed.** No measured benefit, 60% more latency.
* **Exit code 3 for regressions**, distinct from 1 (a query failed) and 2 (bad usage), so CI can tell them apart.
* **A query that no longer runs fails the comparison**; new and removed queries do not.

The honest limit: on a noisy single-core host the 10% rule still blocks clean PRs 6-28% of the
time depending on threshold. `docs/EVALUATION.md` gives the numbers, and the `TestEval...`
measurement lets a team calibrate threshold and floor for its own CI machines.

## 7. Known risks

Same as the Python version's §8, plus: the SQLite driver's cgo dependency means the CLI must
be built with a matching C toolchain for each target platform in CI (a plain
`GOOS=... GOARCH=... go build` will not work for cross-compiling SQLite support).

## 8. Out of scope

* **Postgres in the webhook server.** The CLI supports Postgres; the server refuses
  `engine: postgres` specs with a clear error until there is a plan for isolating concurrent PR
  runs against it.
* **Live GitHub validation.** Everything is tested against a local git repository and a fake
  GitHub; a real webhook delivery with a real token has not been run.
* **Statistical significance testing** over repeated sessions, instead of a single threshold.
* **GitHub Checks API, load testing, query plan analysis, Slack, Jenkins:** V2 items in the original brief.
