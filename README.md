# BenchmarkPro

Automatically benchmark database queries on every pull request, compare them to the base
branch, and fail the PR's status check when a query gets meaningfully slower.

```
PR opened/updated -> webhook -> benchmark base commit + PR commit -> compare -> PR comment + status check
```

## Status

| V1 deliverable | Status |
|---|---|
| Benchmark framework (YAML spec, runner, avg/min/max/p99/stdev) | Done |
| GitHub webhook (signature check, PR checkout) | Done, tested against a local git repo + fake GitHub; **not yet against a live repo** |
| Test data generator (10K users / 50K logs, deterministic, Zipf) | Done |
| Query timing | Done (SQLite and PostgreSQL 16) |
| Baseline comparison (regression if >= 10% slower) | Done |
| GitHub comment with results | Done |
| GitHub status check (success / failure) | Done; a regression sets `failure` |
| CLI for local testing | Done (progress bar, `N pass, M regression`, exit codes) |
| Tested on real PRs | **Not done** |
| Server support for PostgreSQL | Not done (CLI supports it) |

Measured behaviour, including where it falls short, is in [`docs/EVALUATION.md`](docs/EVALUATION.md).
**Read its false-alarm numbers before turning this into a required check:** on a noisy host the
default 10% rule blocked clean PRs 6-28% of the time.

## Quick start

```bash
go build -o benchmark-pro ./cmd/benchmark-pro
./benchmark-pro run --init --out baseline.json          # SQLite, no setup
# ...change the schema or a query, then:
./benchmark-pro run --init --baseline baseline.json     # compare; exit code 3 on regression
go test ./...
```

Needs Go 1.22+ and gcc (the SQLite driver uses cgo). See `scripts/demo.sh` for three simulated PRs.

### PostgreSQL

```bash
docker compose up -d
./benchmark-pro run --init --engine postgres \
  --dsn "postgres://bench:bench@localhost:5433/bench?sslmode=disable" --out baseline.json
```

## CLI

| Command | Purpose |
|---|---|
| `benchmark-pro run` | Run every benchmark; print a table; `--out` writes JSON; `--baseline` compares afterwards |
| `benchmark-pro compare --baseline a.json --current b.json` | Compare two saved reports |
| `benchmark-pro init-db` | Reset the schema and load seed data |

| Flag | Default | Meaning |
|---|---|---|
| `--spec` | `benchmarks.yaml` | Query spec |
| `--engine`, `--dsn` | from spec / `$BENCH_DSN` | `sqlite` or `postgres` |
| `--users`, `--logs`, `--seed` | 10000, 50000, 42 | Seed data (same seed = same data) |
| `--threshold` | 10 | A query this many percent slower is a regression |
| `--min-delta-us` | 50 | Ignore changes smaller than this (noise floor, microseconds; 0 = off) |
| `--stat` | median | Statistic compared per query: `median` or `min` |

**Exit codes:** `0` ok · `1` a benchmark failed to run · `2` bad spec/flags · `3` regression.

Example output:

```
benchmark                     baseline         new    change  verdict
user_lookup_by_email            12.1us     352.4us  +2813.3%  REGRESSION
logs_for_user                   10.9us      2.08ms +18936.4%  REGRESSION
batch_delete_logs              46.30ms     10.80ms    -76.7%  FASTER

Results: 2 pass, 2 regression (threshold 10% slower, compared on median of runs)
Overall: FAIL
```

## Webhook server

```bash
go build -o benchmark-pro-server ./cmd/benchmark-pro-server
WEBHOOK_SECRET=... GITHUB_TOKEN=... ./benchmark-pro-server
```

| Variable | Required | Meaning |
|---|---|---|
| `WEBHOOK_SECRET` | yes | Must match the secret on the GitHub webhook |
| `GITHUB_TOKEN` | yes | Token allowed to set commit statuses and comment |
| `PORT` | no (8080) | HTTP port |
| `WORKDIR` | no (OS temp) | Where PRs are checked out |
| `THRESHOLD_PCT`, `MIN_DELTA_US`, `STAT` | no (10, 50, median) | Same as the CLI flags |

For each `opened` / `synchronize` / `reopened` PR event it: verifies the HMAC signature, replies
`202`, sets status `pending`, checks out the PR head (`refs/pull/N/head`) and its **base commit**,
runs a discarded warm-up pass, benchmarks base then head against fresh in-memory SQLite
databases, compares, posts a comment, and sets `success` / `failure`.

If the base branch has no `benchmarks.yaml` yet (the first PR that adds benchmarking) there is
nothing to compare against: the comment says so, no regression is claimed, and the status is `success`.

**Setup:** deploy it where GitHub can reach it (for local testing use smee.io or `ngrok http 8080`);
add a webhook (Settings -> Webhooks) with content type `application/json`, your secret, and the
"Pull requests" event; for blocking merges, make the `benchmark-pro` status required under branch protection.

## Writing benchmarks (`benchmarks.yaml`)

Use `%s` placeholders for every engine; they are rewritten per engine.

| Field | Default | Meaning |
|---|---|---|
| `name` | required | Unique id; baseline matching is by name |
| `sql`, `params` | required, `[]` | Query and its parameters |
| `runs`, `warmup` | 10, 1 | Measured runs / discarded runs |
| `rollback` | true | Roll back each run so writes never persist |

## Layout

```
cmd/benchmark-pro/          CLI                          cmd/benchmark-pro-server/   webhook service
internal/spec               YAML spec loading            internal/compare            baseline comparison
internal/dbadapter          SQLite + Postgres, timing    internal/report             JSON result format
internal/runner, stats      run + summarise              internal/sampledata         seed data generator
internal/webhook            signature + payload          internal/checkout           git fetch of a PR / commit
internal/ghclient           GitHub API client            internal/comment            PR comment formatting
examples/, scripts/         demo + evaluation            docs/                       DESIGN.md, EVALUATION.md
```

## Tests

```bash
go test ./...                 # 69 tests; -race is clean
BP_EVAL=1 go test ./cmd/benchmark-pro-server -run TestEval -v   # optional false-alarm measurement
```

`TestEndToEnd*` send real signed HTTP requests, clone a real local git repository's PR ref,
run real SQL, and check the comment and status; only GitHub itself is faked.

## Known limitations

* Not exercised against a live GitHub repository.
* False alarms on noisy hosts (see `docs/EVALUATION.md`); threshold and noise floor were tuned on one machine.
* The server runs SQLite only.
* One `benchmarks.yaml` per repository root; benchmarks are matched by name.
