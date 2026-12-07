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

# get <url>: the API's JSON answer, or a failure (never an empty answer
# taken for an empty list).
get() {
  curl -fsSL --retry 5 --retry-all-errors -H "Authorization: Bearer $GH_TOKEN" \
    -H "Accept: application/vnd.github+json" "$1"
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

# range <url> <first> <last> <file>: one range, to its own file, tried
# again from its start until it has every byte.
range() {
  local url=$1 first=$2 last=$3 file=$4 want=$(($3 - $2 + 1)) i
  for i in 1 2 3 4 5 6; do
    if curl -fsS --connect-timeout 20 --speed-limit 1024 --speed-time 60 -r "$first-$last" -o "$file" "$url" &&
      [ "$(wc -c <"$file" | tr -d ' ')" -eq "$want" ]; then
      return 0
    fi
    echo "fetch-artifact.sh: range $first-$last: try $i of 6 failed" >&2
    sleep $((i * 2))
  done
  return 1
}

# clean <work>: the work directory's files, then the directory.
clean() {
  rm -f -- "$1"/0* "$1/a.zip"
  rmdir -- "$1"
}

# fetch <id> <name> <size> <digest>
fetch() {
  local id=$1 name=$2 size=$3 digest=$4 start url work part n first last pids=() p ok=1 got
  start=$(date +%s)
  # The API answers with a redirect to the blob's short-lived signed URL.
  url=$(curl -fsS --retry 5 --retry-all-errors -o /dev/null -w '%{redirect_url}' \
    -H "Authorization: Bearer $GH_TOKEN" "$api/actions/artifacts/$id/zip")
  [ -n "$url" ] || { echo "fetch-artifact.sh: no download URL for $name" >&2; return 1; }
  work=$(mktemp -d "${RUNNER_TEMP:-/tmp}/fetch-artifact.XXXXXX") || return 1
  part=$(( (size + streams - 1) / streams ))
  [ "$part" -ge $((8 << 20)) ] || part=$((8 << 20))
  n=0
  for ((first = 0; first < size; first += part)); do
    last=$((first + part - 1))
    [ "$last" -lt "$size" ] || last=$((size - 1))
    range "$url" "$first" "$last" "$work/$(printf %05d "$n")" &
    pids+=($!)
    n=$((n + 1))
  done
  for p in "${pids[@]}"; do wait "$p" || ok=0; done
  [ "$ok" = 1 ] || { echo "fetch-artifact.sh: $name: a range failed six times" >&2; clean "$work"; return 1; }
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
