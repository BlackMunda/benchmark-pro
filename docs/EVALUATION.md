# Evaluation: does BenchmarkPro catch regressions without crying wolf?

All numbers below were measured with the scripts in this repo (`scripts/evaluate.sh`,
`TestEvalServerFalsePositiveRate`); nothing was estimated. Commands to reproduce are at the end.

## 1. Setup

| | |
|---|---|
| Machine | Firecracker microVM, **1 vCPU** (Intel Xeon @ 2.10 GHz), 3.9 GiB RAM, Ubuntu 24.04.5, kernel 6.18 |
| Databases | PostgreSQL 16.15 (stock Ubuntu config: `shared_buffers`=160 MB, `fsync`=on, `synchronous_commit`=on) and SQLite via `mattn/go-sqlite3` v1.14.52 |
| Toolchain | Go 1.22.2, `lib/pq` v1.12.3 |
| Dataset | 10,000 users, 50,000 logs, seed 42 (Zipf-distributed logs per user) |
| Queries | `user_lookup_by_email`, `logs_for_user`, `batch_delete_logs`, `create_user` (`benchmarks.yaml`) |
| Per query | 1 warm-up run (discarded) + 10 measured runs, each in a transaction that is rolled back |
| Rule under test | regression = median is >= 10% slower **and** >= 50 us slower |

**The machine has a single vCPU**, so the benchmark process, the Go runtime's GC and (for Postgres)
the database server all compete for one core. That makes it a noisy host, which is useful for
testing noise handling but means absolute numbers should not be generalised.

## 2. Experiment A: detection vs false alarms (CLI, separate processes)

Method (`scripts/evaluate.sh`): one baseline run on a schema with indexes. Then 10 independent
trials each of (a) **unchanged** code and (b) **regressed** code (all three indexes dropped).
Each saved report is compared to the baseline with the 50 us noise floor off and on, so both
settings judge exactly the same measurements. Threshold 10%.

| Engine | Statistic | Unchanged code flagged, floor off | Unchanged code flagged, floor 50 us | Regressed code flagged |
|---|---|---|---|---|
| SQLite | median | 3/10 | **0/10** | 10/10 |
| SQLite | min | 6/10 | 1/10 | 10/10 |
| PostgreSQL 16 | median | 8/10 | **4/10** | 10/10 |
| PostgreSQL 16 | min | 4/10 | 2/10 | 10/10 |

* **Detection is solid.** Dropping the indexes was flagged in 10/10 trials on both engines, and
  both affected queries (`user_lookup_by_email`, `logs_for_user`) were flagged individually in 10/10.
  Typical sizes: `user_lookup_by_email` +544% (Postgres) / +2813% (SQLite); `logs_for_user` +1330% / +18936%.
* **False alarms are the weak point.** With the noise floor off, 3-8 of 10 clean runs were
  blocked. The floor helps a lot (SQLite 3 -> 0, Postgres 8 -> 4) but does not eliminate them.
* **Neither statistic wins.** `min` is better on Postgres and worse on SQLite; with 10 trials
  per cell the differences are not significant. The default therefore stays `median`.

## 3. Experiment B: the webhook server's own path (50 trials)

The server benchmarks the PR's base commit and head commit in one process. To measure its false-block
rate, `TestEvalServerFalsePositiveRate` runs that exact path on **unchanged** code (base == head)
50 times and applies several thresholds to the same measurements.

| Threshold | median: clean PRs wrongly blocked | min: clean PRs wrongly blocked |
|---|---|---|
| 10% | 14/50 (28%) | 9/50 (18%) |
| 20% | 8/50 (16%) | 7/50 (14%) |
| 30% | 5/50 (10%) | 3/50 (6%) |
| 50% | 3/50 (6%) | 3/50 (6%) |

Latency of a whole PR (clone base + head, warm-up pass, run base, run head): mean **0.78 s**
(min 0.59 s, max 0.99 s) on SQLite in memory.

### What was tried, in order (each step measured, not assumed)

| Step | Change | Clean PRs wrongly blocked (10% threshold) |
|---|---|---|
| 0 | Head benchmarked first, then base | 7/30 (23%), and **every** false alarm was "head slower" |
| 1 | Add one discarded warm-up pass before measuring | 3/30 (10%) in one batch; 14/50 (28%) in a later batch of the same code |
| 2 | ABBA order (base, head, head, base), pool each side | 4/30 (13%) and 6/30 (20%) in two batches: no improvement over step 1, +60% latency. **Reverted.** |

Step 0 showed a one-sided bias: whichever run went first in the process paid cold-start cost
(heap growth, GC pacing, cold caches), so the head was systematically slower. The warm-up
removed that one-sidedness. In the second ABBA batch, 6 trials had a query flagged "slower"
and 6 had a query flagged "faster" on identical code: ordinary session-to-session jitter, not bias.
The same configuration gave 10%, 13%, 20% and 28% across batches, which shows how unstable this
host is and why differences of a few trials should not be over-read.

## 4. Bugs that measurement found

1. `user_lookup_by_email` matched **0 rows**: the generator made `olivia.smith500@...` but the spec looked up `user500@...`. It still "ran", measuring a scan that returned nothing. Fixed (predictable emails) and guarded by `TestSampleSpecQueriesMatchSeedData`.
2. `batch_delete_logs` used a cutoff before any log existed, so it deleted nothing. Fixed (cutoff `2024-10-01`, deletes about a third of the logs); same test.
3. A bare 10% rule flagged identical code: 10 us queries moved 40-80% between runs. This led to the 50 us noise floor.
4. The first Postgres evaluation printed `0/10` for everything because the database had stopped and the script discarded the errors. The script now aborts loudly if a run fails.
5. Real, correct finding: adding indexes made SQLite's bulk `DELETE` 275% slower (index upkeep), and the tool flagged it.

## 5. Requirements vs. measured

| Requirement | Target | Measured | Met? |
|---|---|---|---|
| NFR1: detect a large slowdown | flag a known regression | 10/10 trials, both engines | Yes |
| NFR2: no false alarm on unchanged code | < 5% of clean PRs blocked | 6% at best (threshold >= 30%); 28% at the 10% default on this host | **No** |
| NFR3: PR turnaround | well under the webhook's 10 s window (work is asynchronous anyway) | 0.78 s mean | Yes |
| NFR4: realistic data volume | 10K rows | 10,000 users + 50,000 logs, deterministic | Yes |

## 6. Threats to validity

* **One 1-vCPU VM**, shared with the database server. Noise here is probably worse than on dedicated hardware, so false-alarm rates are likely pessimistic; but this was not measured on other hardware.
* **Synthetic data and four hand-written queries**; microsecond-to-millisecond scale queries are the noisiest kind.
* **Small samples**: 10 trials per cell in Experiment A, 30-50 in B. Differences of a few trials (e.g. median vs min) are not statistically significant.
* The 50 us noise floor and the default statistic were chosen **after** seeing data from this same machine, so they are tuned to it.
* The server runs SQLite only; the Postgres numbers come from the CLI path.
* Not yet exercised against a real GitHub repository (webhook delivery, real token): the server is tested end to end against a local git repository with a fake GitHub.

## 7. Future work this points to

Statistical tests on repeated sessions instead of a single threshold; calibrating threshold and floor per host (`TestEval...` does this); dedicated or pinned CPUs for the benchmark runner; Postgres support in the server.

## 8. Reproduce

```bash
go build -o benchmark-pro ./cmd/benchmark-pro
STAT=median scripts/evaluate.sh sqlite /tmp/eval.db 10
STAT=median scripts/evaluate.sh postgres "postgres://bench:bench@localhost:5432/bench?sslmode=disable" 10
BP_EVAL=1 BP_TRIALS=50 go test ./cmd/benchmark-pro-server -run TestEval -v
scripts/demo.sh sqlite /tmp/demo.db          # three simulated PRs, human-readable
```
