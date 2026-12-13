#!/bin/sh
# ci-job-durations.sh: fails when a job of a workflow run took longer than
# the limit, 15 minutes unless given (docs/ci.md, "No job over 15 minutes").
# ci.yml's ci-green runs it on its own run, so a job that grows past the
# limit fails the required check by name, rather than only when it reaches
# its timeout-minutes: a job whose timeout was raised, or one that is
# simply slow, is caught the run it happens.
#
#   ci-job-durations.sh <owner/repo> <run-id> <attempt> [<max-minutes> [<budgets>]]
#   ci-job-durations.sh -t <owner/repo> <run-id> <attempt>
#
# With -t it prints each completed job's seconds, conclusion and name, a
# tab between them, longest first, and checks nothing
# (scripts/ci-job-trend.sh reads several runs' that way). With
# CI_JOB_DURATIONS_OUT set it also writes those lines to that file.
#
# A budgets file (scripts/ci-job-budgets.tsv) holds some jobs to less than
# the limit: each line is minutes, a tab, and an extended regular
# expression; a job whose name the first matching line's expression matches
# fails past that line's minutes. A budget over the limit is refused, so the
# file can only tighten it.
#
# A job's time is the time a runner had it: from its first step's
# started_at to its last step's completed_at. The job's own started_at is
# when it was queued, not when a runner took it (run 46285930834: jobs
# waiting for one of the runners showed 13 minutes and more before their
# first step), so a job's started_at and completed_at are used only for a
# job with no timed steps. Jobs not
# yet completed (ci-green itself) are left out. Prints every job's minutes,
# longest first, and with GITHUB_STEP_SUMMARY set the ones over the limit
# there too. Needs gh, authenticated with actions: read, jq, and
# .github/scripts/gh-api.sh beside scripts/ (a sparse checkout takes both).
set -eu

usage="usage: ci-job-durations.sh [-t] <owner/repo> <run-id> <attempt> [<max-minutes> [<budgets>]]"
tsv=""
if [ "${1:-}" = -t ]; then tsv=1; shift; fi
repo=${1:?$usage}
run=${2:?$usage}
attempt=${3:?$usage}
max=${4:-15}
budgets=${5:-}
case "$max" in '' | *[!0-9]*) echo "ci-job-durations.sh: the limit must be whole minutes, not $max" >&2; exit 2 ;; esac
if [ -n "$budgets" ]; then
  [ -r "$budgets" ] || { echo "ci-job-durations.sh: cannot read the budgets file $budgets" >&2; exit 2; }
  # minutes<TAB>regex, whole minutes no more than the limit.
  awk -F '\t' -v max="$max" '!/^#/ && NF {
      if (NF != 2 || $1 !~ /^[0-9]+$/ || $2 == "") { printf "ci-job-durations.sh: %s:%d is not minutes<TAB>regex\n", FILENAME, FNR; bad = 1 }
      else if ($1 + 0 > max + 0) { printf "ci-job-durations.sh: %s:%d gives %s minutes, more than the limit of %s\n", FILENAME, FNR, $1, max; bad = 1 }
    } END { exit bad }' "$budgets" >&2 || exit 2
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# One listing of the run's jobs, a page at a time. Pages of 30: GitHub
# answers 502 for pages of 100 of this run's ~250 jobs (run 46370230558's
# ci-green failed on attempts 2 and 3 that way). A page that fails is asked
# again, alone, through .github/scripts/gh-api.sh: GitHub's rate limit is
# waited out (Retry-After, or the reset `gh api rate_limit` gives), other
# failures tried 5 times, all within CI_JOB_DURATIONS_SECONDS (240) of the
# start, which fits the 5 minutes of the workflows' durations jobs.
# Landing 206's ci-green (run 49104290315) failed here on "API rate limit
# exceeded for installation" five times in 100 s, every job it checks
# having passed (#2816). When the bound runs out the check fails, saying
# it could not run: it never passes unchecked.
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=/dev/null # checked on its own (ci.yml's check)
. "$here/../.github/scripts/gh-api.sh"
gh_api_init ci-job-durations.sh "${CI_JOB_DURATIONS_SECONDS:-240}"
# shellcheck disable=SC2034 # gh-api.sh's settings
GH_API_TRIES=5
# shellcheck disable=SC2034
GH_API_BACKOFF=10
: >"$tmp/jobs.json"
page=1
while :; do
  if ! gh_api_gh "page $page of the jobs of run ${run} (attempt ${attempt})" api \
    "repos/${repo}/actions/runs/${run}/attempts/${attempt}/jobs?per_page=30&page=${page}" >"$tmp/page.json"; then
    why="could not list the jobs of run ${run} (attempt ${attempt}) within ${CI_JOB_DURATIONS_SECONDS:-240} s (the lines above say why)"
    [ -z "$tsv" ] || { echo "ci-job-durations.sh: $why" >&2; exit 1; }
    echo "::error title=15-minute check not run::$why, so no job was checked against its limit; re-run this job once GitHub's API answers"
    exit 1
  fi
  cat "$tmp/page.json" >>"$tmp/jobs.json"
  got=$(jq '.jobs | length' "$tmp/page.json")
  total=$(jq '.total_count // 0' "$tmp/page.json")
  [ "$got" -eq 30 ] && [ $((page * 30)) -lt "$total" ] || break
  page=$((page + 1))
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
# With CI_JOB_DURATIONS_OUT set, the -t lines go to that file too: ci-green
# keeps them as the run's ci-job-durations artifact, which
# scripts/ci-job-trend.sh reads for this run and the later ones in place of
# the jobs' pages (#2621).
if [ -n "${CI_JOB_DURATIONS_OUT:-}" ]; then cp "$tmp/durations" "$CI_JOB_DURATIONS_OUT"; fi
if [ -n "$tsv" ]; then
  cat "$tmp/durations"
  exit 0
fi

# Each job's own limit: its budget's, or max. seconds, conclusion, name, limit.
awk -F '\t' -v max="$max" -v budgets="$budgets" '
  BEGIN {
    n = 0
    if (budgets != "") while ((getline line < budgets) > 0) {
      if (line ~ /^#/ || line == "") continue
      split(line, f, "\t"); n++; mins[n] = f[1] + 0; re[n] = f[2]
    }
  }
  {
    lim = max
    for (i = 1; i <= n; i++) if ($3 ~ re[i]) { lim = mins[i]; break }
    print $0 "\t" lim
  }' "$tmp/durations" >"$tmp/limits"

echo "== the ${n} completed jobs of run ${run} (attempt ${attempt}), longest first, in minutes (and each one's limit):"
awk -F '\t' '{ printf "%6.1f  %-9s %s (%d)\n", $1 / 60, $2, $3, $4 }' "$tmp/limits"

awk -F '\t' '$1 > $4 * 60' "$tmp/limits" >"$tmp/over"
if [ -s "$tmp/over" ]; then
  echo "::error title=Jobs over their limit::$(wc -l <"$tmp/over" | tr -d ' ') job(s) took longer than their limit (${max} minutes, or the job's budget); split them (docs/ci.md, \"No job over 15 minutes\")"
  awk -F '\t' '{ printf "over %d minutes: %s took %.1f\n", $4, $3, $1 / 60 }' "$tmp/over"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    {
      echo "### Jobs over their limit"
      echo
      awk -F '\t' '{ printf "- `%s`: %.1f minutes, over %d\n", $3, $1 / 60, $4 }' "$tmp/over"
    } >>"$GITHUB_STEP_SUMMARY"
  fi
  exit 1
fi
echo "== every job took ${max} minutes or less, and no job more than its budget"
