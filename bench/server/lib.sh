# Shared by the bench/server scripts.
K6_IMAGE=${K6_IMAGE:-docker.io/grafana/k6:latest}
# k6run <dir> <script> [podman args, e.g. -e K=V ...]: run k6 with <dir> as cwd;
# -e variables reach the script as __ENV (made explicit: k6 inspect, unlike
# run, would ignore them by default).
k6run() {
	local dir=$1 script=$2; shift 2
	podman run --rm --network=host --userns=keep-id -v "$dir":/k6:Z -w /k6 "$@" "$K6_IMAGE" \
		run --quiet --no-color --include-system-env-vars "$script"
}
# summary_line <summary.json>: rate and latency (ms) from a k6 summary export.
summary_line() {
	jq -r '.metrics as $m | [
		$m.http_reqs.values.count, ($m.http_reqs.values.rate|floor),
		($m.http_req_duration.values.avg*1000|round/1000), ($m.http_req_duration.values.med*1000|round/1000),
		($m.http_req_duration.values["p(95)"]*1000|round/1000), ($m.http_req_duration.values["p(99)"]*1000|round/1000),
		($m.http_req_duration.values.max*1000|round/1000), $m.http_req_failed.values.passes ] | @csv' "$1"
}
