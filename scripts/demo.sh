#!/usr/bin/env bash
# Reproduces the regression-detection demo: three simulated pull requests
# compared against a baseline, on SQLite or Postgres.
#
#   scripts/demo.sh sqlite  /tmp/demo.db
#   scripts/demo.sh postgres "postgres://bench:bench@localhost:5432/bench?sslmode=disable"
set -u
ENGINE=${1:-sqlite}; DSN=${2:-/tmp/benchmark-demo.db}
BIN=${BIN:-./benchmark-pro}; OUT=${OUT:-/tmp/bp-demo}; mkdir -p "$OUT"
run() { "$BIN" run --init --engine "$ENGINE" --dsn "$DSN" "$@" 2>/dev/null; }

echo "== Baseline: main branch, indexes present =="
run --spec examples/benchmarks-indexed.yaml --out "$OUT/baseline.json" | sed -n '1,8p'

echo; echo "== PR 1: drops the indexes (expect REGRESSION, exit 3) =="
run --spec examples/benchmarks-noindex.yaml --baseline "$OUT/baseline.json" --out "$OUT/pr1.json" | sed -n '/Comparison/,$p'
echo "exit code: ${PIPESTATUS[0]}"

echo; echo "== PR 2: no change (expect PASS, exit 0) =="
run --spec examples/benchmarks-indexed.yaml --baseline "$OUT/baseline.json" --out "$OUT/pr2.json" | sed -n '/Comparison/,$p'
echo "exit code: ${PIPESTATUS[0]}"

echo; echo "== PR 3: adds indexes to an unindexed baseline (expect the read queries FASTER) =="
run --spec examples/benchmarks-noindex.yaml --out "$OUT/baseline-noindex.json" >/dev/null
run --spec examples/benchmarks-indexed.yaml --baseline "$OUT/baseline-noindex.json" --out "$OUT/pr3.json" | sed -n '/Comparison/,$p'
echo "exit code: ${PIPESTATUS[0]}"
