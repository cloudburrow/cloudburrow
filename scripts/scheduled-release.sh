#!/bin/sh
# Decide whether the scheduled release (#1898) releases now, which commit,
# under which version, and write its release notes.
#
#   GH_TOKEN=... GITHUB_REPOSITORY=owner/repo sh scripts/scheduled-release.sh <notes-file>
#
# .github/workflows/scheduled-release.yml runs this in a full clone of main
# with every tag fetched; docs/ci.md#releasing describes the cadence. It
# prints its decision, writes `release`, `tag`, `sha`, `last_tag`, `bump` and
# `reason` to $GITHUB_OUTPUT when that is set, and writes the notes to
# <notes-file> only when it decides to release. It tags and pushes nothing.
#
# The commit: the newest commit on main whose own push run of ci.yml passed
# in full, compat shards included (scripts/require-ci-green.sh --main-push).
# A pull request's ci-green is never enough.
#
# Nothing is released when that commit is already tagged or is not newer
# than the last release, or when the last release (its tag's date) is under
# 24 hours old. From 24 to 48 hours a commit is released only when it is
# main's head, so a release does not go out while newer work is still in
# CI; from 48 hours on the newest fully green commit is released whatever
# main's head is doing. FORCE=true skips the timing rules, never the CI
# rule.
#
# The version: VERSION=vX.Y.Z when given (it must be newer than the last
# tag). Otherwise a minor bump when a feature branch landed since the last
# tag, else a patch bump. A feature branch landed when any merge commit in
# <last tag>..<commit> merged a branch named feat/...: the landing merges
# ("Merge feat/1799-nl (...) into Landing 149"), a pull request from one
# ("Merge pull request #N from owner/feat/..."), or `git merge`'s own
# "Merge branch 'feat/...'". Branch names are the repository's convention
# for a change that adds behaviour (fix/... for one that corrects it), and
# git records them in every merge, so the rule needs no API and no label.
#
# The notes: what CHANGELOG.md at the commit says, behind the marker line
# scripts/release-notes.sh looks for in an annotated tag's message: its
# `## [X.Y.Z]` section for the version when there is one, else the entries
# added under ## [Unreleased] since the last tag (release-notes.sh
# --unreleased), under their ### headings, after a paragraph that links the
# full diff. No list of pull requests: the landings that carry the work are
# merges of many branches, so a list of them says little and a list without
# them misleads. Branch names and issue titles are never used: they name
# work, not what a release does. CHANGELOG.md is hard-wrapped and a GitHub
# release body shows every newline as a line break, so each paragraph and
# list item is joined into one line (scripts/unwrap-markdown.sh). With no entries nothing is released: `release` is false,
# `blocked` is true and `reason` starts "CHANGELOG Unreleased is empty", so
# a dry run shows what to write and scheduled-release.yml fails rather than
# tag. Nothing is committed to main.
#
# A last tag with no published release (its run failed or was cancelled
# after the tag was pushed) is released again first, with `retry` true; see
# below.
#
# NOW (seconds since the epoch) and MAIN_REF (origin/main) can be set for a
# test. CANDIDATES (30) is how many of main's successful push runs are tried.

set -eu

[ $# -eq 1 ] || { echo "usage: scheduled-release.sh <notes-file>" >&2; exit 2; }
notes="$1"
repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}"
main="${MAIN_REF:-origin/main}"
now="${NOW:-$(date +%s)}"
force="${FORCE:-false}"
want_version="${VERSION:-}"
candidates="${CANDIDATES:-30}"
here="$(dirname "$0")"
# The gh api calls go through .github/scripts/gh-api.sh: GitHub's rate
# limit is waited out (the reset `gh api rate_limit` gives) within
# SCHEDULED_RELEASE_API_SECONDS (600) of the start, not taken for an
# answer (#2816); any other failure is one try, as before.
# shellcheck source=/dev/null # checked on its own (ci.yml's check)
. "${here}/../.github/scripts/gh-api.sh"
gh_api_init scheduled-release.sh "${SCHEDULED_RELEASE_API_SECONDS:-600}"
# shellcheck disable=SC2034 # gh-api.sh's settings
GH_API_TRIES=1
marker='<!-- cloudburrow-release-notes: generated -->'
feature_merge="^Merge (pull request #[0-9]+ from [^ /]+/|branch '|remote-tracking branch '[^' ]+/)?feat/"

out() {
	echo "$1=$2"
	if [ -n "${GITHUB_OUTPUT:-}" ]; then echo "$1=$2" >> "${GITHUB_OUTPUT}"; fi
}

# Whether vX.Y.Z $1 is newer than vX.Y.Z $2.
newer() {
	awk -v a="${1#v}" -v b="${2#v}" 'BEGIN {
		split(a, x, "."); split(b, y, ".")
		for (i = 1; i <= 3; i++) {
			if (x[i] + 0 > y[i] + 0) exit 0
			if (x[i] + 0 < y[i] + 0) exit 1
		}
		exit 1
	}'
}

# No release: say why, and stop.
skip() {
	out release false
	out reason "$1"
	exit 0
}

semver='^v[0-9]+\.[0-9]+\.[0-9]+$'
last_tag="$(git tag -l 'v*' --sort=-v:refname | grep -E "${semver}" | sed -n 1p)"
[ -n "${last_tag}" ] || { echo "scheduled-release.sh: no vX.Y.Z tag to release after" >&2; exit 1; }
last_commit="$(git rev-list -n 1 "${last_tag}")"
last_time="$(git for-each-ref --format='%(creatordate:unix)' "refs/tags/${last_tag}")"
head="$(git rev-parse "${main}")"
out last_tag "${last_tag}"
echo "last release: ${last_tag} at ${last_commit}, $(((now - last_time) / 3600)) hours ago; main is at ${head}"

# A tag whose release was never published is released again before anything
# newer (#2625): v0.16.0's run was cancelled after its tag was pushed, and
# nothing published it. `retry` is true, the workflow pushes no tag, and its
# release job runs release.yml for that tag, notes and all, as the first run
# would have. Only once the tag is RETRY_AFTER seconds old (4 hours), so a
# release still running is not started twice. A failure to read the release
# other than "not found" stops the run rather than guess.
retry_after="${RETRY_AFTER:-14400}"
if [ $((now - last_time)) -ge "${retry_after}" ]; then
	if ! rel="$(gh_api_gh "the release of ${last_tag}" api "repos/${repo}/releases/tags/${last_tag}" --jq .tag_name 2>&1)"; then
		case "${rel}" in
		*"HTTP 404"* | *"Not Found"*)
			echo "${last_tag} was tagged $(((now - last_time) / 3600)) hours ago and has no published release: releasing it again"
			out sha "${last_commit}"
			out tag "${last_tag}"
			out bump retry
			out retry true
			if ! news="$(sh "${here}/release-notes.sh" "${last_tag}" 2>/dev/null)"; then
				echo "scheduled-release.sh: ${last_tag} has no release notes to publish (scripts/release-notes.sh ${last_tag})" >&2
				exit 1
			fi
			{ echo "${marker}"; printf '%s\n' "${news}"; } > "${notes}"
			out release true
			out reason "${last_tag} at ${last_commit} was tagged but never released; releasing it again"
			exit 0
			;;
		*)
			echo "scheduled-release.sh: could not read the release of ${last_tag}: ${rel}" >&2
			exit 1
			;;
		esac
	fi
fi

# The newest commit on main whose push run passed in full. Runs come newest
# first; a commit that is not newer than the last release ends the search.
sha=""
for c in $(gh_api_gh "main's passing CI runs" api "repos/${repo}/actions/workflows/ci.yml/runs?branch=main&event=push&status=success&per_page=${candidates}" \
	--jq '.workflow_runs[] | select(.path == ".github/workflows/ci.yml" and .head_branch == "main") | .head_sha' | awk '!seen[$0]++'); do
	if ! git merge-base --is-ancestor "${c}" "${head}" 2>/dev/null; then
		echo "skipping ${c}: not on ${main}"
		continue
	fi
	if git merge-base --is-ancestor "${c}" "${last_commit}"; then
		break
	fi
	if CI_GREEN_TIMEOUT=0 sh "${here}/require-ci-green.sh" --main-push "${c}"; then
		sha="${c}"
		break
	fi
done
[ -n "${sha}" ] || skip "no commit on main newer than ${last_tag} has passed main's full CI run"
out sha "${sha}"

tagged="$(git tag --points-at "${sha}" | grep -E "${semver}" | sed -n 1p || true)"
[ -z "${tagged}" ] || skip "${sha} is already released as ${tagged}"

if [ "${force}" != true ]; then
	age=$((now - last_time))
	if [ "${age}" -lt 86400 ]; then
		skip "${last_tag} is under 24 hours old"
	fi
	if [ "${age}" -lt 172800 ] && [ "${sha}" != "${head}" ]; then
		skip "${last_tag} is under 48 hours old and main's head ${head} has not passed its full CI run yet; ${sha} is released at 48 hours if nothing newer passes"
	fi
fi

# The version.
old="${last_tag#v}"
major="${old%%.*}"
rest="${old#*.}"
minor="${rest%%.*}"
patch="${rest#*.}"
if git log --merges --format=%s "${last_tag}..${sha}" | grep -Eq "${feature_merge}"; then
	bump="minor"
	next="v${major}.$((minor + 1)).0"
else
	bump="patch"
	next="v${major}.${minor}.$((patch + 1))"
fi
if [ -n "${want_version}" ]; then
	printf '%s\n' "${want_version}" | grep -Eq "${semver}" ||
		{ echo "scheduled-release.sh: VERSION '${want_version}' is not vX.Y.Z" >&2; exit 2; }
	if ! newer "${want_version}" "${last_tag}"; then
		echo "scheduled-release.sh: VERSION ${want_version} is not newer than ${last_tag}" >&2
		exit 2
	fi
	bump="override"
	next="${want_version}"
fi
if git rev-parse -q --verify "refs/tags/${next}" >/dev/null; then
	echo "scheduled-release.sh: ${next} already exists" >&2
	exit 1
fi

# The notes. What's in them is CHANGELOG.md at the commit: its section for
# this version when one was written, else the entries added under
# Unreleased since the last tag. With neither, nothing is released.
url="https://github.com/${repo}"
changelog_at="${notes}.changelog"
git show "${sha}:CHANGELOG.md" > "${changelog_at}" 2>/dev/null || : > "${changelog_at}"
if ! news="$(sh "${here}/release-notes.sh" "${next}" "${changelog_at}" 2>/dev/null)" &&
	! news="$(sh "${here}/release-notes.sh" --unreleased "${last_tag}" "${sha}" 2>/dev/null)"; then
	rm -f "${changelog_at}"
	out tag "${next}"
	out blocked true
	why="CHANGELOG Unreleased is empty: no entry was added under ## [Unreleased] in CHANGELOG.md since ${last_tag} at ${sha}; write the ${next} entries there (or a ## [${next#v}] section) and land them, then run the release again"
	echo "::error::${why}"
	skip "${why}"
fi
rm -f "${changelog_at}"

{
	echo "${marker}"
	echo "Built from [\`$(git rev-parse --short "${sha}")\`](${url}/commit/${sha}) on main after its full CI run passed, compatibility shards included. Changes since [${last_tag}](${url}/releases/tag/${last_tag}): [full diff](${url}/compare/${last_tag}...${next}). Only a row marked Verified in [docs/compatibility.md](docs/compatibility.md) is a support claim. Upgrading: state from the two releases before this one comes up on it, and downgrading is not supported ([docs/install.md](docs/install.md#upgrading))."
	echo
	printf '%s\n' "${news}"
} | sh "${here}/unwrap-markdown.sh" > "${notes}"

out release true
out tag "${next}"
out bump "${bump}"
out reason "${sha} passed main's full CI run; ${bump} bump from ${last_tag}"
