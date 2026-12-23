#!/bin/sh
# Prints the "Upgrading" section of a release's notes (#2624): which releases'
# state upgrades in place, the state format this release writes, and what
# happens to a directory in a newer format. It is read from the tree being
# released and the repository's published releases, so the notes cannot drift
# from what the release does and what CI checks:
#
#   - the releases are the two published releases before the tag, the ones
#     the release summary line promises ("state from the two releases before
#     this one comes up on it"), each of which must be in test/upgrade's
#     CIReleases, the releases the Upgrade test workflow upgrades from;
#   - the format is internal/statefmt's Current, and LegacyReleases names the
#     releases from before the record.
#
# It refuses to render, and so the release (release.yml's release-notes job,
# which verify waits on) refuses to go on, while the newest published release
# before the tag, or the one before that, is missing from CIReleases (#3368):
# v1.0.0 to v1.0.3 shipped with CIReleases still naming v0.16.0, v0.15.0 and
# v0.14.0, so their notes promised those, the Upgrade test workflow upgraded
# from them, and none of the 1.0 releases was checked.
#
# The wording follows docs/install.md, "Upgrading" and "The state format, and
# downgrading". One line per paragraph: a release body shows every newline as
# a line break.
#
# Usage: PUBLISHED_RELEASES="<tag> ..." upgrade-policy.sh <tag>
# PUBLISHED_RELEASES (required) lists the repository's published releases,
# separated by white space (`gh release list --exclude-drafts
# --exclude-pre-releases --json tagName --jq '.[].tagName'`); entries that are
# not vX.Y.Z tags are ignored. RELEASE_NOTES_LINK_BASE, as for
# release-notes.sh, makes the docs link absolute
# (https://github.com/<repo>/blob/<tag>); UPGRADE_POLICY_ROOT reads another
# tree (tests).
set -eu

tag=${1:?usage: upgrade-policy.sh <tag>}
root=${UPGRADE_POLICY_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}
fmtfile="$root/internal/statefmt/statefmt.go"
upfile="$root/test/upgrade/upgrade_test.go"

die() {
	echo "upgrade-policy.sh: $*" >&2
	exit 1
}

semver='^v[0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*$'
printf '%s\n' "$tag" | grep -q "$semver" || die "$tag is not a vX.Y.Z tag"
[ "${PUBLISHED_RELEASES+set}" = set ] || die "PUBLISHED_RELEASES is not set: list the repository's published releases (gh release list --exclude-drafts --exclude-pre-releases)"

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

# The two newest published releases before the tag, newest first: those the
# release promises.
promised=$(printf '%s\n' "$PUBLISHED_RELEASES" | tr -s '[:blank:]' '\n' | grep "$semver" | awk -v t="${tag#v}" '
	{
		split(substr($0, 2), x, "."); split(t, y, ".")
		for (i = 1; i <= 3; i++) {
			if (x[i] + 0 < y[i] + 0) { print; next }
			if (x[i] + 0 > y[i] + 0) next
		}
	}' | sort -t. -k1.2,1n -k2,2n -k3,3n -u | tail -n 2 | awk '{ l[NR] = $0 } END { for (i = NR; i > 0; i--) print l[i] }')
[ -n "$promised" ] || die "no published release before $tag (PUBLISHED_RELEASES: $(printf '%s' "$PUBLISHED_RELEASES" | tr -s '[:space:]' ' '))"

# Each must be one the Upgrade test workflow upgrades from (#3368).
for r in $promised; do
	case " $releases " in
	*" $r "*) ;;
	*) die "$r, a published release before $tag that its notes promise an upgrade from, is not in test/upgrade's CIReleases (\"$releases\"): move OlderRelease and CIReleases in test/upgrade/upgrade_test.go forward to the latest release and the two before it, adding them to olderReleases, and land that before releasing $tag" ;;
	esac
done

# The releases this one upgrades from, as "`a` and `b`".
first=$(printf '%s\n' "$promised" | sed -n 1p)
second=$(printf '%s\n' "$promised" | sed -n 2p)
if [ -n "$second" ]; then
	list="\`$first\` and \`$second\`, the two releases before this one,"
	them="one of them wrote"
	each="each of them"
	covers="the two releases before this one"
else
	list="\`$first\`, the release before this one,"
	them="it wrote"
	each="it"
	covers="the release before this one"
fi

docs="docs/install.md#upgrading"
if [ -n "${RELEASE_NOTES_LINK_BASE:-}" ]; then
	docs="${RELEASE_NOTES_LINK_BASE%/}/$docs"
fi

echo "### Upgrading"
echo
echo "State written by $list upgrades in place: install this release and run \`cloudburrow up\` with the same \`--name\` and \`--state-dir\`, or \`cloudburrow state load\` an archive $them with \`cloudburrow state save\`. The Upgrade test workflow checks $each. The promise covers $covers: from an older one, upgrade through each release in between, or through \`state save\` and \`state load\`."
echo
echo "This release writes state format $current, recorded in \`state-format.json\` in the instance's state directory. \`up\` migrates a directory in an older format it reads (one with no record was written by $legacy, format 0), and refuses one in a newer format, written by a newer release: downgrading is not supported. Releases from before the record ($legacy) do not check it. To go back, load a \`cloudburrow state save\` archive taken before the upgrade into a new instance of the older release."
echo
echo "See [Upgrading]($docs)."
