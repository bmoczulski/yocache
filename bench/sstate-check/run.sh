#!/bin/bash
# Measure bitbake's setscene check (BB_HASHCHECK_FUNCTION: "Checking sstate
# mirror object availability") against a yocache server, per variant and
# thread count, repeated RUNS times. See bench/README.md.
#
# Each run is `bitbake -n <TARGET>` (dry run) in one build dir whose own
# SSTATE_DIR stays empty, so every run checks every object against the mirror
# (the summary line must say "Local 0"). Settings go into conf/bench.conf,
# applied with `bitbake -R`, on top of testdata/yocto/example-project/yocache.yml.
#
# Environment (defaults in brackets):
#   YOCACHE_URL  server to measure        [http://localhost:16768]
#   TARGET       bitbake target           [core-image-minimal]
#   VARIANTS     space-separated, from:   [baseline b c b+c]
#                  baseline  stock sstate_checkhashes + Wget
#                  b         YOCACHE_SSTATE_FETCHER=1 (lean per-object HEAD)
#                  c         YOCACHE_BATCH_HASHCHECK=1 (one batched request)
#                  b+c       both
#                  sslcache  baseline with ssl.create_default_context cached
#                  nocheck   baseline with Wget.checkstatus stubbed (no HTTP)
#   THREADS      BB_NUMBER_THREADS list   [16]
#   RUNS         repetitions per cell     [2]
#   BUILD_DIR    reused between runs      [<example-project>/bench-build]
#   OUT          results directory        [bench/results/sstate-check-<timestamp>]
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)
PROJ=$REPO/testdata/yocto/example-project
. "$REPO/bench/lib/env.sh"

YOCACHE_URL=${YOCACHE_URL:-http://localhost:16768}
TARGET=${TARGET:-core-image-minimal}
VARIANTS=${VARIANTS:-baseline b c b+c}
THREADS=${THREADS:-16}
RUNS=${RUNS:-2}
BUILD_DIR=${BUILD_DIR:-$PROJ/bench-build}
OUT=${OUT:-$REPO/bench/results/sstate-check-$(date +%Y%m%d-%H%M%S)}
export KAS_IMAGE_VERSION=${KAS_IMAGE_VERSION:-5.2} KAS_CONTAINER_ENGINE=${KAS_CONTAINER_ENGINE:-podman}

curl -sf "$YOCACHE_URL/healthz" >/dev/null || { echo "yocache not reachable at $YOCACHE_URL" >&2; exit 1; }
record_env "$OUT" "$YOCACHE_URL"
echo "target:      $TARGET" | tee -a "$OUT/env.txt"
mkdir -p "$BUILD_DIR/conf" "$BUILD_DIR/classes"
cp "$HERE/tsrun.py" "$BUILD_DIR/tsrun.py"
cp "$HERE/perfpatch.bbclass" "$HERE/benchtime.bbclass" "$BUILD_DIR/classes/"

variant_conf() {
	case $1 in
	baseline) echo 'YOCACHE_SSTATE_FETCHER = "0"'; echo 'YOCACHE_BATCH_HASHCHECK = "0"' ;;
	b)        echo 'YOCACHE_SSTATE_FETCHER = "1"'; echo 'YOCACHE_BATCH_HASHCHECK = "0"' ;;
	c)        echo 'YOCACHE_SSTATE_FETCHER = "0"'; echo 'YOCACHE_BATCH_HASHCHECK = "1"' ;;
	b+c)      echo 'YOCACHE_SSTATE_FETCHER = "1"'; echo 'YOCACHE_BATCH_HASHCHECK = "1"' ;;
	sslcache|nocheck)
	          echo 'YOCACHE_SSTATE_FETCHER = "0"'; echo 'YOCACHE_BATCH_HASHCHECK = "0"'
	          echo 'INHERIT += "perfpatch"'; echo "PERFPATCH = \"$1\"" ;;
	*) echo "unknown variant $1" >&2; exit 1 ;;
	esac
}

CSV=$OUT/runs.csv
echo "variant,threads,run,check_s,init_plus_check_s,wanted,local,mirrors,missed,server_heads,server_batches,check_chain" > "$CSV"
for t in $THREADS; do
	for run in $(seq 1 "$RUNS"); do
		for v in $VARIANTS; do
			{
				echo "YOCACHE_URL = \"$YOCACHE_URL\""
				echo 'DL_DIR = "${TOPDIR}/downloads"'
				echo 'SSTATE_DIR = "${TOPDIR}/sstate-cache"'
				echo "BB_NUMBER_THREADS = \"$t\""
				variant_conf "$v"
				echo 'INHERIT += "benchtime"'
			} > "$BUILD_DIR/conf/bench.conf"
			heads0=$(metric_sum "$YOCACHE_URL" '^yocache_http_requests_total\{.*method="head"')
			batch0=$(metric_sum "$YOCACHE_URL" '^yocache_http_requests_total\{.*route="POST /api/v1/sstate/exists"')
			log=$OUT/$v-t$t-run$run.log
			(cd "$PROJ" && KAS_BUILD_DIR=$BUILD_DIR ../bin/kas-container-5.2 --runtime-args "--network=host" \
				shell yocache.yml -c "python3 tsrun.py bitbake -R conf/bench.conf -n $TARGET") > "$log" 2>&1 \
				|| { echo "run failed, see $log" >&2; exit 1; }
			heads1=$(metric_sum "$YOCACHE_URL" '^yocache_http_requests_total\{.*method="head"')
			batch1=$(metric_sum "$YOCACHE_URL" '^yocache_http_requests_total\{.*route="POST /api/v1/sstate/exists"')
			python3 - "$log" "$v" "$t" "$run" $((heads1 - heads0)) $((batch1 - batch0)) >> "$CSV" <<'EOF'
import re, sys
log, v, t, run, heads, batches = sys.argv[1:]
marks, summary, check = {}, None, None
for line in open(log, errors="replace"):
    m = re.match(r"\s*([0-9.]+)\s+[0-9.]+\s+(.*)$", line)
    if m:
        marks.setdefault(m.group(2), float(m.group(1)))
    s = re.search(r"Sstate summary: Wanted (\d+) Local (\d+) Mirrors (\d+) Missed (\d+)", line)
    if s:
        summary = s.groups()
    b = re.search(r"BENCH_HASHCHECK ([0-9.]+) s for \d+ tasks via (\S+)", line)
    if b:
        check = b.groups()
start, end = marks.get("Initialising tasks..."), marks.get("Sstate summary:")
if None in (start, end, summary, check):
    sys.exit("no timing/summary in " + log)
print(",".join([v, t, run, check[0], f"{end - start:.3f}", *summary, heads, batches, check[1]]))
EOF
			tail -1 "$CSV"
		done
	done
done

# Aggregate per (variant, threads): min/median/max of the check itself
# (BENCH_HASHCHECK: wall time of BB_HASHCHECK_FUNCTION's main call).
python3 - "$CSV" <<'EOF' | tee "$OUT/summary.txt"
import csv, statistics, sys
rows = list(csv.DictReader(open(sys.argv[1])))
print(f"{'variant':10s} {'threads':>7s} {'runs':>4s} {'check min':>9s} {'median':>8s} {'max':>8s}  wanted/local/mirrors/missed  HEADs/run  batches/run")
cells = {}
for r in rows:
    cells.setdefault((r["variant"], r["threads"]), []).append(r)
for (v, t), rs in cells.items():
    c = [float(r["check_s"]) for r in rs]
    r0 = rs[0]
    print(f"{v:10s} {t:>7s} {len(rs):>4d} {min(c):9.3f} {statistics.median(c):8.3f} {max(c):8.3f}"
          f"  {r0['wanted']}/{r0['local']}/{r0['mirrors']}/{r0['missed']:<14s}"
          f"  {r0['server_heads']:>9s}  {r0['server_batches']:>11s}")
EOF
echo "results: $OUT"
