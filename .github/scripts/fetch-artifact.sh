#!/usr/bin/env bash
# fetch-artifact.sh: downloads artifacts of this workflow run into a
# directory, as actions/download-artifact does, but each artifact's blob in
# parallel ranges (docs/ci.md, "Artifacts in parallel ranges").
#
#   fetch-artifact.sh <dir> <name or glob>...
#
# A name with a * or ? is a glob over the run's artifacts (vm-image-*), each
# match extracted into <dir> (download-artifact's merge-multiple); a plain
# name must exist. Each artifact's zip is checked against the digest the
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

[ $# -ge 2 ] || { echo "usage: fetch-artifact.sh <dir> <name or glob>..." >&2; exit 2; }
dest=$1
shift
: "${GH_TOKEN:?fetch-artifact.sh needs GH_TOKEN}" "${GITHUB_REPOSITORY:?}" "${GITHUB_RUN_ID:?}"
streams=${FETCH_STREAMS:-16}
api=${GITHUB_API_URL:-https://api.github.com}/repos/$GITHUB_REPOSITORY

# list: every artifact of the run, "<id>\t<name>\t<size>\t<digest>".
list() {
  local page=1 out
  while :; do
    out=$(curl -fsSL --retry 5 --retry-all-errors -H "Authorization: Bearer $GH_TOKEN" \
      -H "Accept: application/vnd.github+json" "$api/actions/runs/$GITHUB_RUN_ID/artifacts?per_page=100&page=$page")
    jq -r '.artifacts[] | select(.expired | not) | [.id, .name, .size_in_bytes, (.digest // "")] | @tsv' <<<"$out"
    [ "$(jq '.artifacts | length' <<<"$out")" -eq 100 ] || break
    page=$((page + 1))
  done
}

# range <url> <first> <last> <file>: one range, to its own file, tried
# again from its start until it has every byte.
range() {
  local url=$1 first=$2 last=$3 file=$4 want=$(($3 - $2 + 1)) i
  for i in 1 2 3 4 5 6; do
    if curl -fsS --connect-timeout 20 --speed-limit 1024 --speed-time 60 -r "$first-$last" -o "$file" "$url" &&
      [ "$(stat -c %s "$file")" -eq "$want" ]; then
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
  work=$(mktemp -d "${RUNNER_TEMP:-/tmp}/fetch-artifact.XXXXXX")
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
  for p in "$work"/0*; do cat "$p" >>"$work/a.zip"; rm -- "$p"; done
  if [ -n "$digest" ]; then
    got=sha256:$(sha256sum "$work/a.zip" | cut -d' ' -f1)
    [ "$got" = "$digest" ] || { echo "fetch-artifact.sh: $name: digest $got, the API's $digest" >&2; clean "$work"; return 1; }
  fi
  mkdir -p "$dest"
  unzip -q -o "$work/a.zip" -d "$dest"
  clean "$work"
  local secs=$(( $(date +%s) - start ))
  [ "$secs" -gt 0 ] || secs=1
  echo "fetch-artifact.sh: $name: $((size / 1000000)) MB in $secs s ($((size / 1000000 / secs)) MB/s, $n ranges)"
  [ -z "${FETCH_ARTIFACT_LOG:-}" ] || printf '%s\t%s\n' "$name" "$secs" >>"$FETCH_ARTIFACT_LOG"
}

all=$(list)
for want in "$@"; do
  matched=0
  while IFS=$'\t' read -r id name size digest; do
    [ -n "$id" ] || continue
    # shellcheck disable=SC2053 # want is a glob on purpose
    if [[ $name == $want ]]; then
      matched=1
      fetch "$id" "$name" "$size" "$digest"
    fi
  done <<<"$all"
  if [ "$matched" = 0 ]; then
    echo "fetch-artifact.sh: run $GITHUB_RUN_ID has no artifact $want" >&2
    exit 1
  fi
done
