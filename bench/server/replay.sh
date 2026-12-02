#!/bin/bash
# Server-side cost of a setscene check: replay one build's sstate lookups
# (check-urls.json from extract-check-urls.sh) at several concurrencies.
#
# Environment: BASE [http://localhost:16768]  URLS [./check-urls.json]
#              VUS list [1 4 16 64]  RUNS [2]  OUT [bench/results/replay-<ts>]
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); REPO=$(cd "$HERE/../.." && pwd)
. "$REPO/bench/lib/env.sh"; . "$HERE/lib.sh"
BASE=${BASE:-http://localhost:16768}; URLS=${URLS:-$HERE/check-urls.json}
VUS=${VUS:-1 4 16 64}; RUNS=${RUNS:-2}
OUT=${OUT:-$REPO/bench/results/replay-$(date +%Y%m%d-%H%M%S)}
record_env "$OUT" "$BASE"
echo "requests:    $(jq length "$URLS") per replay ($(jq '[.[]|select(.hit)]|length' "$URLS") hits) from $URLS" | tee -a "$OUT/env.txt"
cp "$HERE/replay.js" "$OUT/"; cp "$URLS" "$OUT/check-urls.json"
echo "vus,run,requests,req_per_s,avg_ms,med_ms,p95_ms,p99_ms,max_ms,failed" > "$OUT/runs.csv"
for v in $VUS; do for run in $(seq 1 "$RUNS"); do
	k6run "$OUT" replay.js -e BASE="$BASE" -e VUS="$v" -e URLS=check-urls.json -e SUMMARY="summary-v$v-r$run.json" >/dev/null
	echo "$v,$run,$(summary_line "$OUT/summary-v$v-r$run.json")" | tee -a "$OUT/runs.csv"
done; done
echo "results: $OUT"
