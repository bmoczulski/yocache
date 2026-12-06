#!/bin/bash
# Does yocache.bbclass name sstate objects exactly as every Yocto release it
# declares compatible does? Plain shell + Python: no bitbake, no build, no
# server, no network unless FETCH=1. Runs in seconds.
#
# The batched setscene check (YOCACHE_BATCH_HASHCHECK) names sstate objects
# with _yocache_sstate_relpath, a copy of path logic OE-core keeps inside
# sstate_checkhashes. Should a release ever name objects differently, builds
# would not fail: they would silently rebuild instead of reusing the cache.
# For each release, sstate_naming_oracle.py runs that release's own
# sstate_checkhashes (taken from git) on files named by our copy; it must find
# them all. Run this before declaring a release compatible, and after any
# change to _yocache_sstate_relpath.
#
# Usage: check-sstate-naming.sh
# Environment:
#   OE_REPO   an openembedded-core git clone with the release branches, normal
#             or bare [example-project/openembedded-core]; to make one:
#             git clone --bare https://git.openembedded.org/openembedded-core
#   FETCH     set to 1 to `git fetch` OE_REPO first (needs network)
#   RELEASES  releases to check [LAYERSERIES_COMPAT from meta-yocache's
#             conf/layer-*.inc, plus master]
#   BBCLASS   the yocache.bbclass to check [<repo>/meta-yocache/classes/yocache.bbclass]
# Exit status: 0 all pass, 1 a release names objects differently, 2 can't run.
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); REPO=$(cd "$HERE/../.." && pwd)
OE_REPO=${OE_REPO:-$HERE/example-project/openembedded-core}
BBCLASS=${BBCLASS:-$REPO/meta-yocache/classes/yocache.bbclass}
if [ -z "${RELEASES:-}" ]; then
	RELEASES="$(sed -n 's/^LAYERSERIES_COMPAT\(_yocache\)\? *= *"\(.*\)"/\2/p' "$REPO"/meta-yocache/conf/layer-*.inc | tr '\n' ' ')master"
fi
git -C "$OE_REPO" rev-parse --git-dir >/dev/null 2>&1 \
	|| { echo "no openembedded-core clone at $OE_REPO (set OE_REPO, see the header)" >&2; exit 2; }
[ -f "$BBCLASS" ] || { echo "no $BBCLASS" >&2; exit 2; }
if [ "${FETCH:-}" = 1 ]; then
	if [ "$(git -C "$OE_REPO" rev-parse --is-bare-repository)" = true ]; then
		git -C "$OE_REPO" fetch -q origin '+refs/heads/*:refs/heads/*'
	else
		git -C "$OE_REPO" fetch -q origin
	fi
fi

TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT
fail=0 broken=0
printf '%-11s %-8s %s\n' release result detail
for rel in $RELEASES; do
	ref=
	for r in "origin/$rel" "$rel"; do
		git -C "$OE_REPO" rev-parse -q --verify "$r^{commit}" >/dev/null && { ref=$r; break; }
	done
	if [ -z "$ref" ]; then printf '%-11s %-8s %s\n' "$rel" SKIP "no branch in $OE_REPO"; continue; fi
	src=$TMP/$rel.bbclass
	git -C "$OE_REPO" show "$ref:meta/classes-global/sstate.bbclass" > "$src" 2>/dev/null \
		|| git -C "$OE_REPO" show "$ref:meta/classes/sstate.bbclass" > "$src" 2>/dev/null \
		|| { printf '%-11s %-8s %s\n' "$rel" ERROR "no sstate.bbclass at $ref"; broken=1; continue; }
	set +e
	out=$(python3 "$HERE/sstate_naming_oracle.py" "$src" "$BBCLASS" 2>&1); rc=$?
	set -e
	commit=$(git -C "$OE_REPO" rev-parse --short "$ref")
	case $rc in
	0) printf '%-11s %-8s %s\n' "$rel" PASS "$commit" ;;
	1) printf '%-11s %-8s %s\n' "$rel" FAIL "$commit"; printf '%s\n' "$out" | sed 's/^/            /'; fail=1 ;;
	*) printf '%-11s %-8s %s\n' "$rel" ERROR "$commit: $out"; broken=1 ;;
	esac
done
[ $broken -eq 0 ] || exit 2
exit $fail
