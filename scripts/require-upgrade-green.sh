#!/bin/sh
# Require a passing Upgrade test run for a commit (#3373): a run of
# .github/workflows/upgrade.yml on exactly <sha> whose every job passed and
# which upgraded from every release the Upgrade test's default list names
# (.github/scripts/upgrade-releases.sh: the newest published release and
# each published release in test/upgrade's CIReleases, which include the two
# a release's notes promise, scripts/upgrade-policy.sh), each part
# test/upgrade's CIParts names. A run by hand with the `older` input, which
# upgrades from one release only, does not count.
#
#   GH_TOKEN=... GITHUB_REPOSITORY=owner/repo sh scripts/require-upgrade-green.sh <sha>
#
# release.yml's require-ci-green job runs it for a tag pushed by hand. The
# scheduled release does not need it: scheduled-release.yml runs the
# Upgrade test itself (upgrade.yml, called) for the commit before it pushes
# the tag, and calls release.yml only when that passed. A called workflow's
# jobs are the caller's run's, so a release's own gate is never one of the
# runs listed here. With none passing it fails, naming the commit and how to
# run the test for it:
#
#   gh workflow run upgrade.yml -R <repo> --ref <the tag>
#
# then re-run the release's failed jobs.
#
# UPGRADE_TEST_SRC, as for upgrade-releases.sh, names the file CIParts is
# read from (tests); RUNS (20) is how many of the commit's successful runs
# are tried, newest first; UPGRADE_GREEN_LEVEL (error) is the annotation
# the refusal is printed as (warning, for release.yml's dry run).
set -eu

[ $# -eq 1 ] || { echo "usage: require-upgrade-green.sh <sha>" >&2; exit 2; }
sha=$1
case "${sha}" in
*[!0-9a-f]* | "") echo "require-upgrade-green.sh: '${sha}' is not a commit SHA" >&2; exit 2 ;;
esac
[ "${#sha}" -eq 40 ] || { echo "require-upgrade-green.sh: '${sha}' is not a full commit SHA" >&2; exit 2; }
repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}"
here="$(cd "$(dirname "$0")" && pwd)"
src="${UPGRADE_TEST_SRC:-${here}/../test/upgrade/upgrade_test.go}"
runs="${RUNS:-20}"

# shellcheck source=/dev/null # checked on its own (ci.yml's check)
. "${here}/../.github/scripts/gh-api.sh"
gh_api_init require-upgrade-green.sh "${UPGRADE_GREEN_API_SECONDS:-300}"

# What a full run covers: every release of the default list, every part.
releases="$(bash "${here}/../.github/scripts/upgrade-releases.sh" | jq -r '.[]')"
[ -n "${releases}" ] || { echo "require-upgrade-green.sh: upgrade-releases.sh named no release" >&2; exit 1; }
parts="$(sed -n 's/^const CIParts = "\([a-z][a-z ]*\)"$/\1/p' "${src}")"
[ -n "${parts}" ] || { echo "require-upgrade-green.sh: no CIParts in ${src}" >&2; exit 1; }
want=""
for r in ${releases}; do
	for p in ${parts}; do
		want="${want}upgrade from ${r} (${p})
"
	done
done

ids="$(gh_api_gh "upgrade.yml's successful runs of ${sha}" api \
	"repos/${repo}/actions/workflows/upgrade.yml/runs?head_sha=${sha}&status=success&per_page=${runs}" \
	--jq '.workflow_runs[] | select(.head_sha == "'"${sha}"'" and .conclusion == "success" and .path == ".github/workflows/upgrade.yml") | .id')"

for id in ${ids}; do
	passed="$(gh_api_gh "the jobs of upgrade.yml run ${id}" api --paginate \
		"repos/${repo}/actions/runs/${id}/jobs?filter=latest&per_page=100" \
		--jq '.jobs[] | select(.conclusion == "success") | .name')"
	missing="$(printf '%s' "${want}" | while IFS= read -r job; do
		printf '%s\n' "${passed}" | grep -qxF "${job}" || printf '%s; ' "${job}"
	done)"
	if [ -z "${missing}" ]; then
		echo "upgrade.yml run ${id} passed for ${sha}: $(printf '%s' "${want}" | tr '\n' ',' | sed 's/,$//; s/,/, /g')"
		exit 0
	fi
	echo "upgrade.yml run ${id} passed but did not run every upgrade (missing: ${missing%; }); not counted"
done

echo "::${UPGRADE_GREEN_LEVEL:-error} title=no passing Upgrade test::no successful upgrade.yml run of ${sha} upgraded from each of $(printf '%s\n' "${releases}" | paste -sd, - | sed 's/,/, /g') in every part ($(printf '%s' "${parts}" | sed 's/ /, /g')); a release requires one (#3373). Dispatch upgrade.yml on the tag (--ref <tag>) for the commit, then re-run this release's failed jobs" >&2
exit 1
