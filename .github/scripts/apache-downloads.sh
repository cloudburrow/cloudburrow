#!/usr/bin/env bash
# apache-downloads.sh: the Apache releases compat tests download themselves
# (#2922), fetched once a pin and kept across CI runs as an artifact
# (.github/actions/apache-downloads), then handed to the tests in
# APACHE_DOWNLOADS (test/compat's apacheDownload), so no test binary asks
# Apache's servers for them. The nightly's
# TestDataflowProvidedBigtableChangeStreamsToHBase downloaded HBase's binary
# release (386 MB) from archive.apache.org in the test binary every night,
# where gocage refuses it (nightly run 49085529600, dataflow 9/50: "download
# HBase: Get ...: EOF").
#
#   <dir>/<file>   each pinned release, by its file name, checked against
#                  the SHA-512 Apache publishes beside it
#
# Each file comes from Apache's CDN (dlcdn.apache.org), or its archive
# (archive.apache.org/dist, which keeps every release, and throttles) when
# the CDN does not serve it (it keeps only current releases), tried until
# FETCH_BUDGET (default 600 s) runs out: a 429 or 503's Retry-After is
# waited out, other failures back off 2, 4, 8 ... 60 s, a request gets 20 s
# to connect and what is left of the budget in all, and a body stalled 30 s
# is cut. A file already in <dir> with its checksum is kept and not fetched
# again.
#
#   apache-downloads.sh fetch <dir>   fetch every pinned file into <dir>;
#                                     exit 0 when all are there, 1 when some
#                                     are not (the tests fetch those
#                                     themselves)
#   apache-downloads.sh pins          "<path> <sha512>" a line: each pinned
#                                     file's path under Apache's dist trees,
#                                     for test/repo and the artifact's name
#   apache-downloads.sh urls <path>   the URLs <path> is fetched from, in
#                                     order
set -euo pipefail

# The pins: each file's path under https://dlcdn.apache.org/ and
# https://archive.apache.org/dist/, and its SHA-512. test/compat's
# apachePins holds the same (TestNoJobFetchesFromApacheBeyondItsCache).
pins=(
  "hbase/2.6.7/hbase-2.6.7-hadoop3-bin.tar.gz 2e0835a3ed8e5a9114f5d878deafb2f7a6b1c8386ba422d1a307fcc5551d452dc7da468729a43acf75dcfe0b20424cb48f72ed424dfd15f81b1b3624454ed82d"
)
mirrors=(https://dlcdn.apache.org https://archive.apache.org/dist)

urls() {
  local m
  for m in "${mirrors[@]}"; do echo "$m/$1"; done
}

# get <sha512> <file> <url>...: <file> with that SHA-512, from the first
# URL that gives it, retried until DEADLINE (seconds since the epoch).
get() {
  local sum=$1 file=$2 url hdr code ra wait left try=0
  shift 2
  if [ -f "$file" ] && echo "$sum  $file" | sha512sum -c - >/dev/null 2>&1; then
    echo "== ${file##*/}: kept"
    return 0
  fi
  hdr=$(mktemp)
  while :; do
    ra=""
    for url in "$@"; do
      left=$((DEADLINE - $(date +%s)))
      [ "$left" -gt 20 ] || left=20
      code=$(curl -sSL --connect-timeout 20 --max-time "$left" --speed-limit 1024 --speed-time 30 \
        -D "$hdr" -o "$file.part" -w '%{http_code}' "$url" 2>/dev/null) || true
      if [ "$code" = 200 ] && echo "$sum  $file.part" | sha512sum -c - >/dev/null 2>&1; then
        mv -f "$file.part" "$file"
        rm -f "$hdr"
        echo "== ${file##*/}: from $url"
        return 0
      fi
      if [ "$code" = 200 ]; then
        echo "apache-downloads.sh: ${file##*/} from $url: not the pinned SHA-512 $sum (or cut short)" >&2
      else
        echo "apache-downloads.sh: ${file##*/} from $url: HTTP ${code:-000}" >&2
      fi
      rm -f "$file.part"
      # The last Retry-After of the response (-L can follow redirects):
      # delay-seconds, or an HTTP date.
      case $code in
        429 | 503)
          ra=$(tr -d '\r' <"$hdr" | awk -F': *' 'tolower($1) == "retry-after" { v = $2 } END { print v }')
          if [ -n "$ra" ] && ! [[ $ra =~ ^[0-9]+$ ]]; then
            ra=$(($(date -d "$ra" +%s 2>/dev/null || date +%s) - $(date +%s)))
            [ "$ra" -ge 0 ] || ra=0
          fi
          ;;
      esac
    done
    try=$((try + 1))
    wait=$((2 ** (try < 6 ? try : 6)))
    [ "$wait" -le 60 ] || wait=60
    if [ -n "$ra" ]; then wait=$ra; fi
    if [ $(($(date +%s) + wait)) -ge "$DEADLINE" ]; then
      echo "apache-downloads.sh: ${file##*/}: gave up after $try round(s); the next would wait ${wait} s, past the budget" >&2
      rm -f "$hdr"
      return 1
    fi
    sleep "$wait"
  done
}

fetch() {
  local dir=$1 p path sum ok=0
  mkdir -p "$dir"
  DEADLINE=$(($(date +%s) + ${FETCH_BUDGET:-600}))
  for p in "${pins[@]}"; do
    read -r path sum <<<"$p"
    # shellcheck disable=SC2046 # one URL a word
    get "$sum" "$dir/${path##*/}" $(urls "$path") || ok=1
  done
  return $ok
}

case ${1:-} in
  fetch)
    [ $# -eq 2 ] || { echo "usage: apache-downloads.sh fetch <dir>" >&2; exit 2; }
    fetch "$2"
    ;;
  pins)
    printf '%s\n' "${pins[@]}"
    ;;
  urls)
    [ $# -eq 2 ] || { echo "usage: apache-downloads.sh urls <path>" >&2; exit 2; }
    urls "$2"
    ;;
  *)
    echo "usage: apache-downloads.sh fetch <dir> | pins | urls <path>" >&2
    exit 2
    ;;
esac
