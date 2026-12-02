#!/bin/bash
# Open-model stress (stress.js): HEAD/GET of real stored blobs plus misses,
# ramping 100 -> 1000 req/s, a 3000 req/s spike, then down (~11.5 min).
# Needs DB=<data-dir>/yocache.db to sample real blob paths. Uploads of 4 MiB
# junk sstate objects (sstate:k6-stress:*) are OFF unless STRESS_UPLOADS=1:
# they stay in the store and, under a quota, evict real sstate.
#
# Environment: BASE [http://localhost:16768]  DB (required)  STRESS_UPLOADS [0]
#              OUT [bench/results/stress-<ts>]
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); REPO=$(cd "$HERE/../.." && pwd)
. "$REPO/bench/lib/env.sh"; . "$HERE/lib.sh"
BASE=${BASE:-http://localhost:16768}; : "${DB:?set DB=<data-dir>/yocache.db}"
OUT=${OUT:-$REPO/bench/results/stress-$(date +%Y%m%d-%H%M%S)}
record_env "$OUT" "$BASE"
cp "$HERE/stress.js" "$OUT/"
sqlite3 -readonly -json "file:$DB?mode=ro" "select kind, path, size from blobs where path not like '%k6-%' order by random() limit 5000" > "$OUT/blobs.json"
k6run "$OUT" stress.js -e BASE="$BASE" -e UPLOADS="${STRESS_UPLOADS:-0}" -e SUMMARY=summary.json | tee "$OUT/k6.txt"
echo "results: $OUT"
