#!/bin/bash
# Extract the sstate lookups one build made (its setscene check, if the build
# was a `bitbake -n` dry run such as bench/sstate-check/run.sh does) from a
# yocache access log, as the request list replay.js/sustained.js send.
#
# Usage: extract-check-urls.sh <data-dir>/yocache.access.jsonl [buildname] > check-urls.json
#   buildname defaults to the build of the log's last sstate entry.
set -euo pipefail
log=$1
# head exits after one line, so tac/jq die of SIGPIPE: not an error here.
build=${2:-$(tac "$log" | jq -r 'select(.details.kind=="sstate" and .details.build_name) | .details.build_name' 2>/dev/null | head -1 || true)}
echo "build: $build" >&2
grep -F "\"build_name\":\"$build\"" "$log" | jq -c --arg b "$build" 'select(.details.build_name==$b and .details.kind=="sstate"
    and (.type=="artifact.fetched" or .type=="artifact.probed" or .type=="artifact.missed"))
  | {k: .details.kind, p: .details.path, hit: (.type!="artifact.missed")}' | jq -s -c .
