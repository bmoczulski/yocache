#!/bin/bash
# Sustained hit load: VUS workers cycle through check-urls.json for DURATION.
# With DB=<data-dir>/yocache.db it also proves no hit was lost: build_downloads
# fetch_count for the replay identity must grow by exactly the number of hits
# sent (the server's /api/build-stats call flushes pending bookkeeping first).
#
# Environment: BASE [http://localhost:16768]  URLS [./check-urls.json]
#              VUS [64]  DURATION [60s]  DB [unset]  OUT [bench/results/sustained-<ts>]
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); REPO=$(cd "$HERE/../.." && pwd)
. "$REPO/bench/lib/env.sh"; . "$HERE/lib.sh"
BASE=${BASE:-http://localhost:16768}; URLS=${URLS:-$HERE/check-urls.json}
VUS=${VUS:-64}; DURATION=${DURATION:-60s}; BUILD=${REPLAY_BUILDNAME:-bench-replay}
OUT=${OUT:-$REPO/bench/results/sustained-$(date +%Y%m%d-%H%M%S)}
record_env "$OUT" "$BASE"
cp "$HERE/replay.js" "$OUT/"; cp "$URLS" "$OUT/check-urls.json"
fetches() { [ -n "${DB:-}" ] && sqlite3 -noheader -list -readonly "file:$DB?mode=ro" \
	"select coalesce(sum(fetch_count),0) from build_downloads where buildname='$BUILD'" || echo 0; }
curl -s "$BASE/api/build-stats/$BUILD" >/dev/null; f0=$(fetches)
k6run "$OUT" replay.js -e BASE="$BASE" -e VUS="$VUS" -e DURATION="$DURATION" -e URLS=check-urls.json -e SUMMARY=summary.json >/dev/null
curl -s "$BASE/api/build-stats/$BUILD" >/dev/null; f1=$(fetches)
echo "requests,req_per_s,avg_ms,med_ms,p95_ms,p99_ms,max_ms,failed" > "$OUT/result.csv"
summary_line "$OUT/summary.json" | tee -a "$OUT/result.csv"
if [ -n "${DB:-}" ]; then
	n=$(jq '.metrics.http_reqs.values.count' "$OUT/summary.json")
	expected=$(python3 -c "import json,sys; u=json.load(open('$OUT/check-urls.json')); n=$n; L=len(u); h=[x['hit'] for x in u]; print(sum(h)*(n//L)+sum(h[:n%L]))")
	echo "hits sent: $expected   fetch_count recorded: $((f1 - f0))   lost: $((expected - (f1 - f0)))" | tee "$OUT/no-loss.txt"
fi
echo "results: $OUT"
