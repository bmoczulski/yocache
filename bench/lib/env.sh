# Sourced by the bench scripts: record_env <outdir> <yocache-url> writes
# env.txt, the facts a measured number is meaningless without.
record_env() {
	local out=$1 url=$2 repo proj
	repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
	proj=$repo/testdata/yocto/example-project
	mkdir -p "$out"
	{
		echo "date:        $(date -Is)"
		echo "host cpu:    $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ //')"
		echo "host cores:  $(nproc)"
		echo "host ram:    $(free -g | awk '/Mem/{print $2" GiB"}')"
		echo "kernel:      $(uname -r)"
		echo "repo:        $(git -C "$repo" rev-parse --short HEAD)$(git -C "$repo" diff --quiet HEAD -- . ':!bench' 2>/dev/null || echo ' +uncommitted changes')"
		echo "bitbake:     $(git -C "$proj/bitbake" describe --always --tags 2>/dev/null || echo n/a)"
		echo "oe-core:     $(git -C "$proj/openembedded-core" log -1 --format='%h %ad' --date=short 2>/dev/null || echo n/a)"
		echo "kas image:   ${KAS_IMAGE_VERSION:-5.2}"
		echo "server:      $url $(curl -s "$url/version" || echo unreachable)"
	} > "$out/env.txt"
	cat "$out/env.txt"
}

# metric_sum <yocache-url> <grep-regex>: sum of all matching /metrics samples;
# 0 when none match yet (a counter appears only once first incremented, and
# grep's "no match" exit would otherwise abort a `set -eo pipefail` caller).
metric_sum() {
	{ curl -s "$1/metrics" | grep -E "$2" || true; } | awk '{s += $NF} END {printf "%d", s}'
}
