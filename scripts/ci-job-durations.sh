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
# there too. Needs gh, authenticated with actions: read, and jq.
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
