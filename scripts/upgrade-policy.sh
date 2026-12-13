#!/bin/sh
# Prints the "Upgrading" section of a release's notes (#2624): which releases'
# state upgrades in place, the state format this release writes, and what
# happens to a directory in a newer format. It is read from the tree being
# released, so the notes cannot drift from what the release does and what CI
# checks:
#
#   - the releases are test/upgrade's CIReleases, the ones the Upgrade test
#     workflow brings up and upgrades from (the tag itself left out);
#   - the format is internal/statefmt's Current, and LegacyReleases names the
#     releases from before the record.
#
# The wording follows docs/install.md, "Upgrading" and "The state format, and
# downgrading". One line per paragraph: a release body shows every newline as
# a line break.
#
# Usage: upgrade-policy.sh <tag>
# RELEASE_NOTES_LINK_BASE, as for release-notes.sh, makes the docs link
# absolute (https://github.com/<repo>/blob/<tag>); UPGRADE_POLICY_ROOT reads
# another tree (tests).
set -eu

tag=${1:?usage: upgrade-policy.sh <tag>}
root=${UPGRADE_POLICY_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}
fmtfile="$root/internal/statefmt/statefmt.go"
upfile="$root/test/upgrade/upgrade_test.go"

die() {
	echo "upgrade-policy.sh: $*" >&2
	exit 1
}

[ -f "$fmtfile" ] || die "no $fmtfile"
[ -f "$upfile" ] || die "no $upfile"

current=$(sed -n 's/^[[:space:]]*Current = \([0-9][0-9]*\)[[:space:]]*$/\1/p' "$fmtfile")
legacy=$(sed -n 's/^const LegacyReleases = "\(.*\)"[[:space:]]*$/\1/p' "$fmtfile")
releases=$(sed -n 's/^const CIReleases = "\(.*\)"[[:space:]]*$/\1/p' "$upfile")

case "$current" in
'' | *[!0-9]*) die "no single 'Current = <n>' in $fmtfile" ;;
esac
[ -n "$legacy" ] || die "no 'const LegacyReleases' in $fmtfile"
[ -n "$releases" ] || die "no 'const CIReleases' in $upfile"

# The releases this one upgrades from, as "`a`, `b` and `c`".
list=""
last=""
for r in $releases; do
	[ "$r" = "$tag" ] && continue
	if [ -n "$last" ]; then
		if [ -n "$list" ]; then list="$list, $last"; else list="$last"; fi
	fi
	last="\`$r\`"
done
[ -n "$last" ] || die "CIReleases names no release before $tag"
if [ -n "$list" ]; then list="$list and $last"; else list="$last"; fi

docs="docs/install.md#upgrading"
if [ -n "${RELEASE_NOTES_LINK_BASE:-}" ]; then
	docs="${RELEASE_NOTES_LINK_BASE%/}/$docs"
fi

echo "### Upgrading"
echo
echo "State written by $list upgrades in place: install this release and run \`cloudburrow up\` with the same \`--name\` and \`--state-dir\`, or \`cloudburrow state load\` an archive one of them wrote with \`cloudburrow state save\`. The Upgrade test workflow checks each of them. Before 1.0 the promise covers only these releases: from an older one, upgrade through each release in between, or through \`state save\` and \`state load\`."
echo
echo "This release writes state format $current, recorded in \`state-format.json\` in the instance's state directory. \`up\` migrates a directory in an older format it reads (one with no record was written by $legacy, format 0), and refuses one in a newer format, written by a newer release: downgrading is not supported. Releases from before the record ($legacy) do not check it. To go back, load a \`cloudburrow state save\` archive taken before the upgrade into a new instance of the older release."
echo
echo "See [Upgrading]($docs)."
