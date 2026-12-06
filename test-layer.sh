#!/bin/bash
# Quick checks of meta-yocache's Python, on the host (no container, no
# bitbake, no network). Run before pushing whenever you add or change layer
# Python code: lib/, tests/, or the bbclass's Python functions.
#
#   1. unit tests in meta-yocache/tests/ (stdlib unittest)
#   2. testdata/yocto/check-sstate-naming.sh: our sstate file naming against
#      every compatible Yocto release (needs an OE-core clone, see that
#      script; skipped with a note when there is none)
#
# ./build.sh runs (1) too, inside the dev container, with the Go tests.
set -euo pipefail
cd "$(dirname "$0")"

echo "== layer unit tests"
python3 -m unittest discover -s meta-yocache/tests -v

echo "== sstate naming vs Yocto releases"
OE_REPO=${OE_REPO:-testdata/yocto/example-project/openembedded-core}
if git -C "$OE_REPO" rev-parse --git-dir >/dev/null 2>&1; then
	OE_REPO=$OE_REPO testdata/yocto/check-sstate-naming.sh
else
	echo "skipped: no OE-core clone at $OE_REPO (set OE_REPO; see testdata/yocto/check-sstate-naming.sh)"
fi
echo "== all passed"
