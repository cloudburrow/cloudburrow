#!/usr/bin/env bash
# wait-artifact.sh <deadline> <name>...: waits until this workflow run has
# an artifact of every name given, or until <deadline> (seconds since the
# epoch), asking the API every WAIT_ARTIFACT_POLL (10) seconds. It exits 0
# when they are all there, and 1 at the deadline, naming those missing in
# a ::warning. A failed API call is no answer: the next poll asks again, so
# the script never fails on one (each call is bounded, docs/ci.md "Bounded
# network calls").
#
# ci.yml's build and build-onnx jobs compile the CLI's other packages
# while the embedded job builds the storage server and logging agent the
# CLI embeds, then wait here for those binaries rather than in `needs:`,
# which would start them only after the embedded job ended (#2730); on 1
# they build the binaries themselves.
#
# Needs GH_TOKEN (actions: read), GITHUB_REPOSITORY, GITHUB_RUN_ID, curl
# and jq.
set -euo pipefail

[ $# -ge 2 ] || { echo "usage: wait-artifact.sh <deadline> <name>..." >&2; exit 2; }
deadline=$1
shift
: "${GH_TOKEN:?wait-artifact.sh needs GH_TOKEN}" "${GITHUB_REPOSITORY:?}" "${GITHUB_RUN_ID:?}"
poll=${WAIT_ARTIFACT_POLL:-10}
api=${GITHUB_API_URL:-https://api.github.com}/repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/artifacts
began=$(date +%s)
missing=("$@")
while :; do
  left=()
  for name in "${missing[@]}"; do
    n=$(curl -fsS --connect-timeout 10 --max-time 20 -H "Authorization: Bearer $GH_TOKEN" \
      -H "Accept: application/vnd.github+json" "$api?name=$name&per_page=1" 2>/dev/null |
      jq -r '[.artifacts[] | select(.expired | not)] | length' 2>/dev/null) || n=""
    [ "${n:-0}" -gt 0 ] 2>/dev/null || left+=("$name")
  done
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
