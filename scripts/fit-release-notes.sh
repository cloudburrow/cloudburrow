#!/bin/sh
# Fit unwrapped release notes into a byte budget (#3259).
#
#   sh scripts/fit-release-notes.sh <bytes> <changelog-url> < section.md > fitted.md
#
# A GitHub release body holds at most 125,000 characters. v1.0.0's
# CHANGELOG.md section had 300 entries (about 197 KB), and release.yml's
# "Create the release" failed with "body is too long" after the binaries
# were built, signed and notarized. scripts/scheduled-release.sh already
# trims the notes it writes into a tag; a hand-written CHANGELOG.md section
# wins over those (scripts/release-notes.sh), so release.yml fits it here.
#
# The input is one line an entry (scripts/unwrap-markdown.sh). Within
# <bytes>, it keeps as many entries as fit, in order, each heading only
# with an entry under it, and ends with a line saying how many more there
# are and linking <changelog-url>, which has them all. Input that already
# fits is copied unchanged. Bytes, not characters: a character is at least
# one byte, so a body within the budget in bytes is within it in characters.

set -eu

[ $# -eq 2 ] || { echo "usage: fit-release-notes.sh <bytes> <changelog-url>" >&2; exit 2; }
max="$1"
link="$2"
case "${max}" in '' | *[!0-9]*) echo "fit-release-notes.sh: '${max}' is not a byte count" >&2; exit 2 ;; esac

in="$(mktemp)"
trap 'rm -f "${in}"' EXIT
cat > "${in}"

if [ "$(wc -c < "${in}" | tr -d ' ')" -le "${max}" ]; then
	cat "${in}"
	exit 0
fi

# Room for the closing line: its count is at most a few digits.
more_fixed="This release has  more entries than fit in a GitHub release's notes; [CHANGELOG.md](${link}) has them all."
budget=$((max - ${#more_fixed} - 16))
[ "${budget}" -gt 0 ] || budget=0

LC_ALL=C awk -v max="${budget}" -v link="${link}" '
	/^#+ / { head = $0; next }
	/^[[:space:]]*$/ { next }
	{
		need = length($0) + 1 + (head != "" ? length(head) + 3 : 0)
		if (!full && used + need <= max) {
			if (head != "") { printf "%s%s\n\n", (used ? "\n" : ""), head; head = "" }
			print
			used += need
			next
		}
		full = 1
		left++
	}
	END {
		if (left) printf "\nThis release has %d more entries than fit in a GitHub release'"'"'s notes; [CHANGELOG.md](%s) has them all.\n", left, link
	}' "${in}"
