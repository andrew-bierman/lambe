#!/bin/sh
# Print the release notes for a version (X.Y.Z, optional leading v). Used by release.yml.
# That is the version's own CHANGELOG.md section when it has one. Otherwise it is every
# [Unreleased] entry that CHANGELOG.md did not hold at the tag before, or the commit
# subjects since that tag when there is no new entry.
set -eu
v=${1:?usage: changelog-section.sh <version>}
v=${v#v}
cd -- "$(dirname -- "$0")/.."

# section <heading>: the body under that "## [heading]"
section() {
	awk -v h="## [$1]" '
		index($0, h) == 1 { on = 1; next }
		on && /^## \[/ { exit }
		on && /^\[[^]]+\]: / { exit }
		on { print }
	' CHANGELOG.md
}

blank() { [ -z "$(printf %s "$1" | tr -d '[:space:]')" ]; }

body=$(section "$v")
if blank "$body"; then
	commit=$(git rev-parse -q --verify "refs/tags/v$v^{commit}" || git rev-parse HEAD)
	prev=$(git describe --tags --abbrev=0 --match 'v[0-9]*' --exclude "v$v" "$commit")
	body=$({ git show "$prev:CHANGELOG.md"; printf '\001\n'; section Unreleased; } | awk '
		# An entry is a "- " line and what is indented under it, up to the next entry or heading.
		function flush() {
			if (entry == "") return
			if (!new) old[entry] = 1
			else if (!(entry in old)) {
				if (heading != "") { print (shown++ ? "\n" : "") heading "\n"; heading = "" }
				print entry
			}
			entry = ""
		}
		/^\001$/ { flush(); new = 1; next }
		/^#/ { flush(); heading = $0; next }
		/^- / { flush(); entry = $0; gap = ""; next }
		/^[[:space:]]*$/ { gap = "\n"; next }
		gap != "" && !/^[[:space:]]/ { flush() }
		entry != "" { entry = entry gap "\n" $0; gap = "" }
		END { flush() }
	')
	blank "$body" && body=$(git log --no-merges --format='- %s' "$prev..$commit")
fi
if blank "$body"; then
	echo "error: nothing to put in the release notes for $v" >&2
	exit 1
fi
printf '%s\n' "$body"
