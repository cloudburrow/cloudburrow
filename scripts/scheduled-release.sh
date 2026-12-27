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
# after the tag was pushed) is released again first, with `retry` true;
# once it is STALE_AFTER (24 hours) old and a newer commit has passed main's
# full CI run, it is skipped instead (`skipped`), left in place, and that
# commit is released as the next version, its notes carrying the skipped
# tag's entries (#3062). Never while a release run is still going. See
# below.
#
# The OSV pins (#3262): nothing is tagged, nor released again, unless
# every OSV database snapshot the commit pins that release.yml's osv-mirror
# job mirrors (osvscan.Mirrored) is still served, by OSV at the pinned
# generation or as an asset of one of the earlier releases that job falls
# back to (scripts/osv-mirror.sh check, the same sources as its stage).
# Otherwise `release` is false, `blocked` is true, `reason` names each
# missing ecosystem and generation, and scheduled-release.yml fails. v1.0.0
# was tagged with a Debian pin OSV had dropped, and its osv-mirror job
# failed after the release was built. OSVMIRROR replaces the checker (see
# osv-mirror.sh).
#
# NOW (seconds since the epoch) and MAIN_REF (origin/main) can be set for a
# test. CANDIDATES (30) is how many of main's successful push runs are tried.
# RETRY_AFTER (14400) and STALE_AFTER (86400) are in seconds.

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

# pins_gate <tag> <sha> <more>: returns when every mirrored OSV pin at
# <sha> is still served (see above); otherwise blocks <tag>, naming the
# missing pins, with <more> after the advice.
pins_gate() {
	pins_at="${notes}.pins.go"
	pins_log="${notes}.pins.log"
	if ! git show "$2:internal/osvscan/pins.go" > "${pins_at}" 2>/dev/null; then
		rm -f "${pins_at}"
		echo "scheduled-release.sh: no internal/osvscan/pins.go at $2, so its OSV pins cannot be checked" >&2
		exit 1
	fi
	if sh "${here}/osv-mirror.sh" check "$1" "${pins_at}" > "${pins_log}" 2>&1; then
		cat "${pins_log}"
		rm -f "${pins_at}" "${pins_log}"
		echo "the OSV pins at $2 are all served"
		return 0
	fi
	cat "${pins_log}"
	missing="$(sed -n 's/^missing: //p' "${pins_log}" | sed -n '$p')"
	rm -f "${pins_at}" "${pins_log}"
	if [ -n "${missing}" ]; then
		why="OSV no longer serves the OSV database pins at $2 that release.yml's osv-mirror job mirrors, and no earlier release it falls back to holds them: ${missing}. Its release would fail in osv-mirror after it is built (#3262). Land fresher pins on main (osv-pins.yml's newest auto/osv-pins-* branch, or tools/osvmirror bump), then run the release again$3"
	else
		why="the OSV database pins at $2 could not be checked (scripts/osv-mirror.sh check failed without naming a missing pin; the plan's log has its output), so nothing is released until they are$3"
	fi
	out blocked true
	echo "::error::${why}"
	skip "${why}"
}

semver='^v[0-9]+\.[0-9]+\.[0-9]+$'
last_tag="$(git tag -l 'v*' --sort=-v:refname | grep -E "${semver}" | sed -n 1p)"
[ -n "${last_tag}" ] || { echo "scheduled-release.sh: no vX.Y.Z tag to release after" >&2; exit 1; }
last_commit="$(git rev-list -n 1 "${last_tag}")"
last_time="$(git for-each-ref --format='%(creatordate:unix)' "refs/tags/${last_tag}")"
head="$(git rev-parse "${main}")"
out last_tag "${last_tag}"
echo "last release: ${last_tag} at ${last_commit}, $(((now - last_time) / 3600)) hours ago; main is at ${head}"

# Whether tag $1 has a published GitHub release: 0 when it has, 1 when the
# API says "not found". Any other failure stops the run rather than guess.
has_release() {
	if rel="$(gh_api_gh "the release of $1" api "repos/${repo}/releases/tags/$1" --jq .tag_name 2>&1)"; then
		return 0
	fi
	case "${rel}" in
	*"HTTP 404"* | *"Not Found"*) return 1 ;;
	*)
		echo "scheduled-release.sh: could not read the release of $1: ${rel}" >&2
		exit 1
		;;
	esac
}

# The release runs that have not finished, one line each: any release.yml
# run not completed (a pushed tag's release; its manual dry run too, to be
# safe), and any other scheduled-release.yml run in progress (one calls
# release.yml for its tag inside its own run). This run itself
# (GITHUB_RUN_ID) does not count, nor a scheduled-release.yml run queued
# behind it by the workflow's concurrency group: it has released nothing.
release_runs() {
	gh_api_gh "release.yml's runs" api "repos/${repo}/actions/workflows/release.yml/runs?per_page=20" \
		--jq '.workflow_runs[] | select(.status != "completed") | "release.yml run \(.id) (\(.head_branch // "")) is \(.status): \(.html_url)"' || return 1
	gh_api_gh "scheduled-release.yml's runs" api "repos/${repo}/actions/workflows/scheduled-release.yml/runs?per_page=20" \
		--jq ".workflow_runs[] | select(.status == \"in_progress\" and .id != ${GITHUB_RUN_ID:-0}) | \"scheduled-release.yml run \\(.id) is \\(.status): \\(.html_url)\"" || return 1
}

# The newest commit on main whose push run passed in full, into sha. Runs
# come newest first; a commit that is not newer than the last tag ends the
# search.
newest_green() {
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
}

# Release the last tag again, as its first run would have: `retry` is true,
# the workflow pushes no tag, and its release job runs release.yml for that
# tag, notes and all.
retry_last() {
	echo "$1: releasing it again"
	out sha "${last_commit}"
	out tag "${last_tag}"
	out bump retry
	out retry true
	pins_gate "${last_tag}" "${last_commit}" "; ${last_tag} is skipped instead once it is $((stale_after / 3600)) hours old and a newer commit has passed main's full CI run"
	if ! news="$(sh "${here}/release-notes.sh" "${last_tag}" 2>/dev/null)"; then
		echo "scheduled-release.sh: ${last_tag} has no release notes to publish (scripts/release-notes.sh ${last_tag})" >&2
		exit 1
	fi
	{ echo "${marker}"; printf '%s\n' "${news}"; } > "${notes}"
	out release true
	out reason "${last_tag} at ${last_commit} was tagged but never released; releasing it again ($1)"
	exit 0
}

# A last tag whose release was never published (#2625, #3062). v0.16.0's
# run was cancelled after its tag was pushed; its retries then died in
# release.yml's verify job every time, on the tag's own old dependencies,
# and nothing newer was released for a week. The rule, in order, once the
# tag is RETRY_AFTER seconds old (4 hours; younger, its first run may still
# be going, and nothing below applies):
#
# 1. While a release run has not finished (release_runs), nothing: the run
#    may yet publish it, and a second one must not start. `reason` names the
#    run; the next scheduled run decides again.
# 2. Under STALE_AFTER seconds old (24 hours), the tag is released again
#    (`retry` true). The schedule runs every 6 hours, so a tag gets three
#    retries in its first day; and 24 hours is the least time between two
#    releases anyway, so giving up on the tag then releases nothing sooner
#    than the cadence would.
# 3. From then on, when a commit on main newer than the tag has passed
#    main's full CI run, the tag is skipped: it stays where it is (nothing
#    is deleted), the plan says which tag it skipped and why (`skipped`,
#    `reason`, and a notice in the log), and the rules below release that
#    commit as the next version after the tag (v0.16.0 skipped: v0.17.0 for
#    a feature, v0.16.1 for fixes only). Its notes carry the skipped tag's
#    entries too, under "From vX.Y.Z (tagged, never released)", and link
#    the changes since the last tag that has a published release.
# 4. With no such commit, the tag is released again, as before.
#
# A tag with no notes to publish (publishable) can never be released: its
# release.yml refuses it every time. It is not retried, and rules 2 and 4 do
# not apply to it: once no release run is going, whatever its age, it is
# skipped as in rule 3 as soon as there is a newer green commit, whose notes
# are then the entries since the last published release. v1.0.5 was tagged
# without its notes (#3459).
#
# A failure to read a release other than "not found" stops the run.
retry_after="${RETRY_AFTER:-14400}"
stale_after="${STALE_AFTER:-86400}"
age=$((now - last_time))
skipped=""
sha=""
# Whether release.yml would find notes for the tag $1 at its commit $2.
publishable() {
	git show "$2:CHANGELOG.md" > "${notes}.tagged" 2>/dev/null || : > "${notes}.tagged"
	if sh "${here}/release-notes.sh" "$1" "${notes}.tagged" >/dev/null 2>&1; then found=0; else found=1; fi
	rm -f "${notes}.tagged"
	return "${found}"
}
retriable=true
publishable "${last_tag}" "${last_commit}" || retriable=""
if { [ "${age}" -ge "${retry_after}" ] || [ -z "${retriable}" ]; } && ! has_release "${last_tag}"; then
	if ! running="$(release_runs)"; then
		echo "scheduled-release.sh: could not list the release runs, so cannot tell whether ${last_tag}'s release is still going" >&2
		exit 1
	fi
	if [ -n "${running}" ]; then
		printf '%s\n' "${running}"
		skip "${last_tag} has no published release yet, and a release run has not finished ($(printf '%s\n' "${running}" | sed -n 1p)); waiting for it"
	fi
	if [ -n "${retriable}" ] && [ "${age}" -lt "${stale_after}" ]; then
		retry_last "${last_tag} was tagged $((age / 3600)) hours ago and has no published release"
	fi
	newest_green
	if [ -z "${sha}" ] && [ -z "${retriable}" ]; then
		skip "${last_tag} was tagged without release notes and can never be released, and no newer commit on main has passed main's full CI run"
	fi
	if [ -z "${sha}" ]; then
		retry_last "${last_tag} was tagged $((age / 3600)) hours ago and has no published release, and no newer commit on main has passed main's full CI run"
	fi
	skipped="${last_tag}"
	why="${skipped} at ${last_commit} was tagged $((age / 3600)) hours ago and never released (no release run is going; at least $((stale_after / 3600)) hours old); ${sha} on main has passed main's full CI run since, so it is released as the next version instead and ${skipped} is left in place"
	if [ -z "${retriable}" ]; then
		why="${skipped} at ${last_commit} was tagged without release notes and never released; ${sha} on main has passed main's full CI run"
	fi
	echo "::notice title=skipping ${skipped}::${why}"
	echo "skipping ${why}"
	out skipped "${skipped}"
fi

# The last tag with a published release: what the notes count changes from.
# The last tag itself, unless it was skipped.
since="${last_tag}"
if [ -n "${skipped}" ]; then
	since=""
	for t in $(git tag -l 'v*' --sort=-v:refname | grep -E "${semver}" | sed -n '2,11p'); do
		if has_release "${t}"; then
			since="${t}"
			break
		fi
		echo "${t} has no published release either"
	done
	[ -n "${since}" ] || { echo "scheduled-release.sh: none of the ten tags before ${skipped} has a published release" >&2; exit 1; }
	echo "the last published release is ${since}"
fi

[ -n "${sha}" ] || newest_green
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

# The OSV pins, before anything is tagged (#3262).
out tag "${next}"
pins_gate "${next}" "${sha}" ""

# The notes. What's in them is CHANGELOG.md at the commit: its section for
# this version when one was written, else the entries added under
# Unreleased since the last tag. After a skipped tag, its own entries too:
# its section of CHANGELOG.md at the commit, else its tag's generated notes
# (release-notes.sh), from the first entry or ### heading on, under a
# heading of their own with theirs one level down. With none of these,
# nothing is released.
url="https://github.com/${repo}"
changelog_at="${notes}.changelog"
git show "${sha}:CHANGELOG.md" > "${changelog_at}" 2>/dev/null || : > "${changelog_at}"
carried=""
notes_from="${last_tag}"
if [ -n "${skipped}" ] && [ -z "${retriable}" ]; then
	notes_from="${since}"
elif [ -n "${skipped}" ]; then
	if carried="$(sh "${here}/release-notes.sh" "${skipped}" "${changelog_at}" 2>/dev/null)"; then
		carried="$(printf '%s\n' "${carried}" | awk '!on && /^(### |- )/ { on = 1 } on' | sed 's/^### /#### /')"
	else
		carried=""
	fi
	if [ -z "${carried}" ]; then
		echo "::warning::${skipped} has no release notes to carry (scripts/release-notes.sh ${skipped}): no section in CHANGELOG.md at ${sha} and no generated notes in its tag"
	fi
fi
if ! news="$(sh "${here}/release-notes.sh" "${next}" "${changelog_at}" 2>/dev/null)" &&
	! news="$(sh "${here}/release-notes.sh" --unreleased "${notes_from}" "${sha}" 2>/dev/null)"; then
	news=""
	if [ -z "${carried}" ]; then
		rm -f "${changelog_at}"
		out tag "${next}"
		out blocked true
		why="CHANGELOG Unreleased is empty: no entry was added under ## [Unreleased] in CHANGELOG.md since ${last_tag} at ${sha}; write the ${next} entries there (or a ## [${next#v}] section) and land them, then run the release again"
		echo "::error::${why}"
		skip "${why}"
	fi
fi
rm -f "${changelog_at}"

# compose <news> <more>: the notes, unwrapped (scripts/unwrap-markdown.sh):
# the paragraph that links the commit and the full diff, the news, <more>
# when it is not empty, and the skipped tag's entries.
compose() {
	{
		echo "${marker}"
		echo "Built from [\`$(git rev-parse --short "${sha}")\`](${url}/commit/${sha}) on main after its full CI run passed, compatibility shards included. Changes since [${since}](${url}/releases/tag/${since}): [full diff](${url}/compare/${since}...${next}). Only a row marked Verified in [docs/compatibility.md](docs/compatibility.md) is a support claim. Upgrading: state from the two releases before this one comes up on it, and downgrading is not supported ([docs/install.md](docs/install.md#upgrading))."
		if [ -n "${skipped}" ]; then
			echo
			echo "${skipped} was tagged at [\`$(git rev-parse --short "${last_commit}")\`](${url}/commit/${last_commit}) but never released, so this release carries its changes too, under \"From ${skipped}\"."
		fi
		if [ -n "$1" ]; then
			echo
			printf '%s\n' "$1"
		fi
		if [ -n "$2" ]; then
			echo
			printf '%s\n' "$2"
		fi
		if [ -n "${carried}" ]; then
			echo
			echo "### From ${skipped} (tagged, never released)"
			echo
			printf '%s\n' "${carried}"
		fi
	} | sh "${here}/unwrap-markdown.sh"
}

# fit <bytes> <count-file>: unwrapped news on stdin (one line an entry), as
# many of its entries, in order, as fit in <bytes>, each heading only with
# an entry under it. How many were left out goes to <count-file>.
fit() {
	LC_ALL=C awk -v max="$1" -v countfile="$2" '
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
		END { print left + 0 > countfile }'
}

# At most NOTES_MAX bytes (115000). A GitHub release body holds at most
# 125,000 characters, and release.yml adds under 3 KB around these notes
# (v0.15.0's: 1.6 KB, and 1 KB of upgrade policy); the tag job passes them
# in one environment variable and one argument, which Linux caps at 128 KiB
# (131,072 bytes) each. A week's entries came to 152 KB after
# v0.16.0 (#3062). Over it, the news keeps as many entries, in order, as
# fit, and says how many more there are and where: CHANGELOG.md at the
# commit. A skipped tag's entries are always kept: no other release has them.
notes_max="${NOTES_MAX:-115000}"
compose "${news}" "" > "${notes}"
size="$(wc -c < "${notes}" | tr -d ' ')"
if [ "${size}" -gt "${notes_max}" ] && [ -n "${news}" ]; then
	unwrapped="$(printf '%s\n' "${news}" | sh "${here}/unwrap-markdown.sh")"
	rest=$((size - $(printf '%s\n' "${unwrapped}" | wc -c)))
	budget=$((notes_max - rest - 1000))
	[ "${budget}" -gt 0 ] || budget=0
	printf '%s\n' "${unwrapped}" | fit "${budget}" "${notes}.left" > "${notes}.news"
	left="$(cat "${notes}.left")"
	more="This release has ${left} more entries than fit in a GitHub release's notes; [CHANGELOG.md](${url}/blob/${sha}/CHANGELOG.md) at this release's commit has them all."
	compose "$(cat "${notes}.news")" "${more}" > "${notes}"
	rm -f "${notes}.left" "${notes}.news"
	echo "the notes came to ${size} bytes, over NOTES_MAX ${notes_max}: ${left} entries are left out and linked; now $(wc -c < "${notes}" | tr -d ' ') bytes"
fi

out release true
out tag "${next}"
out bump "${bump}"
if [ -n "${skipped}" ]; then
	out reason "${sha} passed main's full CI run; ${bump} bump from ${last_tag}, which is skipped: ${why}"
else
	out reason "${sha} passed main's full CI run; ${bump} bump from ${last_tag}"
fi
