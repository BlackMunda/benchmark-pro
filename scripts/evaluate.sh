#!/usr/bin/env bash
# Measures regression-detection quality over repeated trials.
#
#   scripts/evaluate.sh sqlite   /tmp/eval.db         [trials]
#   scripts/evaluate.sh postgres "postgres://...."    [trials]
#
# Method: one baseline run (indexed schema). Then N independent trials each of
#  (a) UNCHANGED code  - same schema, nothing a reviewer would call a change
#  (b) REGRESSED code  - indexes dropped (a known, large slowdown)
# Every saved report is compared to the baseline twice, with the noise floor
# off (--min-delta-us 0) and on (the 50us default), so both settings judge
# exactly the same measurements.
set -u
ENGINE=${1:-sqlite}; DSN=${2:-/tmp/benchmark-eval.db}; N=${3:-10}; STAT=${STAT:-median}
BIN=${BIN:-./benchmark-pro}; OUT=${OUT:-/tmp/bp-eval-$ENGINE}; rm -rf "$OUT"; mkdir -p "$OUT"
run() {
  if ! "$BIN" run --init --engine "$ENGINE" --dsn "$DSN" "$@" >/dev/null 2>"$OUT/last-error.txt"; then
    echo "ABORT: benchmark run failed (is the database up?): $(cat "$OUT/last-error.txt")" >&2; exit 1
  fi
}

run --spec examples/benchmarks-indexed.yaml --out "$OUT/baseline.json"
for i in $(seq 1 "$N"); do
  run --spec examples/benchmarks-indexed.yaml --out "$OUT/unchanged-$i.json"
  run --spec examples/benchmarks-noindex.yaml --out "$OUT/regressed-$i.json"
done

flagged() { # scenario floor -> number of trials with at least one regression
  local c=0
  for i in $(seq 1 "$N"); do
    "$BIN" compare --baseline "$OUT/baseline.json" --current "$OUT/$1-$i.json" --min-delta-us "$2" --stat "$STAT" >/dev/null 2>&1
    [ $? -eq 3 ] && c=$((c+1))
  done; echo $c
}
query_flagged() { # scenario floor query -> trials where that query was flagged
  local c=0
  for i in $(seq 1 "$N"); do
    "$BIN" compare --baseline "$OUT/baseline.json" --current "$OUT/$1-$i.json" --min-delta-us "$2" --stat "$STAT" 2>/dev/null \
      | grep -E "^$3 .*REGRESSION" >/dev/null && c=$((c+1))
  done; echo $c
}

echo "engine=$ENGINE trials=$N threshold=10% statistic=$STAT"
printf "%-34s %-18s %-18s\n" "" "noise floor OFF" "noise floor 50us"
printf "%-34s %-18s %-18s\n" "UNCHANGED code flagged (false +)" "$(flagged unchanged 0)/$N" "$(flagged unchanged 50)/$N"
printf "%-34s %-18s %-18s\n" "REGRESSED code flagged (true +)"  "$(flagged regressed 0)/$N" "$(flagged regressed 50)/$N"
printf "%-34s %-18s %-18s\n" "  user_lookup_by_email flagged"   "$(query_flagged regressed 0 user_lookup_by_email)/$N" "$(query_flagged regressed 50 user_lookup_by_email)/$N"
printf "%-34s %-18s %-18s\n" "  logs_for_user flagged"          "$(query_flagged regressed 0 logs_for_user)/$N" "$(query_flagged regressed 50 logs_for_user)/$N"
