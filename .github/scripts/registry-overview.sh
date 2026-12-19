#!/usr/bin/env bash
#
# Render the container-registry overview page (Docker Hub's "full
# description") to stdout.
#
# No container instructions are maintained here — they are read straight from
# the documentation site, so the two can never drift. This script strips the
# Starlight frontmatter and markup, lifts the settings table out of the server
# configuration page, makes relative links absolute, and wraps the result in
# the framing a registry page needs and the site does not, which lives in
# .github/registry/overview-{header,settings,footer}.md.
#
# The settings table is reshaped on the way through: the site leads with the
# CLI flag, but someone reading this page runs a container and has no notion of
# argv, so the flag is dropped and the environment variable leads. The site's
# table is HTML with markdown cells (a markdown table cell cannot hold the
# lists and paragraphs the descriptions need), which a registry page would
# not render reliably, so each setting becomes a heading of its own instead.
#
set -euo pipefail

root=$(git rev-parse --show-toplevel)
src="$root/site/src/content/docs/docker.md"
cfg="$root/site/src/content/docs/server-configuration.md"
header="$root/.github/registry/overview-header.md"
settings="$root/.github/registry/overview-settings.md"
footer="$root/.github/registry/overview-footer.md"
site_url="https://yocache.dev"

for f in "$src" "$cfg" "$header" "$settings" "$footer"; do
	[ -r "$f" ] || { echo "registry-overview: cannot read $f" >&2; exit 1; }
done

body=$(awk '
	NR == 1 && $0 == "---" { infm = 1; next }
	infm { if ($0 == "---") infm = 0; next }
	{ print }
' "$src")

# One section per <tr> of the site's settings table. The key cell lists
# "- arg", "- env" and "- default" lines; the second cell is the description,
# already markdown, taken verbatim.
table=$(awk '
	function fail(msg) { print "registry-overview: " msg > "/dev/stderr"; bad = 1; exit 1 }
	/^<tr id=/ { inrow = 1; cell = 0; env = ""; def = ""; body = ""; next }
	!inrow { next }
	/^<td/ { cell++; next }
	/^<\/td>/ { next }
	/^<\/tr>/ {
		if (env == "" || def == "") fail("settings row without env or default: " NR)
		printf "### %s\n\nDefault: %s\n%s", env, def, body
		inrow = 0; n++; next
	}
	cell == 1 && /^- env / { env = substr($0, 7); next }
	cell == 1 && /^- default / { def = substr($0, 11); next }
	cell == 2 { body = body $0 "\n" }
	END { if (!bad && n == 0) fail("no settings rows found") }
' "$cfg")

# An in-page anchor (#x, or ./#x) means the page it was written on, which
# differs per source once they are spliced into one registry page — so pin
# each to its own page here, before the sources lose their identity.
pin_anchors() { sed -E "s|\]\((\./)?#|](${site_url}/$1/#|g"; }
body=$(printf '%s\n' "$body" | pin_anchors docker)
table=$(printf '%s\n' "$table" | pin_anchors server-configuration)

out=$(printf '%s\n%s\n\n%s\n\n%s\n\n%s\n' \
	"$(cat "$header")" "$body" "$(cat "$settings")" "$table" "$(cat "$footer")")

# Relative links resolve against the site, not a registry page — absolutise
# them, then refuse to emit anything that still would not resolve off-site.
out=$(printf '%s' "$out" | sed "s#](\.\./#](${site_url}/#g")

if leftover=$(printf '%s' "$out" | grep -oE '\]\([^)]+\)' | grep -vE '^\]\((https?://)'); then
	echo "registry-overview: non-absolute links would break off-site:" >&2
	printf '%s\n' "$leftover" >&2
	exit 1
fi

printf '%s\n' "$out"
