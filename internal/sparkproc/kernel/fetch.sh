#!/bin/bash
# fetch.sh LOCK DIR: every jar of LOCK (lines "SHA256 URL"), into DIR as
# NNN-NAME in the lock's order, each checked against its SHA-256
# (internal/sparkproc, #2162). The Spark 4.2 image has wget but no curl.
#
# A download that fails or brings other bytes than the pin's is fetched
# again, FETCH_TRIES times in all (5) with a growing wait (FETCH_WAIT, 5 s,
# times the try): main run 47680580110's Maven Central answered a build's
# every jar with the same wrong body for a while, and curl's own --retry
# takes a 200 for success. A jar still wrong fails the image build,
# naming the jar, its URL, the last HTTP status, and the digest got
# against the pinned one.
set -euo pipefail
lock=$1 dir=$2 n=0
tries=${FETCH_TRIES:-5} wait=${FETCH_WAIT:-5}
mkdir -p "$dir"

# get URL FILE: the body into FILE; prints the last HTTP status ("" when
# no response came).
get() {
  if command -v curl >/dev/null; then
    curl -sSL --retry 3 -o "$2" -w '%{http_code}' "$1" || true
  else
    { wget --server-response --tries=3 -O "$2" "$1" 2>&1 || true; } |
      awk '$1 ~ /^HTTP\// { s = $2 } END { print s }'
  fi
}

while read -r sum url; do
  case "$sum" in ''|'#'*) continue ;; esac
  n=$((n + 1))
  name=${url##*/}
  f="$dir/$(printf '%03d' "$n")-$name"
  try=1
  while :; do
    status=$(get "$url" "$f")
    got=$( (sha256sum "$f" 2>/dev/null || true) | cut -d' ' -f1)
    [ "$got" = "$sum" ] && break
    if [ "$try" -ge "$tries" ]; then
      rm -f "$f"
      echo "fetch.sh: $name from $url: HTTP ${status:-none (no response)}; got sha256 ${got:-none}, want sha256 $sum; after $try tries" >&2
      exit 1
    fi
    echo "fetch.sh: $name from $url: HTTP ${status:-none}, sha256 ${got:-none}, not the pinned $sum; trying again in $((wait * try)) s" >&2
    sleep $((wait * try))
    try=$((try + 1))
  done
done < "$lock"
