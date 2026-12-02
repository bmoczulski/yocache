#!/bin/bash
# Write a self-contained demo script that asks a yocache server, with one curl
# POST /api/v1/sstate/exists, about every sstate object one real build checked.
# The object list is embedded in the generated script (gzip + base64), so it
# runs anywhere with bash, base64, gzip and curl.
#
# Usage: make-exists-demo.sh <data-dir>/yocache.access.jsonl <buildname> > exists-demo.sh
#   <buildname> is the build whose lookups to replay (see the access log's
#   build_name; extract-check-urls.sh prints the latest one).
set -euo pipefail
log=$1 build=$2
paths=$(grep -F "\"build_name\":\"$build\"" "$log" \
	| jq -r 'select(.details.kind=="sstate" and (.type=="artifact.fetched" or .type=="artifact.probed" or .type=="artifact.missed")) | .details.path' \
	| awk '!seen[$0]++')
n=$(printf '%s\n' "$paths" | grep -c .)
[ "$n" -gt 0 ] || { echo "no sstate lookups for build $build in $log" >&2; exit 1; }
echo "embedding $n object paths from build $build" >&2

cat <<'EOF'
#!/bin/bash
# Ask a yocache server, in ONE request, which of a real build's sstate objects
# it has: what bitbake otherwise asks with one HEAD per object.
#
# Usage: ./exists-demo.sh [server-url]     (default http://localhost:16768)
#
# The object paths are embedded below the __PAYLOAD__ line (gzip + base64).
# The request carries the identity machine=curl-demo/buildname=curl-demo, so
# the server's statistics never count it towards a real build.
set -euo pipefail
url=${1:-http://localhost:16768}
body=$(mktemp); trap 'rm -f "$body" "$body.out"' EXIT

# Request body: {"machine":"curl-demo","buildname":"curl-demo","paths":["...", ...]}
{
	printf '{"machine":"curl-demo","buildname":"curl-demo","paths":['
	sed '1,/^__PAYLOAD__$/d' "$0" | base64 -d | gunzip | sed 's/.*/"&"/' | paste -sd, -
	printf ']}'
} > "$body"
n=$(sed '1,/^__PAYLOAD__$/d' "$0" | base64 -d | gunzip | wc -l)
echo "asking $url about $n sstate objects ($(wc -c < "$body") byte request body)"

curl -sS -X POST -H 'Content-Type: application/json' --data-binary @"$body" \
	-o "$body.out" \
	-w 'HTTP %{http_code}  total %{time_total}s  (uploaded %{size_upload} B, answer %{size_download} B)\n' \
	"$url/api/v1/sstate/exists"

found=$(grep -o true "$body.out" | wc -l)
echo "answer: $found of $n present, $((n - found)) missing"
exit 0
__PAYLOAD__
EOF
printf '%s\n' "$paths" | gzip -9 | base64 -w 76
