#!/usr/bin/env bash
# wait-artifact.sh <deadline> <name>...: waits until this workflow run has
# an artifact of every name given, or until <deadline> (seconds since the
# epoch), asking every WAIT_ARTIFACT_POLL (10) seconds. It exits 0 when
# they are all there, and 1 at the deadline, naming those missing in a
# ::warning. A failed call is no answer: the next poll asks again, so the
# script never fails on one (each call is bounded, docs/ci.md "Bounded
# network calls").
#
# ci.yml's build and build-onnx jobs compile the CLI's other packages
# while the embedded job builds the storage server and logging agent the
# CLI embeds, then wait here for those binaries rather than in `needs:`,
# which would start them only after the embedded job ended (#2730); on 1
# they build the binaries themselves.
#
# It asks the Actions results service, as actions/download-artifact does,
# with the token .github/actions/results-token hands the job
# (FETCH_RESULTS_*): one ListArtifacts call a poll, and no GitHub REST API
# call, which GITHUB_TOKEN has 1,000 of an hour for the repository (main
# run 49198198654; docs/ci.md, "Artifacts without the REST API"). In
# GitHub Actions without that token it refuses to run; outside Actions
# (the tests) it asks the REST API with GH_TOKEN (actions: read), one call
# a name a poll.
#
# Needs GITHUB_REPOSITORY, GITHUB_RUN_ID, curl and jq.
set -euo pipefail

[ $# -ge 2 ] || { echo "usage: wait-artifact.sh <deadline> <name>..." >&2; exit 2; }
deadline=$1
shift
: "${GITHUB_REPOSITORY:?}" "${GITHUB_RUN_ID:?}"
results=0
if [ -n "${FETCH_RESULTS_TOKEN_FILE:-}" ]; then
  : "${FETCH_RESULTS_URL:?}" "${FETCH_RESULTS_RUN:?}" "${FETCH_RESULTS_JOB:?}"
  # Read once, into a variable no child inherits (fetch-artifact.sh's).
  results_token=$(cat "$FETCH_RESULTS_TOKEN_FILE" 2>/dev/null) || results_token=""
  [ -n "$results_token" ] || { echo "::error title=wait-artifact.sh::the results service token file $FETCH_RESULTS_TOKEN_FILE cannot be read" >&2; exit 1; }
  results=1
elif [ "${GITHUB_ACTIONS:-}" = true ]; then
  echo "::error title=wait-artifact.sh::this job did not run .github/actions/results-token before wait-artifact.sh: without it every poll costs GitHub REST API calls (main run 49198198654); add \"- uses: ./.github/actions/results-token\" after the job's checkout" >&2
  exit 1
else
  : "${GH_TOKEN:?wait-artifact.sh needs GH_TOKEN}"
fi
poll=${WAIT_ARTIFACT_POLL:-10}
api=${GITHUB_API_URL:-https://api.github.com}/repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/artifacts

# names: the names of the run's artifacts, one a line, from one call of the
# results service; nothing when the call failed.
names() {
  local req
  req=$(jq -cn --arg r "$FETCH_RESULTS_RUN" --arg j "$FETCH_RESULTS_JOB" '{workflow_run_backend_id: $r, workflow_job_run_backend_id: $j}')
  # The token as a header from a pipe: on no command line.
  curl -fsS --connect-timeout 10 --max-time 20 -X POST -H @<(printf 'Authorization: Bearer %s\n' "$results_token") \
    -H "Content-Type: application/json" --data "$req" \
    "${FETCH_RESULTS_URL%/}/twirp/github.actions.results.api.v1.ArtifactService/ListArtifacts" 2>/dev/null |
    jq -r '(.artifacts // [])[].name' 2>/dev/null || true
}

began=$(date +%s)
missing=("$@")
while :; do
  left=()
  if [ "$results" = 1 ]; then
    have=$(names)
    for name in "${missing[@]}"; do
      grep -qxF -- "$name" <<<"$have" || left+=("$name")
    done
  else
    for name in "${missing[@]}"; do
      n=$(curl -fsS --connect-timeout 10 --max-time 20 -H "Authorization: Bearer $GH_TOKEN" \
        -H "Accept: application/vnd.github+json" "$api?name=$name&per_page=1" 2>/dev/null |
        jq -r '[.artifacts[] | select(.expired | not)] | length' 2>/dev/null) || n=""
      [ "${n:-0}" -gt 0 ] 2>/dev/null || left+=("$name")
    done
  fi
  if [ ${#left[@]} -eq 0 ]; then
    echo "wait-artifact.sh: $* there after $(($(date +%s) - began)) s"
    exit 0
  fi
  missing=("${left[@]}")
  if [ "$(($(date +%s) + poll))" -gt "$deadline" ]; then
    echo "::warning title=wait-artifact.sh::not uploaded after $(($(date +%s) - began)) s: ${missing[*]}"
    exit 1
  fi
  sleep "$poll"
done
