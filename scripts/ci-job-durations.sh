#!/bin/sh
# ci-job-durations.sh: fails when a job of a workflow run took longer than
# the limit, 15 minutes unless given (docs/ci.md, "No job over 15 minutes").
# ci.yml's ci-green runs it on its own run, so a job that grows past the
# limit fails the required check by name, rather than only when it reaches
# its timeout-minutes: a job whose timeout was raised, or one that is
# simply slow, is caught the run it happens.
#
#   ci-job-durations.sh <owner/repo> <run-id> <attempt> [<max-minutes>]
#
# A job's time is the time a runner had it: from its first step's
# started_at to its last step's completed_at. The job's own started_at is
# when it was queued, not when a runner took it (run 46285930834: jobs
# waiting for one of the runners showed 13 minutes and more before their
# first step), so a job's started_at and completed_at are used only for a
# job with no timed steps. Jobs not
# yet completed (ci-green itself) are left out. Prints every job's minutes,
# longest first, and with GITHUB_STEP_SUMMARY set the ones over the limit
# there too. Needs gh, authenticated with actions: read, and jq.
set -eu

repo=${1:?usage: ci-job-durations.sh <owner/repo> <run-id> <attempt> [<max-minutes>]}
run=${2:?usage: ci-job-durations.sh <owner/repo> <run-id> <attempt> [<max-minutes>]}
attempt=${3:?usage: ci-job-durations.sh <owner/repo> <run-id> <attempt> [<max-minutes>]}
max=${4:-15}
case "$max" in '' | *[!0-9]*) echo "ci-job-durations.sh: the limit must be whole minutes, not $max" >&2; exit 2 ;; esac

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# --paginate prints one JSON object a page; jq reads them in turn. Pages of
# 30: GitHub answers 502 for pages of 100 of this run's ~250 jobs (run
# 46370230558's ci-green failed on attempts 2 and 3 that way). A failed
# fetch is tried again, up to 5 times, before the check fails.
n=0
until gh api --paginate "repos/${repo}/actions/runs/${run}/attempts/${attempt}/jobs?per_page=30" >"$tmp/jobs.json"; do
  n=$((n + 1))
  [ "$n" -lt 5 ] || { echo "ci-job-durations.sh: could not list the run's jobs after $n tries" >&2; exit 1; }
  sleep $((n * 10))
done
jq -r '.jobs[]
  | select(.status == "completed" and .started_at != null and .completed_at != null)
  | [(.steps // [])[] | select(.started_at != null and .completed_at != null)] as $steps
  | (if ($steps | length) > 0
     then ($steps | map(.completed_at | fromdateiso8601) | max) - ($steps | map(.started_at | fromdateiso8601) | min)
     else (.completed_at | fromdateiso8601) - (.started_at | fromdateiso8601) end) as $secs
  | [$secs, .conclusion, .name]
  | @tsv' "$tmp/jobs.json" | LC_ALL=C sort -t "	" -k1,1nr >"$tmp/durations"

n=$(wc -l <"$tmp/durations" | tr -d ' ')
[ "$n" -gt 0 ] || { echo "ci-job-durations.sh: run ${run} attempt ${attempt} lists no completed job" >&2; exit 1; }

echo "== the ${n} completed jobs of run ${run} (attempt ${attempt}), longest first, in minutes:"
awk -F '\t' '{ printf "%6.1f  %-9s %s\n", $1 / 60, $2, $3 }' "$tmp/durations"

awk -F '\t' -v max="$max" '$1 > max * 60' "$tmp/durations" >"$tmp/over"
if [ -s "$tmp/over" ]; then
  echo "::error title=Jobs over ${max} minutes::$(wc -l <"$tmp/over" | tr -d ' ') job(s) took longer than ${max} minutes; split them (docs/ci.md, \"No job over 15 minutes\")"
  awk -F '\t' -v max="$max" '{ printf "over %d minutes: %s took %.1f\n", max, $3, $1 / 60 }' "$tmp/over"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    {
      echo "### Jobs over ${max} minutes"
      echo
      awk -F '\t' '{ printf "- `%s`: %.1f minutes\n", $3, $1 / 60 }' "$tmp/over"
    } >>"$GITHUB_STEP_SUMMARY"
  fi
  exit 1
fi
echo "== every job took ${max} minutes or less"
