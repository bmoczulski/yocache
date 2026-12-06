#!/bin/bash
# Keep exactly one GitHub issue per sstate naming problem found by
# testdata/yocto/check-sstate-naming.sh (run by sstate-naming-weekly.yml).
#
# Usage: report-sstate-naming.sh <exit code of the check> <its output file>
# Environment: GH_TOKEN, GH_REPO (gh's own), RUN_URL (link to the run)
#
# The issue is found by its label, never by title. Idempotent by design, since
# it runs every week:
#   check fails, no open issue           -> open one
#   check fails, open issue, same problem -> nothing (no weekly noise)
#   check fails, open issue, new problem  -> update it, comment once
#   check passes, open issue              -> close it with a comment
# "Same problem" compares a fingerprint of which releases fail and which
# names mismatch, with commit hashes removed and paths cut to their file
# name: upstream branches move every week, and the check's temporary
# directory changes every run, without the problem changing. Closing an issue while the check still
# fails means the next run opens a new one: a failing check is not silenced.
# A run that fails without checking any release (no FAIL/ERROR row: e.g. the
# OE-core clone failed) says nothing about naming and leaves the issue alone;
# the workflow run itself still fails.
set -euo pipefail
rc=$1 result=$2
label=sstate-naming-drift
run=${RUN_URL:-}

fingerprint() {
	{ grep -E ' (FAIL|ERROR) |MISMATCH' "$result" || true; } \
		| sed -E 's/\b[0-9a-f]{7,64}\b//g; s#/[^ ]*/([^/ ]+)#\1#g' | sort | sha256sum | cut -c1-16
}

body_file() {  # $1 fingerprint -> issue body in a temp file
	local f; f=$(mktemp)
	{
		echo "<!-- fingerprint: $1 -->"
		echo "\`testdata/yocto/check-sstate-naming.sh\` fails for the releases below. FAIL:"
		echo "yocache.bbclass no longer names sstate objects the way that release's OE-core"
		echo "does, so the batched setscene check (\`YOCACHE_BATCH_HASHCHECK\`) would miss"
		echo "objects that exist; fix \`_yocache_sstate_relpath\`. ERROR: the check can no"
		echo "longer read that release's naming code; fix the check. This issue closes itself"
		echo "once the weekly check passes again."
		echo
		echo "Last checked: $(date -u '+%F %H:%M UTC')${run:+, $run}"
		echo
		echo '```'
		head -c 60000 "$result"
		echo '```'
	} > "$f"
	echo "$f"
}

gh label create "$label" --color d93f0b --force \
	--description "check-sstate-naming.sh fails against OE-core" >/dev/null
issue=$(gh issue list --label "$label" --state open --json number --jq '.[0].number // empty')

if [ "$rc" = 0 ]; then
	if [ -n "$issue" ]; then
		gh issue close "$issue" --comment "The check passes again ($(date -u +%F)${run:+, $run})."
		echo "closed #$issue"
	else
		echo "passes, no open issue"
	fi
	exit 0
fi

if ! grep -qE '^[a-z0-9-]+ +(FAIL|ERROR) ' "$result"; then
	echo "check failed (exit $rc) without checking any release; issue left alone"
	exit 0
fi
fp=$(fingerprint)
if [ -z "$issue" ]; then
	f=$(body_file "$fp")
	gh issue create --label "$label" --title "sstate naming differs from OE-core" --body-file "$f"
	echo "opened an issue (fingerprint $fp)"
elif gh issue view "$issue" --json body --jq .body | grep -q "fingerprint: $fp"; then
	echo "#$issue already describes this failure (fingerprint $fp)"
else
	f=$(body_file "$fp")
	gh issue edit "$issue" --body-file "$f"
	gh issue comment "$issue" --body "The failure changed; the description now shows the current output${run:+ ($run)}."
	echo "updated #$issue (fingerprint $fp)"
fi
