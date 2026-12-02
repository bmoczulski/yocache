#!/bin/bash
# A/B two (or more) yocache server binaries on the same data and port: for
# each, start it, run replay.sh and sustained.sh against it, stop it
# (SIGTERM, so pending bookkeeping is flushed). They run one after another:
# two servers must never share a data dir.
#
# Usage: ab.sh <label>=<binary> [<label>=<binary> ...]
# Environment: DATA_DIR (required)  PORT [16768]  SERVER_ARGS [--hashequiv-addr "" --evict lru-sstate]
#              URLS [./check-urls.json]  AB_STEPS [replay sustained]
#              replay.sh knobs VUS, RUNS; sustained.sh knobs SUSTAINED_VUS [64], DURATION
#              OUT [bench/results/ab-<ts>]
# The port must be free: stop any server already listening on it first.
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); REPO=$(cd "$HERE/../.." && pwd)
: "${DATA_DIR:?set DATA_DIR=<yocache data dir>}"
PORT=${PORT:-16768}; BASE=http://localhost:$PORT
SERVER_ARGS=${SERVER_ARGS:---hashequiv-addr= --evict lru-sstate}
OUT=${OUT:-$REPO/bench/results/ab-$(date +%Y%m%d-%H%M%S)}
mkdir -p "$OUT"
if curl -sf "$BASE/healthz" >/dev/null; then echo "port $PORT is busy: stop that server first" >&2; exit 1; fi
for spec in "$@"; do
	label=${spec%%=*} bin=${spec#*=}
	# shellcheck disable=SC2086 # SERVER_ARGS is a flag list
	"$bin" --addr ":$PORT" --data-dir "$DATA_DIR" $SERVER_ARGS > "$OUT/$label.server.log" 2>&1 &
	pid=$!
	for _ in $(seq 1 120); do curl -sf "$BASE/healthz" >/dev/null && break; sleep 1; done
	echo "== $label: $bin (pid $pid) $(curl -s "$BASE/version")"
	for step in ${AB_STEPS:-replay sustained}; do
		case $step in
		replay)    OUT=$OUT/$label-replay BASE=$BASE "$HERE/replay.sh" ;;
		# VUS is replay.sh's list of concurrencies; sustained takes one value.
		sustained) OUT=$OUT/$label-sustained BASE=$BASE DB=$DATA_DIR/yocache.db \
		           VUS=${SUSTAINED_VUS:-64} "$HERE/sustained.sh" ;;
		*) echo "unknown step $step" >&2; exit 1 ;;
		esac
	done
	kill -TERM "$pid"; wait "$pid" || true
done
python3 - "$OUT" <<'PYEOF' | tee "$OUT/summary.txt"
import csv, glob, os, statistics, sys
out = sys.argv[1]
print(f"{'server':12s} {'vus':>4s} {'runs':>4s} {'req/s median':>13s} {'p99 ms median':>14s}")
for d in sorted(glob.glob(os.path.join(out, "*-replay"))):
    label = os.path.basename(d)[:-len("-replay")]
    rows = list(csv.DictReader(open(os.path.join(d, "runs.csv"))))
    for v in dict.fromkeys(r["vus"] for r in rows):
        rs = [r for r in rows if r["vus"] == v]
        print(f"{label:12s} {v:>4s} {len(rs):>4d} {statistics.median(float(r['req_per_s']) for r in rs):13.0f}"
              f" {statistics.median(float(r['p99_ms']) for r in rs):14.3f}")
for d in sorted(glob.glob(os.path.join(out, "*-sustained"))):
    label = os.path.basename(d)[:-len("-sustained")]
    r = next(csv.DictReader(open(os.path.join(d, "result.csv"))))
    loss = open(os.path.join(d, "no-loss.txt")).read().strip() if os.path.exists(os.path.join(d, "no-loss.txt")) else ""
    print(f"{label:12s} sustained: {float(r['req_per_s']):.0f} req/s, p99 {r['p99_ms']} ms, failed {r['failed']} | {loss}")
PYEOF
echo "results: $OUT"
