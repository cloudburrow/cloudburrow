#!/usr/bin/env bash
# upgrade-releases.sh: the releases the Upgrade test workflow upgrades from
# (#2624), as a JSON array on stdout, for its upgrade job's matrix.
#
#   upgrade-releases.sh [older]
#
# Only releases this repository has published are ever named: a tag alone
# is not one (v0.16.0 was tagged on 2026-12-07 and its release never
# published, so run 49055763289's jobs found no archive to download), nor is
# a CHANGELOG section or a release still a prerelease (release.yml creates
# every release as one, and promote makes it a full release once smoke has
# passed). The published releases come from `gh release list` on
# GITHUB_REPOSITORY, drafts and prereleases left out.
#
# With no argument the list is the newest published release, then each of
# test/upgrade's CIReleases (the latest published release and the two
# before it, today v1.0.3, v1.0.2 and v1.0.1), once each. A CIReleases
# entry newer than the newest
# published release is one not published yet: it is left out with a
# ::warning, and joins the list by itself when its release is published.
# One older than that, but not published, is an error: CIReleases names a
# release that is not one. With an argument (the workflow's `older` input)
# the list is that release alone, which must be published.
#
# UPGRADE_TEST_SRC names the file CIReleases is read from (default
# test/upgrade/upgrade_test.go); test/repo's tests use it.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
src=${UPGRADE_TEST_SRC:-$here/../../test/upgrade/upgrade_test.go}
tag='^v[0-9]+\.[0-9]+\.[0-9]+$'
: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}"

older=${1:-}
if [ -n "$older" ] && ! [[ "$older" =~ $tag ]]; then
  echo "::error::older must be a release tag, such as v0.1.0, not $older" >&2
  exit 1
fi

ci=$(sed -n 's/^const CIReleases = "\(v[0-9][^"]*\)"$/\1/p' "$src")
[ -n "$ci" ] || { echo "::error::test/upgrade names no CIReleases" >&2; exit 1; }
for r in $ci; do
  [[ "$r" =~ $tag ]] || { echo "::error::CIReleases names $r, not a release tag" >&2; exit 1; }
done

listed=$("$here/bounded.sh" -m 60 -t 3 "the list of published releases" -- \
  gh release list --repo "$GITHUB_REPOSITORY" --exclude-drafts --exclude-pre-releases \
  --limit 1000 --json tagName --jq '.[].tagName')
published=$(printf '%s\n' "$listed" | grep -E "$tag" | sort -V || true)
[ -n "$published" ] || { echo "::error::$GITHUB_REPOSITORY has no published release" >&2; exit 1; }
newest=$(printf '%s\n' "$published" | tail -n 1)

is_published() { printf '%s\n' "$published" | grep -qxF "$1"; }

if [ -n "$older" ]; then
  is_published "$older" || { echo "::error::$older is not a published release of $GITHUB_REPOSITORY" >&2; exit 1; }
  out=$older
else
  out=$newest
  for r in $ci; do
    if is_published "$r"; then
      case " $out " in *" $r "*) ;; *) out="$out $r" ;; esac
    elif [ "$(printf '%s\n%s\n' "$r" "$newest" | sort -V | tail -n 1)" = "$r" ]; then
      echo "::warning::CIReleases names $r, which is not published yet (the newest release is $newest): not upgrading from it" >&2
    else
      echo "::error::CIReleases names $r, which is not a published release of $GITHUB_REPOSITORY" >&2
      exit 1
    fi
  done
fi

printf '%s\n' "$out" | tr ' ' '\n' | jq -R . | jq -cs .
