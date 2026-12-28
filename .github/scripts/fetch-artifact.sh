#!/usr/bin/env bash
# fetch-artifact.sh: downloads artifacts of this workflow run into a
# directory, as actions/download-artifact does, but each artifact's blob in
# parallel ranges (docs/ci.md, "Artifacts in parallel ranges").
#
#   fetch-artifact.sh <dir> <name or glob>...
#   fetch-artifact.sh --from-main <dir> <name>...
#   fetch-artifact.sh --from-main --lookup <name>
#
# With --from-main each plain name is instead the newest unexpired artifact
# of that name that an earlier run on main of this repository (not a fork's,
# not this run) uploaded, and the script exits 3 when there is none. With
# --lookup it downloads nothing and prints found=true or found=false, for
# $GITHUB_OUTPUT. nightly-sql-ephemeral.yml carries its large builds (the
# Dataflow templates, the Ranger Admin image, the Spark jars) from night to
# night this way, as artifacts, not in the Actions cache, whose 10 GB has
# no room for them (docs/ci.md, "The Actions cache budget").
#
# A name with a * or ? is a glob over the run's artifacts (vm-image-*), each
# match extracted into <dir> (download-artifact's merge-multiple), from a
# listing checked whole (list, below); a plain name is asked of the API by
# name, and must exist. The script fails unless every match was fetched. Each artifact's zip is checked against the digest the
# API gives (download-artifact's digest-mismatch: error), extracted, and
# deleted, and its size, time and rate are printed.
#
# Why: at 60 concurrent jobs the artifact store gave each single-stream
# download 3 to 16 MB/s (PR #2456's run 47197909045: a 2 GB
# instance-images-storage took 146 to 619 s, the "Restore the shard's
# instance images" step 43 times over 120 s), while the same jobs restored
# actions/cache's segmented downloads at 63 to 265 MB/s. The blob takes
# HTTP range requests, and its rate is per stream: 8 ranges moved 5.8 times
# a single stream's bytes in the same 15 s.
#
# Needs GITHUB_REPOSITORY and GITHUB_RUN_ID; the results-token action's
# FETCH_RESULTS_* variables in GitHub Actions (but --from-main), else
# GH_TOKEN (actions: read); and curl, jq, unzip and sha256sum. An artifact comes in chunks of
# FETCH_CHUNK_MB (32) MB, FETCH_STREAMS (16) at once; a chunk on its way
# over FETCH_HEDGE_SECONDS (20) when no stream has another to take is
# requested again, on a new connection, and again each FETCH_HEDGE_SECONDS
# its newest copy has been on its way, up to FETCH_HEDGES (5) more copies,
# and the first whole copy wins (fetch, worker). With
# FETCH_ARTIFACT_LOG, a line
# "<artifact>\t<seconds>" is appended there for each artifact, which the
# compat job's setup check names when setup ran long. With
# FETCH_ARTIFACT_FAILED, a line "<artifact>\t<why>" is appended there for
# each artifact of this run that could not be listed or downloaded (an
# API call that failed, a range that failed, a digest that did not match:
# what a new runner may well get), never for one that does not exist; the
# compat job's setup refuses its tests on it, and the part is retried
# (scripts/compat-refusal.sh download-failed, #3364). Not with --from-main,
# whose artifacts are optional.
#
# In a job that ran .github/actions/results-token first
# (FETCH_RESULTS_TOKEN_FILE set), the run's artifacts are listed, and their
# download URLs asked for, of the Actions results service with this job's
# runtime token, as actions/download-artifact does, and no GitHub REST API
# call is made: GITHUB_TOKEN has 1,000 REST requests an hour for the
# repository, and main run 49198198654 (Landing 216) failed 42 compat
# parts on it when some 360 parts each made about ten of them here
# (docs/ci.md, "Artifacts without the REST API"). Elsewhere in GitHub
# Actions the script refuses to run but with --from-main (an earlier run's
# artifacts, which only the REST API lists); outside Actions (the tests)
# it uses the REST API with GH_TOKEN.
#
# Every call is bounded, and the script gives up with an ::error naming
# what it was fetching and why, rather than wait on a stalled connection
# (docs/ci.md, "Bounded network calls"): main's run 47796761772's
# crossservice 13/27 printed nothing for 8 minutes in an API call that
# retried but had no --max-time, until the job's 15 minutes cancelled it.
# An API call's try has FETCH_API_SECONDS (30), and is tried 4 times; a
# range fails a try when no byte came for FETCH_STALL_SECONDS (60); and
# the whole invocation has FETCH_ARTIFACT_SECONDS (480), and never runs
# past SETUP_DEADLINE (seconds since the epoch) when that is set, which
# the compat job sets so that setup gives up before its 15 minutes do. A
# download prints its bytes so far every 30 s.
set -euo pipefail

usage="usage: fetch-artifact.sh [--from-main] <dir> <name or glob>... | --from-main --lookup <name>"
from_main=0
lookup=0
if [ "${1:-}" = --from-main ]; then
  from_main=1
  shift
  if [ "${1:-}" = --lookup ]; then
    lookup=1
    shift
    [ $# -eq 1 ] || { echo "$usage" >&2; exit 2; }
    set -- "" "$1"
  fi
fi
[ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }
dest=$1
shift
# results: 1 when the run's artifacts come through the results service
# (.github/actions/results-token), 0 through the REST API.
results=0
if [ "$from_main" = 0 ] && [ -n "${FETCH_RESULTS_TOKEN_FILE:-}" ]; then
  : "${FETCH_RESULTS_URL:?fetch-artifact.sh: FETCH_RESULTS_TOKEN_FILE is set but not FETCH_RESULTS_URL}" \
    "${FETCH_RESULTS_RUN:?fetch-artifact.sh: FETCH_RESULTS_RUN is not set}" "${FETCH_RESULTS_JOB:?fetch-artifact.sh: FETCH_RESULTS_JOB is not set}"
  # Read once, into a variable no child inherits: the job drops the file
  # before its tests ("Drop the artifact service token"), and kindblock
  # hands its on-demand fetches the token on a pipe (/dev/fd/3), which
  # can be read once.
  results_token=$(cat "$FETCH_RESULTS_TOKEN_FILE" 2>/dev/null) || results_token=""
  [ -n "$results_token" ] || { echo "::error title=fetch-artifact.sh::the results service token file $FETCH_RESULTS_TOKEN_FILE cannot be read" >&2; exit 1; }
  results=1
elif [ "$from_main" = 0 ] && [ "${GITHUB_ACTIONS:-}" = true ]; then
  echo "::error title=fetch-artifact.sh::this job did not run .github/actions/results-token before fetch-artifact.sh: without it every artifact costs GitHub REST API calls, and a run's parts spend GITHUB_TOKEN's 1,000 requests an hour (main run 49198198654); add \"- uses: ./.github/actions/results-token\" after the job's checkout" >&2
  exit 1
else
  : "${GH_TOKEN:?fetch-artifact.sh needs GH_TOKEN}"
fi
: "${GITHUB_REPOSITORY:?}" "${GITHUB_RUN_ID:?}"
streams=${FETCH_STREAMS:-16}
api=${GITHUB_API_URL:-https://api.github.com}/repos/$GITHUB_REPOSITORY
api_secs=${FETCH_API_SECONDS:-30}
stall=${FETCH_STALL_SECONDS:-60}
hedge=${FETCH_HEDGE_SECONDS:-20}
hedges=${FETCH_HEDGES:-5}
# The API calls, and the waits for GitHub's rate limit, are gh-api.sh's.
# shellcheck source=.github/scripts/gh-api.sh
. "$(dirname "${BASH_SOURCE[0]}")/gh-api.sh"
gh_api_init fetch-artifact.sh "${FETCH_ARTIFACT_SECONDS:-480}" "${SETUP_DEADLINE:-}" "setup's deadline (SETUP_DEADLINE)"
[ -n "${SETUP_DEADLINE:-}" ] && [ "$SETUP_DEADLINE" -le "$GH_API_DEADLINE" ] ||
  GH_API_BOUND="its ${FETCH_ARTIFACT_SECONDS:-480} s bound (FETCH_ARTIFACT_SECONDS)"
GH_API_SECONDS=$api_secs
GH_API_RATE_WAIT=${FETCH_RATE_WAIT:-15}
bound=$GH_API_BOUND
# works: every work directory, removed on exit whatever the exit (one in
# /dev/shm holds memory until it is).
works=""
trap 'for w in $works; do [ ! -d "$w" ] || { stop "$w"; clean "$w"; }; done' EXIT

# left: the seconds left of the invocation's bound.
left() { gh_api_left; }

# failed <artifact> <why>: notes, in FETCH_ARTIFACT_FAILED, that an
# artifact of this run could not be listed or downloaded (#3364): the
# compat job's setup then refuses its tests and its part is retried on a
# new runner (scripts/compat-refusal.sh download-failed). One short line,
# appended at once, so parallel invocations' lines do not mix.
failed() {
  [ -n "${FETCH_ARTIFACT_FAILED:-}" ] && [ "$from_main" = 0 ] || return 0
  printf '%s\t%s\n' "$1" "$(printf '%s' "$2" | tr '\t\n' '  ')" >>"$FETCH_ARTIFACT_FAILED" || true
}

# call <what> <curl args>...: one bounded API call's output, tried 4 times,
# and up to 10 when it is GitHub's rate limit, each after the wait the
# answer asks for, never past the invocation's bound (gh-api.sh's
# gh_api_curl); on giving up, an ::error naming what it asked for and why.
# Main run 49089741994's gkeupgrade 2/8, computevms 9/12, vpcvms 9/19 and
# 16/19 and run 15/22 failed setup on "HTTP error 403" four times in 12 to
# 15 s, with about 340 parts listing the run's artifacts at once.
call() { gh_api_curl "$@"; }

# get <url>: the API's JSON answer, or a failure (never an empty answer
# taken for an empty list).
get() {
  call "GitHub API ${1#"$api"}" -L -H "Accept: application/vnd.github+json" "$1"
}

# rows: an answer's unexpired artifacts,
# "<id>\t<name>\t<size>\t<digest>\t<job>" (<job> the uploading job's
# backend ID, the results service's alone: empty here).
rows() {
  jq -r '.artifacts[] | select(.expired | not) | [.id, .name, .size_in_bytes, (.digest // ""), ""] | @tsv'
}

# rpc <what> <method> <json>: one bounded call of the results service's
# ArtifactService, with this job's runtime token, tried as call's are.
# The token reaches curl as a header read from a pipe (-H @<(...), printf
# being a builtin), so it is on no command line and in no file or
# environment another process can read.
rpc() {
  gh_api_try "$1" 0 _rpc_curl1 -X POST -H "Content-Type: application/json" --data "$3" \
    "${FETCH_RESULTS_URL%/}/twirp/github.actions.results.api.v1.ArtifactService/$2"
}

# _rpc_curl1 <curl args>...: one try of rpc's call, as gh-api.sh's
# _gh_api_curl1 but with the runtime token for its Authorization.
_rpc_curl1() {
  curl -sS --fail-with-body --connect-timeout 10 --max-time "$_ga_secs" -D "$_ga_hdrs" \
    -H @<(printf 'Authorization: Bearer %s\n' "$results_token") "$@"
}

# results_list [<name>]: the run's artifacts (of that name), as rows gives
# them, from one ListArtifacts call of the results service: no pages, so
# no row can move past one. Its fields are snake_case, as the service's
# clients send them; either spelling of an answer is read. The newest of
# a name (the highest id) first. The last field is "<run>/<job>", the
# backend IDs of what uploaded it: a re-run has a run ID of its own, but
# lists the earlier attempts' artifacts under theirs (#3463).
results_list() {
  local req out
  req=$(jq -cn --arg r "$FETCH_RESULTS_RUN" --arg j "$FETCH_RESULTS_JOB" --arg n "${1:-}" \
    '{workflow_run_backend_id: $r, workflow_job_run_backend_id: $j} + (if $n == "" then {} else {name_filter: $n} end)')
  out=$(rpc "the results service's artifacts of run $GITHUB_RUN_ID${1:+ named $1}" ListArtifacts "$req") || return 1
  jq -r --arg r "$FETCH_RESULTS_RUN" '(.artifacts // [])[]
    | [(.database_id // .databaseId), .name, (.size // 0),
       ((.digest // "") | if type == "object" then (.value // "") else . end),
       ((.workflow_run_backend_id // .workflowRunBackendId // $r) + "/" +
        (.workflow_job_run_backend_id // .workflowJobRunBackendId // ""))] | @tsv' <<<"$out" |
    sort -t$'\t' -k1,1nr
}

# named <name>: the run's artifact of exactly that name, filtered by the
# API, so no paging can skip it.
named() {
  local out
  if [ "$results" = 1 ]; then
    results_list "$1" | awk -F'\t' -v n="$1" '$2 == n' | head -n 1
    return "${PIPESTATUS[0]}"
  fi
  out=$(get "$api/actions/runs/$GITHUB_RUN_ID/artifacts?name=$1&per_page=100") || return 1
  rows <<<"$out" | sort -t$'\t' -k1,1nr | head -n 1
}

# list: every artifact of the run, "<id>\t<name>\t<size>\t<digest>", from
# two passes in a row over the pages that saw the same artifacts. The pages
# are offsets into a list ordered by id, highest first, and a run's other
# jobs add artifacts to it (and overwrite: true deletes them) while a pass
# pages through it: an artifact removed ahead of a page boundary moves the
# first row of the next page onto the page already read, and the pass never
# sees it. That dropped alloydb-images-16, row 103 of the 145, from main's
# run 47571039571, though it had been uploaded 24 minutes before. A pass
# whose pages gave different total_counts, or fewer distinct artifacts than
# that, saw rows move. A pass can also look whole when a row moved: an
# artifact's id does not follow its upload (run 47749768980's
# vm-image-debian-12, uploaded at 04:31:32, has a higher id than an
# artifact uploaded at 04:38:39), so an overwrite: true upload deletes a
# row already read and adds its new copy to a page not yet read, the count
# holds, and the row that moved back over the boundary is missed. That
# dropped vm-image-debian-12, row 429 of 466, from that run's served 9/27.
# So a pass counts only when it is whole and the pass before it saw the same
# artifacts: a row a move hid from one pass is in the other. Otherwise it
# pages through again, and after 8 passes it fails.
list() {
  local pass page out total totals n got all ids prev=""
  # The results service answers with the whole list at once; the newest
  # artifact of each name, as download-artifact takes it.
  if [ "$results" = 1 ]; then
    out=$(results_list) || return 1
    awk -F'\t' '$1 != "" && !seen[$2]++' <<<"$out"
    return 0
  fi
  for pass in 1 2 3 4 5 6 7 8; do
    all="" totals="" page=1
    while :; do
      out=$(get "$api/actions/runs/$GITHUB_RUN_ID/artifacts?per_page=100&page=$page") || return 1
      total=$(jq -e '.total_count' <<<"$out") || { echo "fetch-artifact.sh: page $page of the run's artifacts has no total_count" >&2; return 1; }
      n=$(jq '.artifacts | length' <<<"$out")
      case " $totals " in *" $total "*) ;; *) totals="$totals $total" ;; esac
      all+=$(jq -r '.artifacts[] | [.id, .name, .size_in_bytes, (.digest // ""), .expired] | @tsv' <<<"$out")$'\n'
      [ "$n" -gt 0 ] && [ $((page * 100)) -lt "$total" ] || break
      page=$((page + 1))
    done
    got=$(cut -f1 <<<"$all" | grep -c . || true)
    ids=$(cut -f1 <<<"$all" | grep . | sort -u)
    if [ "$totals" = " $total" ] && [ "$got" -eq "$total" ] && [ "$(grep -c . <<<"$ids")" -eq "$got" ]; then
      if [ "$ids" = "$prev" ]; then
        awk -F'\t' '$5 == "false" { print $1 "\t" $2 "\t" $3 "\t" $4 "\t" }' <<<"$all"
        return 0
      fi
      [ -z "$prev" ] || echo "fetch-artifact.sh: pass $pass saw other artifacts than the pass before it ($got rows); paging again" >&2
      prev=$ids
      continue
    fi
    prev=""
    echo "fetch-artifact.sh: the run's artifacts changed while pass $pass paged through them ($got rows, total_count$totals); paging again" >&2
    sleep "$pass"
  done
  echo "fetch-artifact.sh: the run's artifacts never held still for two whole passes in a row in 8 tries" >&2
  return 1
}

# previous <name>: the newest unexpired artifact of exactly that name from
# an earlier run on main of this repository, "<id>\t<name>\t<size>\t<digest>",
# or nothing. A fork's pull request run can be on a branch named main too:
# its head repository is another.
previous() {
  local out
  out=$(get "$api/actions/artifacts?name=$1&per_page=100") || return 1
  jq -r --arg name "$1" --argjson run "$GITHUB_RUN_ID" '[.artifacts[]
    | select((.expired | not) and .name == $name and .workflow_run.head_branch == "main"
        and .workflow_run.head_repository_id == .workflow_run.repository_id and .workflow_run.id != $run)]
    | sort_by(.created_at) | last // empty
    | [.id, .name, .size_in_bytes, (.digest // ""), ""] | @tsv' <<<"$out"
}

# range <url> <first> <last> <file> <name> [<tries> <tag>]: one chunk, to
# <file>.<tag>.part and then, whole, renamed to <file>, tried again from
# its start until it has every byte, at most <tries> (6) times and never
# past the invocation's bound. A try fails when under 1 KB/s came for
# FETCH_STALL_SECONDS. Its curl's pid is in <file>.<tag>.curl while it
# runs, so fetch can stop it once another copy of the chunk is whole or
# a chunk has failed (the work directory's file "failed").
#
# <tag> is p (the chunk's claim) or h (its re-request), and the calling
# worker's number, so each copy of a chunk has files of its own: main
# run 49468251769 (Landing 230, #2982) had two copies of a chunk share
# <file>.p.part and <file>.p.curl. One renamed
# the .part away under the other ("mv: cannot stat .../c8.p.part"), and
# one removed the .curl that named the other's curl, so fetch could not
# stop a crawling copy once the chunk was whole: the fetch then waited
# out the crawl's FETCH_STALL_SECONDS (60 s) for bytes it already had.
range() {
  local url=$1 first=$2 last=$3 file=$4 name=$5 tries=${6:-6} tag=${7:-p} want=$(($3 - $2 + 1)) i secs rc err part pidf c got
  part=$file.$tag.part
  pidf=$file.$tag.curl
  err=$file.$tag.err
  for ((i = 1; i <= tries; i++)); do
    secs=$(left)
    if [ "$secs" -le 0 ]; then
      echo "fetch-artifact.sh: $name: range $first-$last: no time was left before $bound after $((i - 1)) tries" >&2
      break
    fi
    rc=0
    curl -fsS --connect-timeout 20 --speed-limit 1024 --speed-time "$stall" --max-time "$secs" \
      -r "$first-$last" -o "$part" "$url" 2>"$err" &
    c=$!
    echo "$c" >"$pidf"
    wait "$c" || rc=$?
    rm -f "$pidf"
    # No .part when no byte came (a copy stopped before its first byte):
    # the braces put the shell's own "No such file" for the redirect,
    # which comes before any 2> of wc's, with wc's errors.
    got=$({ wc -c <"$part"; } 2>/dev/null | tr -d ' ') || got=0
    # Whole: this copy's .part is its own, so the rename cannot lose it;
    # over a whole copy another made first, it puts the same bytes.
    if [ "$rc" = 0 ] && [ "${got:-0}" -eq "$want" ] && mv -f "$part" "$file"; then
      rm -f "$err"
      return 0
    fi
    # Another copy of the chunk is whole (a re-request of it): done.
    [ ! -f "$file" ] || { rm -f "$err" "$part"; return 0; }
    # Another chunk failed: the artifact has.
    [ ! -e "${file%/*}/failed" ] || break
    if [ "$rc" = 0 ]; then
      rc="${got:-0} of $want bytes"
    else
      rc=$(gh_api_why "$rc" "$err")
    fi
    echo "fetch-artifact.sh: $name: range $first-$last: try $i of $tries failed: $rc" >&2
    secs=$(left)
    [ "$i" -ge "$tries" ] || [ "$secs" -le $((i * 2)) ] || sleep $((i * 2))
  done
  rm -f "$err" "$part"
  return 1
}

# mb <bytes>: megabytes, to a tenth.
mb() { echo "$(($1 / 1000000)).$(($1 / 100000 % 10))"; }

# held <work>: the bytes the work directory's chunks hold so far (not a
# re-requested chunk's second copy).
held() {
  local f n=0
  for f in "$1"/c[0-9]*; do
    case $f in *.h[0-9]*.part | *.err | *.curl) continue ;; esac
    [ -f "$f" ] || continue
    n=$((n + $({ wc -c <"$f"; } 2>/dev/null || echo 0)))
  done
  echo "$n"
}

# progress <work> <name> <size> <start>: a line every 30 s with the bytes
# the chunks hold so far, until it is killed. Its sleep holds none of the
# script's output open, which would keep a reader waiting after the script
# exits.
progress() {
  while sleep 30 >/dev/null 2>&1; do
    echo "fetch-artifact.sh: $2: $(mb "$(held "$1")") of $(mb "$3") MB after $(( $(date +%s) - $4 )) s" >&2
  done
}

# workroot <bytes>: where an artifact's chunks and zip are put together:
# /dev/shm when it and the memory have room for twice the artifact and
# 1 GiB more, else FETCH_WORK_DIR or RUNNER_TEMP. Main run 49089741994's
# memorystore 13/17 and sqlreplicas 1/21 ran out of setup's 10 minutes on
# the runner's disk, not the network: the chunks, then the zip joined from
# them, then the files unzipped from it wrote each artifact three times
# (5.8 GB for the 1.9 GB instance-images-sqlreplicas), and with the VM
# images and the instance images on top, its last 350 MB came at 1 MB/s,
# and two Cloud SQL image loads of 122 and 239 MB took 150 and 99 s. In
# memory the disk sees the unzipped files alone.
workroot() {
  local need=$((2 * $1 + (1 << 30))) shm mem
  if [ -z "${FETCH_WORK_DIR:-}" ] && [ -d /dev/shm ] && [ -w /dev/shm ] && [ -r /proc/meminfo ]; then
    shm=$(df -Pk /dev/shm 2>/dev/null | awk 'NR == 2 { print $4 * 1024 }')
    mem=$(awk '/^MemAvailable:/ { print $2 * 1024 }' /proc/meminfo)
    if [ "${shm:-0}" -ge "$need" ] && [ "${mem:-0}" -ge "$need" ]; then
      echo /dev/shm
      return
    fi
  fi
  echo "${FETCH_WORK_DIR:-${RUNNER_TEMP:-/tmp}}"
}

# clean <work>: the work directory's files, then the directory.
clean() {
  rm -f -- "$1"/c* "$1"/k* "$1/a.zip" "$1/failed"
  rmdir -- "$1" 2>/dev/null || true
}

# stop <work>: every curl a chunk's try still runs, then its workers.
stop() {
  local f p
  for f in "$1"/*.curl; do
    [ -f "$f" ] || continue
    p=$(cat "$f" 2>/dev/null) || continue
    [ -z "$p" ] || kill "$p" 2>/dev/null || true
  done
}

# claim <file>: creates <file>, holding the time it was claimed, only if
# no other worker has: the shell's noclobber opens it with O_EXCL, so of
# two workers at once exactly one succeeds. Not mkdir, which was the claim
# before: Ubuntu 26.04's mkdir, uutils coreutils 0.10.0, exits 0 for both
# of two concurrent mkdirs of one directory (16 of 1000 four-way races in
# its container; GNU mkdir 0 of 1000), so two workers took one chunk. Main
# run 50217954600 (PR #3152, repo-4, #3154): worker 0's claim of chunk 4
# got the test's crawl while a second claim fetched it at once, so the
# crawl was stopped as done and never reported or requested again;
# Landing 230's run (#2982) had chunks 4 and 8 taken twice the same way.
claim() { (set -C && date +%s >"$1") 2>/dev/null; }

# worker <work> <url> <size> <chunk> <n> <name> <number>: takes the next
# chunk no other worker has taken (claim) until none is left, then
# re-requests the chunk that has been on its way longest, when its newest
# copy has been on its way over FETCH_HEDGE_SECONDS (20): one copy of each
# chunk is enough, so a chunk whose connection crawls ends with the faster
# copy (main run 49089741994's instance-images-memorystore had 1482 of its
# 1836 MB at 96 s, and the last 350 MB took 327 s more). A re-request is
# one try on a new connection, and its failure fails nothing while the
# other copies go on. A chunk is requested again each FETCH_HEDGE_SECONDS
# until it is whole, up to FETCH_HEDGES (5) times (kh<chunk>.<n>, each
# holding the time it was claimed): one re-request was all there was
# before, and main run 51009628246's run 4/31 (#3364) had both copies of
# compat-tools-image's first range crawl at 250 KB/s, over the 1 KB/s a
# stall is, until setup's deadline, 416 of its 450 MB there in 31 s.
worker() {
  local work=$1 url=$2 size=$3 chunk=$4 n=$5 name=$6 me=$7 i k first last f t now pick pickk age best due newest copies
  for ((i = 0; i < n; i++)); do
    [ ! -e "$work/failed" ] || return 1
    claim "$work/k$i" || continue
    first=$((i * chunk))
    last=$((first + chunk - 1))
    [ "$last" -lt "$size" ] || last=$((size - 1))
    range "$url" "$first" "$last" "$work/c$i" "$name" 6 "p$me" || { : >"$work/failed"; return 1; }
  done
  while [ ! -e "$work/failed" ]; do
    now=$(date +%s) pick="" pickk="" best=-1 due=0
    for ((i = 0; i < n; i++)); do
      f=$work/c$i
      [ ! -f "$f" ] || continue
      # On its way: the worker that claimed it may not have stamped its
      # start yet (between the claim's open and its date), and it is due,
      # or this worker would return and never request it again.
      due=1
      t=""
      [ ! -f "$work/k$i" ] || read -r t <"$work/k$i" || true
      case $t in '' | *[!0-9]*) continue ;; esac
      # Its newest copy's start: a re-request claimed but not yet stamped
      # is new.
      newest=$t copies=0
      for ((k = 1; k <= hedges; k++)); do
        [ -f "$work/kh$i.$k" ] || break
        copies=$k
        f=""
        read -r f <"$work/kh$i.$k" || true
        case $f in '' | *[!0-9]*) newest=$now ;; *) [ "$f" -le "$newest" ] || newest=$f ;; esac
      done
      [ "$copies" -lt "$hedges" ] || continue
      age=$((now - t))
      if [ $((now - newest)) -ge "$hedge" ] && [ "$age" -gt "$best" ]; then pick=$i pickk=$((copies + 1)) best=$age; fi
    done
    # Nothing on its way: done. Every chunk on its way already has all its
    # re-requests: the copies running end it.
    [ "$due" = 1 ] || return 0
    if [ -n "$pick" ] && claim "$work/kh$pick.$pickk"; then
      first=$((pick * chunk))
      last=$((first + chunk - 1))
      [ "$last" -lt "$size" ] || last=$((size - 1))
      echo "fetch-artifact.sh: $name: range $first-$last: on its way for $best s; requesting it again ($pickk of $hedges)" >&2
      range "$url" "$first" "$last" "$work/c$pick" "$name" 1 "h$me" || true
      continue
    fi
    sleep 1
  done
  return 1
}

# fetch <id> <name> <size> <digest> [<job>]
fetch() {
  local id=$1 name=$2 size=$3 digest=$4 job=${5:-} start url work chunk n w pids=() p ok=1 got ticker i root req
  start=$(date +%s)
  if [ "$results" = 1 ]; then
    # The results service gives the blob's short-lived signed URL, asked
    # for by the uploading run (attempt) and job and the name, as
    # download-artifact asks for it: asked for by this attempt's own run
    # ID, an earlier attempt's artifact is a 404, and no re-run of failed
    # jobs could download anything (main run 52070500758, #3463).
    local run=${job%%/*}
    job=${job#*/}
    [ -n "$job" ] || { echo "::error title=fetch-artifact.sh::$name: the results service named no job that uploaded it" >&2; return 1; }
    req=$(jq -cn --arg r "$run" --arg j "$job" --arg n "$name" '{workflow_run_backend_id: $r, workflow_job_run_backend_id: $j, name: $n}')
    url=$(rpc "the download URL of $name" GetSignedArtifactURL "$req" | jq -r '.signed_url // .signedUrl // empty') || { failed "$name" "its download URL could not be had"; return 1; }
  else
    # The API answers with a redirect to the blob's short-lived signed URL.
    url=$(call "the download URL of $name" -o /dev/null -w '%{redirect_url}' "$api/actions/artifacts/$id/zip") || { failed "$name" "its download URL could not be had"; return 1; }
  fi
  [ -n "$url" ] || { echo "::error title=fetch-artifact.sh::$name: the GitHub API gave no download URL" >&2; return 1; }
  root=$(workroot "$size")
  work=$(mktemp -d "$root/fetch-artifact.XXXXXX") || return 1
  works="$works $work"
  # Chunks of FETCH_CHUNK_MB (32) MB, FETCH_STREAMS of them at once, each
  # stream taking the next when it is done: a slow connection holds back
  # one chunk, not a sixteenth of the artifact.
  chunk=$(( ${FETCH_CHUNK_MB:-32} << 20 ))
  [ "$chunk" -gt 0 ] || chunk=$((32 << 20))
  n=$(( (size + chunk - 1) / chunk ))
  [ "$n" -ge 1 ] || n=1
  w=$streams
  [ "$w" -le "$n" ] || w=$n
  for ((i = 0; i < w; i++)); do
    worker "$work" "$url" "$size" "$chunk" "$n" "$name" "$i" &
    pids+=($!)
  done
  progress "$work" "$name" "$size" "$start" &
  ticker=$!
  # Every chunk whole, or one failed: then no try still running is needed.
  while :; do
    got=0
    for ((i = 0; i < n; i++)); do [ ! -f "$work/c$i" ] || got=$((got + 1)); done
    [ "$got" -lt "$n" ] && [ ! -e "$work/failed" ] || break
    p=0
    for i in "${pids[@]}"; do ! kill -0 "$i" 2>/dev/null || p=1; done
    [ "$p" = 1 ] || break
    sleep 1
  done
  stop "$work"
  for p in "${pids[@]}"; do wait "$p" 2>/dev/null || true; done
  stop "$work"
  kill "$ticker" 2>/dev/null || true
  wait "$ticker" 2>/dev/null || true
  for ((i = 0; i < n; i++)); do [ -f "$work/c$i" ] || ok=0; done
  if [ "$ok" != 1 ]; then
    echo "::error title=fetch-artifact.sh::$name ($(mb "$size") MB): $(mb "$(held "$work")") MB came, and a range of it failed (under 1 KB/s for $stall s, an error, or $bound; the lines above say which) after $(( $(date +%s) - start )) s" >&2
    failed "$name" "$(mb "$(held "$work")") of $(mb "$size") MB came in $(( $(date +%s) - start )) s, and a range failed"
    clean "$work"
    [ -z "${FETCH_ARTIFACT_LOG:-}" ] || printf '%s\t%s\n' "$name" "$(( $(date +%s) - start ))" >>"$FETCH_ARTIFACT_LOG"
    return 1
  fi
  rm -f -- "$work"/c*.part "$work"/c*.err "$work"/c*.curl
  # The chunks, in order, into the zip, each deleted as it is copied.
  for ((i = 0; i < n; i++)); do
    p=$work/c$i
    cat "$p" >>"$work/a.zip" || { echo "fetch-artifact.sh: $name: could not join its ranges" >&2; clean "$work"; return 1; }
    rm -- "$p"
  done
  if [ -n "$digest" ]; then
    digest=sha256:${digest#sha256:}
    got=sha256:$(sha256sum "$work/a.zip" | cut -d' ' -f1)
    [ "$got" = "$digest" ] || { echo "fetch-artifact.sh: $name: digest $got, the API's $digest" >&2; failed "$name" "its digest did not match"; clean "$work"; return 1; }
  fi
  mkdir -p "$dest" || { clean "$work"; return 1; }
  unzip -q -o "$work/a.zip" -d "$dest" || { echo "fetch-artifact.sh: $name: unzip failed" >&2; clean "$work"; return 1; }
  clean "$work"
  local secs=$(( $(date +%s) - start ))
  [ "$secs" -gt 0 ] || secs=1
  echo "fetch-artifact.sh: $name: $((size / 1000000)) MB in $secs s ($((size / 1000000 / secs)) MB/s, $n chunks, $w streams$([ "$root" != /dev/shm ] || echo ", in memory"))"
  [ -z "${FETCH_ARTIFACT_LOG:-}" ] || printf '%s\t%s\n' "$name" "$secs" >>"$FETCH_ARTIFACT_LOG"
}

if [ "$from_main" = 1 ]; then
  for want in "$@"; do
    case $want in *[!A-Za-z0-9._-]*) echo "fetch-artifact.sh: --from-main takes plain names, not $want" >&2; exit 2 ;; esac
    found=$(previous "$want") || exit 1
    if [ "$lookup" = 1 ]; then
      if [ -n "$found" ]; then echo found=true; else echo found=false; fi
      exit 0
    fi
    [ -n "$found" ] || { echo "fetch-artifact.sh: no earlier run on main kept an artifact $want" >&2; exit 3; }
    IFS=$'\t' read -r id name size digest job <<<"$found"
    fetch "$id" "$name" "$size" "$digest" "$job" </dev/null
  done
  exit 0
fi

# The whole list only for a glob; a plain name asks the API for just that
# artifact. Every match is fetched or the script fails: a glob that matched
# five artifacts and extracted four is a failure, not a success.
all=""
for want in "$@"; do
  case $want in *[*?]*)
    all=$(list) || { failed "$want" "the run's artifacts could not be listed"; exit 1; }
    break
    ;;
  esac
done
for want in "$@"; do
  case $want in
  *[*?]*)
    matches=""
    while IFS=$'\t' read -r id name size digest job; do
      # shellcheck disable=SC2053 # want is a glob on purpose
      if [ -n "$id" ] && [[ $name == $want ]]; then
        matches+="$id"$'\t'"$name"$'\t'"$size"$'\t'"$digest"$'\t'"$job"$'\n'
      fi
    done <<<"$all"
    ;;
  *)
    matches=$(named "$want") || { failed "$want" "the run's artifacts could not be listed"; exit 1; }
    ;;
  esac
  wanted=$(grep -c . <<<"$matches" || true)
  if [ "$wanted" -eq 0 ]; then
    echo "fetch-artifact.sh: run $GITHUB_RUN_ID has no artifact $want" >&2
    exit 1
  fi
  fetched=0
  while IFS=$'\t' read -r id name size digest job; do
    [ -n "$id" ] || continue
    # Its stdin is not the list: nothing it runs may read the rows away.
    fetch "$id" "$name" "$size" "$digest" "$job" </dev/null || exit 1
    fetched=$((fetched + 1))
  done <<<"$matches"
  if [ "$fetched" -ne "$wanted" ]; then
    echo "fetch-artifact.sh: $want matched $wanted artifacts and $fetched were fetched" >&2
    exit 1
  fi
  case $want in *[*?]*) echo "fetch-artifact.sh: $want: all $fetched matches: $(cut -f2 <<<"$matches" | grep . | sort | tr '\n' ' ')" ;; esac
done
