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
# Needs GH_TOKEN (actions: read), GITHUB_REPOSITORY and GITHUB_RUN_ID, and
# curl, jq, unzip and sha256sum. FETCH_STREAMS (16) is the ranges an
# artifact is fetched in at once. With FETCH_ARTIFACT_LOG, a line
# "<artifact>\t<seconds>" is appended there for each artifact, which the
# compat job's setup check names when setup ran long.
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
: "${GH_TOKEN:?fetch-artifact.sh needs GH_TOKEN}" "${GITHUB_REPOSITORY:?}" "${GITHUB_RUN_ID:?}"
streams=${FETCH_STREAMS:-16}
api=${GITHUB_API_URL:-https://api.github.com}/repos/$GITHUB_REPOSITORY
api_secs=${FETCH_API_SECONDS:-30}
stall=${FETCH_STALL_SECONDS:-60}
began=$(date +%s)
deadline=$((began + ${FETCH_ARTIFACT_SECONDS:-480}))
bound="its ${FETCH_ARTIFACT_SECONDS:-480} s bound (FETCH_ARTIFACT_SECONDS)"
if [ -n "${SETUP_DEADLINE:-}" ] && [ "$SETUP_DEADLINE" -lt "$deadline" ]; then
  deadline=$SETUP_DEADLINE
  bound="setup's deadline (SETUP_DEADLINE, $((deadline - began)) s after it started)"
fi
errs=$(mktemp "${RUNNER_TEMP:-/tmp}/fetch-artifact-err.XXXXXX")
trap 'rm -f "$errs"' EXIT

# left: the seconds left of the invocation's bound.
left() { echo $((deadline - $(date +%s))); }

# why <curl status> [<stderr file>]: what a curl's exit status means, and
# its last message.
why() {
  local w
  case $1 in
  28) w="timed out" ;;
  6) w="could not resolve the host" ;;
  7) w="could not connect" ;;
  22) w="HTTP error" ;;
  *) w="curl exit status $1" ;;
  esac
  echo "$w$(grep . "${2:-$errs}" 2>/dev/null | tail -n 1 | sed 's/^/ (/; s/$/)/')"
}

# call <what> <curl args>...: one bounded API call's output, tried 4 times;
# on giving up, an ::error naming what it asked for and why.
call() {
  local what=$1 try out rc=0 secs w=""
  shift
  for try in 1 2 3 4; do
    secs=$(left)
    [ "$secs" -le "$api_secs" ] || secs=$api_secs
    if [ "$secs" -le 0 ]; then
      w="${w:+$w, then }no time was left before $bound"
      break
    fi
    if out=$(curl -fsS --connect-timeout 10 --max-time "$secs" -H "Authorization: Bearer $GH_TOKEN" "$@" 2>"$errs"); then
      printf '%s\n' "$out"
      return 0
    else
      rc=$?
    fi
    w=$(why "$rc")
    echo "fetch-artifact.sh: $what: try $try of 4 failed: $w" >&2
    [ "$try" = 4 ] || sleep $((try * 2))
  done
  echo "::error title=fetch-artifact.sh::$what: the GitHub API call failed: $w; gave up after $try tries in $(( $(date +%s) - began )) s" >&2
  return 1
}

# get <url>: the API's JSON answer, or a failure (never an empty answer
# taken for an empty list).
get() {
  call "GitHub API ${1#"$api"}" -L -H "Accept: application/vnd.github+json" "$1"
}

# rows: an answer's unexpired artifacts, "<id>\t<name>\t<size>\t<digest>".
rows() {
  jq -r '.artifacts[] | select(.expired | not) | [.id, .name, .size_in_bytes, (.digest // "")] | @tsv'
}

# named <name>: the run's artifact of exactly that name, filtered by the
# API, so no paging can skip it.
named() {
  local out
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
        awk -F'\t' '$5 == "false" { print $1 "\t" $2 "\t" $3 "\t" $4 }' <<<"$all"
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
    | [.id, .name, .size_in_bytes, (.digest // "")] | @tsv' <<<"$out"
}

# range <url> <first> <last> <file> <name>: one range, to its own file,
# tried again from its start until it has every byte, at most 6 times and
# never past the invocation's bound. A try fails when under 1 KB/s came for
# FETCH_STALL_SECONDS.
range() {
  local url=$1 first=$2 last=$3 file=$4 name=$5 want=$(($3 - $2 + 1)) i secs rc err
  err=$file.err
  for i in 1 2 3 4 5 6; do
    secs=$(left)
    if [ "$secs" -le 0 ]; then
      echo "fetch-artifact.sh: $name: range $first-$last: no time was left before $bound after $((i - 1)) tries" >&2
      break
    fi
    rc=0
    curl -fsS --connect-timeout 20 --speed-limit 1024 --speed-time "$stall" --max-time "$secs" \
      -r "$first-$last" -o "$file" "$url" 2>"$err" || rc=$?
    if [ "$rc" = 0 ] && [ "$(wc -c <"$file" | tr -d ' ')" -eq "$want" ]; then
      rm -f "$err"
      return 0
    fi
    if [ "$rc" = 0 ]; then
      rc="$(wc -c <"$file" | tr -d ' ') of $want bytes"
    else
      rc=$(why "$rc" "$err")
    fi
    echo "fetch-artifact.sh: $name: range $first-$last: try $i of 6 failed: $rc" >&2
    secs=$(left)
    [ "$secs" -le $((i * 2)) ] || sleep $((i * 2))
  done
  rm -f "$err"
  return 1
}

# mb <bytes>: megabytes, to a tenth.
mb() { echo "$(($1 / 1000000)).$(($1 / 100000 % 10))"; }

# held <work>: the bytes the work directory's ranges hold so far.
held() {
  local f n=0
  for f in "$1"/[0-9][0-9][0-9][0-9][0-9]; do
    [ -f "$f" ] && n=$((n + $(wc -c <"$f")))
  done
  echo "$n"
}

# progress <work> <name> <size> <start>: a line every 30 s with the bytes
# the ranges hold so far, until it is killed. Its sleep holds none of the
# script's output open, which would keep a reader waiting after the script
# exits.
progress() {
  while sleep 30 >/dev/null 2>&1; do
    echo "fetch-artifact.sh: $2: $(mb "$(held "$1")") of $(mb "$3") MB after $(( $(date +%s) - $4 )) s" >&2
  done
}

# clean <work>: the work directory's files, then the directory.
clean() {
  rm -f -- "$1"/0* "$1/a.zip"
  rmdir -- "$1"
}

# fetch <id> <name> <size> <digest>
fetch() {
  local id=$1 name=$2 size=$3 digest=$4 start url work part n first last pids=() p ok=1 got ticker
  start=$(date +%s)
  # The API answers with a redirect to the blob's short-lived signed URL.
  url=$(call "the download URL of $name" -o /dev/null -w '%{redirect_url}' "$api/actions/artifacts/$id/zip") || return 1
  [ -n "$url" ] || { echo "::error title=fetch-artifact.sh::$name: the GitHub API gave no download URL" >&2; return 1; }
  work=$(mktemp -d "${RUNNER_TEMP:-/tmp}/fetch-artifact.XXXXXX") || return 1
  part=$(( (size + streams - 1) / streams ))
  [ "$part" -ge $((8 << 20)) ] || part=$((8 << 20))
  n=0
  for ((first = 0; first < size; first += part)); do
    last=$((first + part - 1))
    [ "$last" -lt "$size" ] || last=$((size - 1))
    range "$url" "$first" "$last" "$work/$(printf %05d "$n")" "$name" &
    pids+=($!)
    n=$((n + 1))
  done
  progress "$work" "$name" "$size" "$start" &
  ticker=$!
  for p in "${pids[@]}"; do wait "$p" || ok=0; done
  kill "$ticker" 2>/dev/null || true
  wait "$ticker" 2>/dev/null || true
  if [ "$ok" != 1 ]; then
    echo "::error title=fetch-artifact.sh::$name ($(mb "$size") MB): $(mb "$(held "$work")") MB came, and a range of it failed (under 1 KB/s for $stall s, an error, or $bound; the lines above say which) after $(( $(date +%s) - start )) s" >&2
    clean "$work"
    [ -z "${FETCH_ARTIFACT_LOG:-}" ] || printf '%s\t%s\n' "$name" "$(( $(date +%s) - start ))" >>"$FETCH_ARTIFACT_LOG"
    return 1
  fi
  # The parts, in order, into the zip, each deleted as it is copied.
  for p in "$work"/0*; do
    cat "$p" >>"$work/a.zip" || { echo "fetch-artifact.sh: $name: could not join its ranges" >&2; clean "$work"; return 1; }
    rm -- "$p"
  done
  if [ -n "$digest" ]; then
    got=sha256:$(sha256sum "$work/a.zip" | cut -d' ' -f1)
    [ "$got" = "$digest" ] || { echo "fetch-artifact.sh: $name: digest $got, the API's $digest" >&2; clean "$work"; return 1; }
  fi
  mkdir -p "$dest" || { clean "$work"; return 1; }
  unzip -q -o "$work/a.zip" -d "$dest" || { echo "fetch-artifact.sh: $name: unzip failed" >&2; clean "$work"; return 1; }
  clean "$work"
  local secs=$(( $(date +%s) - start ))
  [ "$secs" -gt 0 ] || secs=1
  echo "fetch-artifact.sh: $name: $((size / 1000000)) MB in $secs s ($((size / 1000000 / secs)) MB/s, $n ranges)"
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
    IFS=$'\t' read -r id name size digest <<<"$found"
    fetch "$id" "$name" "$size" "$digest" </dev/null
  done
  exit 0
fi

# The whole list only for a glob; a plain name asks the API for just that
# artifact. Every match is fetched or the script fails: a glob that matched
# five artifacts and extracted four is a failure, not a success.
all=""
for want in "$@"; do
  case $want in *[*?]*)
    all=$(list) || exit 1
    break
    ;;
  esac
done
for want in "$@"; do
  case $want in
  *[*?]*)
    matches=""
    while IFS=$'\t' read -r id name size digest; do
      # shellcheck disable=SC2053 # want is a glob on purpose
      if [ -n "$id" ] && [[ $name == $want ]]; then
        matches+="$id"$'\t'"$name"$'\t'"$size"$'\t'"$digest"$'\n'
      fi
    done <<<"$all"
    ;;
  *)
    matches=$(named "$want") || exit 1
    ;;
  esac
  wanted=$(grep -c . <<<"$matches" || true)
  if [ "$wanted" -eq 0 ]; then
    echo "fetch-artifact.sh: run $GITHUB_RUN_ID has no artifact $want" >&2
    exit 1
  fi
  fetched=0
  while IFS=$'\t' read -r id name size digest; do
    [ -n "$id" ] || continue
    # Its stdin is not the list: nothing it runs may read the rows away.
    fetch "$id" "$name" "$size" "$digest" </dev/null || exit 1
    fetched=$((fetched + 1))
  done <<<"$matches"
  if [ "$fetched" -ne "$wanted" ]; then
    echo "fetch-artifact.sh: $want matched $wanted artifacts and $fetched were fetched" >&2
    exit 1
  fi
  case $want in *[*?]*) echo "fetch-artifact.sh: $want: all $fetched matches: $(cut -f2 <<<"$matches" | grep . | sort | tr '\n' ' ')" ;; esac
done
