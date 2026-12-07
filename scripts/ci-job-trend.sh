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
# actions: read, and jq.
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

# gh api, tried again up to 5 times (GitHub answers 502 now and then).
api() {
  n=0
  until gh api "$@"; do
    n=$((n + 1))
    [ "$n" -lt 5 ] || { echo "ci-job-trend.sh: gh api $* failed $n times" >&2; return 1; }
    sleep $((n * 10))
  done
}

api "repos/${repo}/actions/runs/${run}" --jq '[.workflow_id, .head_branch, .created_at] | @tsv' >"$tmp/run"
IFS='	' read -r workflow branch created <"$tmp/run"
[ -n "$workflow" ] && [ -n "$branch" ] || { echo "ci-job-trend.sh: run ${run} has no workflow or branch" >&2; exit 1; }

# This run first, then the earlier ones, newest first: "<run> <attempt>".
echo "$run $attempt" >"$tmp/runs"
want=$((runs - 1))
if [ "$want" -gt 0 ]; then
  api "repos/${repo}/actions/workflows/${workflow}/runs?branch=${branch}&event=push&status=completed&per_page=30" \
    --jq ".workflow_runs[] | select(.id != ${run} and .created_at < \"${created}\" and .conclusion != \"cancelled\") | \"\(.id) \(.run_attempt)\"" >"$tmp/earlier"
  head -n "$want" "$tmp/earlier" >>"$tmp/runs"
fi
have=$(wc -l <"$tmp/runs" | tr -d ' ')

# Each run's jobs, fetched side by side (about 15 pages of 30 a run): run
# index (1 is this one), seconds, name.
i=0
while read -r r a; do
  i=$((i + 1))
  sh "$here/ci-job-durations.sh" -t "$repo" "$r" "$a" </dev/null >"$tmp/run-$i.tsv" &
  echo "$!" >"$tmp/pid-$i"
done <"$tmp/runs"
i=1
while [ "$i" -le "$have" ]; do
  wait "$(cat "$tmp/pid-$i")" || { echo "ci-job-trend.sh: could not time the jobs of run $(sed -n "${i}p" "$tmp/runs")" >&2; exit 1; }
  awk -F '\t' -v i="$i" '{ print i "\t" $1 "\t" $3 }' "$tmp/run-$i.tsv" >>"$tmp/jobs"
  i=$((i + 1))
done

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
