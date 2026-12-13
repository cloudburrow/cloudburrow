#!/bin/sh
# ci-job-trend.sh: fails when a job took longer than the limit, 12 minutes
# unless given, in each of the last runs of its workflow on its branch, 3
# unless given (docs/ci.md, "No job over 15 minutes"; #2621). ci.yml's
# ci-green runs it on pushes to main, after scripts/ci-job-durations.sh
# has held every job of its own run to 15: a job at 12 to 15 minutes passes
# that check but has three minutes or less to spare on a slower runner, so
# a job that stays over 12 run after run fails main, naming it, before it
# reaches its 15. One slow run does not: a runner's speed varies (the macOS
# race build took 5.2 to 15.6 minutes in the six main runs of 2026-12-06),
# so the job must be over the limit in every one of the runs.
#
#   ci-job-trend.sh <owner/repo> <run-id> <attempt> [<max-minutes> [<runs> [<allowances>]]]
#
# An allowances file (scripts/ci-job-trend-allowances.tsv) lets a job no
# split can bring under the limit, a single test longer than a part's
# share, run longer here: each line is minutes, a tab, and an extended
# regular expression over the job's name; the first matching line gives
# the job its minutes, which may be no more than 15, the limit every job is
# held to whatever this file says (scripts/ci-job-durations.sh). Each
# line's comment names the test and the issue that tracks it.
#
# The runs are this run attempt and the <runs> - 1 newest completed push
# runs of the same workflow on the same branch created before it, each at
# its latest attempt; a cancelled run (a newer push cancels one in progress)
# is passed over. A job is known by its name, so a job split or renamed
# starts again from its first run under the new name. Its time is
# scripts/ci-job-durations.sh's: from its first step's start to its last
# step's end. Prints every job over the limit in this run with its time in
# each run (newest first), warns of the ones not over it in every run, and
# with GITHUB_STEP_SUMMARY set lists the failing ones there. With fewer
# earlier runs than that (a new workflow or branch), no job can be over the
# limit in all of them and the check passes. Needs gh, authenticated with
# actions: read, jq, unzip and .github/scripts/gh-api.sh.
#
# Few API calls, and never failing on GitHub's own trouble (#2621): this
# run's jobs come from CI_JOB_TREND_THIS_RUN when it names a file of
# scripts/ci-job-durations.sh's -t lines (ci-green's 15-minute check wrote
# them, CI_JOB_DURATIONS_OUT, from the pages it read anyway), and each
# earlier run's from its ci-job-durations artifact (that same file, which
# ci-green keeps for 7 days): two calls a run, where its jobs take about 16
# pages of 30. A run without the artifact (older, or expired) is timed from
# its jobs' pages as before. A run whose times cannot be read, after the
# retries, is left out with a warning, and with fewer runs than <runs> no
# job can fail: the check fails only on times it read, never on an API
# error (the 15-minute check still holds every job of this run).
set -eu

usage="usage: ci-job-trend.sh <owner/repo> <run-id> <attempt> [<max-minutes> [<runs> [<allowances>]]]"
repo=${1:?$usage}
run=${2:?$usage}
attempt=${3:?$usage}
max=${4:-12}
runs=${5:-3}
case "$max" in '' | *[!0-9]*) echo "ci-job-trend.sh: the limit must be whole minutes, not $max" >&2; exit 2 ;; esac
allow=${6:-}
case "$runs" in '' | *[!0-9]* | 0) echo "ci-job-trend.sh: the runs must be a whole number from 1, not $runs" >&2; exit 2 ;; esac
if [ -n "$allow" ]; then
  [ -r "$allow" ] || { echo "ci-job-trend.sh: cannot read the allowances file $allow" >&2; exit 2; }
  # minutes<TAB>regex, whole minutes no more than 15.
  awk -F '\t' '!/^#/ && NF {
      if (NF != 2 || $1 !~ /^[0-9]+$/ || $2 == "") { printf "ci-job-trend.sh: %s:%d is not minutes<TAB>regex\n", FILENAME, FNR; bad = 1 }
      else if ($1 + 0 > 15) { printf "ci-job-trend.sh: %s:%d gives %s minutes, more than the 15 every job is held to\n", FILENAME, FNR, $1; bad = 1 }
    } END { exit bad }' "$allow" >&2 || exit 2
fi
here=$(cd "$(dirname "$0")" && pwd)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# gh api through .github/scripts/gh-api.sh: GitHub's rate limit waited
# out, other failures (GitHub answers 502 now and then) tried 5 times, and
# every call, wait and run's pages within CI_JOB_TREND_SECONDS (150) of the
# start, which with the 15-minute check's 360 fits ci-green's 10 minutes
# (#2816). A call still failing at the bound is an API error: the run is
# left out, as before.
# shellcheck source=/dev/null # checked on its own (ci.yml's check)
. "$here/../.github/scripts/gh-api.sh"
gh_api_init ci-job-trend.sh "${CI_JOB_TREND_SECONDS:-150}"
# shellcheck disable=SC2034 # gh-api.sh's settings
GH_API_TRIES=5
# shellcheck disable=SC2034
GH_API_BACKOFF=10
api() { gh_api_gh "gh api $1" api "$@"; }

# skip <why>: GitHub could not be read; the check passes, saying why.
skip() {
  echo "::warning title=Job trend not checked::$1; no job is held to ${max} minutes over the last ${runs} runs this time"
  exit 0
}

# run_times <run> <attempt> <out>: the run's -t lines, from its
# ci-job-durations artifact when it has one, else from its jobs' pages.
run_times() {
  url=$(api "repos/${repo}/actions/runs/$1/artifacts?name=ci-job-durations" \
    --jq '[.artifacts[] | select(.expired | not)][0].archive_download_url // empty') || url=""
  if [ -n "$url" ] && api "$url" >"$3.zip" && unzip -p "$3.zip" durations.tsv >"$3" && [ -s "$3" ]; then
    return 0
  fi
  left=$(gh_api_left)
  [ "$left" -gt 0 ] || return 1
  CI_JOB_DURATIONS_SECONDS=$left sh "$here/ci-job-durations.sh" -t "$repo" "$1" "$2" </dev/null >"$3"
}

api "repos/${repo}/actions/runs/${run}" --jq '[.workflow_id, .head_branch, .created_at] | @tsv' >"$tmp/run" ||
  skip "could not read run ${run}"
IFS='	' read -r workflow branch created <"$tmp/run"
[ -n "$workflow" ] && [ -n "$branch" ] || { echo "ci-job-trend.sh: run ${run} has no workflow or branch" >&2; exit 1; }

# This run first, then the earlier ones, newest first: "<run> <attempt>".
echo "$run $attempt" >"$tmp/runs"
want=$((runs - 1))
if [ "$want" -gt 0 ]; then
  api "repos/${repo}/actions/workflows/${workflow}/runs?branch=${branch}&event=push&status=completed&per_page=30" \
    --jq ".workflow_runs[] | select(.id != ${run} and .created_at < \"${created}\" and .conclusion != \"cancelled\") | \"\(.id) \(.run_attempt)\"" >"$tmp/earlier" ||
    skip "could not list the earlier runs of workflow ${workflow} on ${branch}"
  head -n "$want" "$tmp/earlier" >>"$tmp/runs"
fi

# Each run's times, read side by side; this run's from
# CI_JOB_TREND_THIS_RUN when it names a file.
i=0
while read -r r a; do
  i=$((i + 1))
  if [ "$i" = 1 ] && [ -s "${CI_JOB_TREND_THIS_RUN:-}" ]; then
    cp "$CI_JOB_TREND_THIS_RUN" "$tmp/run-1.tsv"
    echo "" >"$tmp/pid-1"
    continue
  fi
  run_times "$r" "$a" "$tmp/run-$i.tsv" &
  echo "$!" >"$tmp/pid-$i"
done <"$tmp/runs"
# Run index (1 is this one, the runs read numbered in order), seconds,
# name; a run that could not be read is left out, with a warning.
i=1 have=0
while read -r r a; do
  pid=$(cat "$tmp/pid-$i")
  if [ -n "$pid" ] && ! wait "$pid"; then
    [ "$i" -gt 1 ] || skip "could not time the jobs of this run (${r})"
    echo "::warning title=Run left out of the job trend::could not time the jobs of run ${r}"
    i=$((i + 1))
    continue
  fi
  have=$((have + 1))
  awk -F '\t' -v i="$have" '{ print i "\t" $1 "\t" $3 }' "$tmp/run-$i.tsv" >>"$tmp/jobs"
  echo "$r $a" >>"$tmp/read"
  i=$((i + 1))
done <"$tmp/runs"
mv "$tmp/read" "$tmp/runs"

echo "== jobs over ${max} minutes in run ${run} (attempt ${attempt}), and in the $((have - 1)) earlier run(s): $(sed 1d "$tmp/runs" | cut -d' ' -f1 | paste -sd' ' -)"
# For each job over the limit in this run: its minutes in every run, "-"
# where it did not run, and whether it was over in all <runs> of them.
# A job an allowance names is held to its minutes instead, and marked so.
awk -F '\t' -v max="$max" -v have="$have" -v runs="$runs" -v allow="$allow" '
  BEGIN {
    n = 0
    if (allow != "") while ((getline l < allow) > 0) {
      if (l ~ /^#/ || l == "") continue
      split(l, f, "\t"); n++; mins[n] = f[1] + 0; re[n] = f[2]
    }
  }
  { secs[$1, $3] = $2; if ($1 == 1) names[$3] = 1 }
  END {
    for (name in names) {
      lim = max; tag = ""
      for (j = 1; j <= n; j++) if (name ~ re[j]) { lim = mins[j]; tag = sprintf(" (allowed %d)", lim); break }
      if (secs[1, name] <= max * 60) continue
      line = ""; over = 0
      for (i = 1; i <= have; i++) {
        if ((i, name) in secs) {
          line = line sprintf(" %5.1f", secs[i, name] / 60)
          if (secs[i, name] > lim * 60) over++
        } else line = line "     -"
      }
      print ((have >= runs && over == runs) ? "fail" : "warn") "\t" line "\t" name tag
    }
  }' "$tmp/jobs" | LC_ALL=C sort >"$tmp/over"

if [ ! -s "$tmp/over" ]; then
  echo "== no job took longer than ${max} minutes in this run"
  exit 0
fi
awk -F '\t' '{ printf "%s %s  %s\n", $1, $2, $3 }' "$tmp/over"
awk -F '\t' -v max="$max" '$1 == "warn" { printf "::warning title=Job over %d minutes::%s took over %d minutes in this run (minutes, newest run first:%s)\n", max, $3, max, $2 }' "$tmp/over"
if grep -q '^fail' "$tmp/over"; then
  echo "::error title=Jobs over ${max} minutes in ${runs} runs::$(grep -c '^fail' "$tmp/over") job(s) took longer than ${max} minutes (or their allowance) in each of the last ${runs} runs; split or rebalance them (docs/ci.md, \"No job over 15 minutes\")"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    {
      echo "### Jobs over ${max} minutes in each of the last ${runs} runs"
      echo
      awk -F '\t' '$1 == "fail" { printf "- `%s`: minutes, newest run first:%s\n", $3, $2 }' "$tmp/over"
    } >>"$GITHUB_STEP_SUMMARY"
  fi
  exit 1
fi
echo "== no job took longer than ${max} minutes in each of the last ${runs} runs"
