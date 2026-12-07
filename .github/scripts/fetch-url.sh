#!/usr/bin/env bash
# fetch-url.sh: downloads one URL to a file with a bound on a stall and on
# the whole download, a progress line every 30 s, a bounded number of
# tries, and an ::error naming what it was fetching and why when it gives
# up (docs/ci.md, "Bounded network calls"; #2620). Main's run 47796761772
# lost a part to a curl with --retry and no --max-time, which printed
# nothing for 8 minutes until the job's 15-minute limit cancelled it.
#
#   fetch-url.sh [-m seconds] [-t tries] <what> <url> <file>
#
# -m (default 300) bounds the whole download, every try and wait included;
# -t (default 3) is the most tries. A try fails when no byte arrived for
# FETCH_URL_STALL_SECONDS (default 60, curl's --speed-limit 1 with
# --speed-time), or when it would run past the bound (--max-time), or on
# any error, HTTP's included; the next try waits FETCH_URL_RETRY_WAIT
# (default 5) seconds times the tries so far. The bound never runs past SETUP_DEADLINE
# (seconds since the epoch) when it is set, so a compat part's setup gives
# up, naming the download, before its job's 15 minutes run out. The file
# is written only whole (<file>.part until then). With FETCH_ARTIFACT_LOG,
# "<what>\t<seconds>" is appended there, which the compat job's "Check the
# time setup left" names when setup ran long. FETCH_URL_ANNOTATION=warning
# makes the last line a ::warning, for a file whose absence fails only the
# tests that read it.
set -uo pipefail

usage="usage: fetch-url.sh [-m seconds] [-t tries] <what> <url> <file>"
budget=300
tries=3
while getopts m:t: o; do
  case $o in
  m) budget=$OPTARG ;;
  t) tries=$OPTARG ;;
  *) echo "$usage" >&2; exit 2 ;;
  esac
done
shift $((OPTIND - 1))
[ $# -eq 3 ] || { echo "$usage" >&2; exit 2; }
what=$1 url=$2 file=$3
stall=${FETCH_URL_STALL_SECONDS:-60}

start=$(date +%s)
end=$((start + budget))
if [ -n "${SETUP_DEADLINE:-}" ] && [ "$SETUP_DEADLINE" -lt "$end" ]; then end=$SETUP_DEADLINE; fi
err=$(mktemp "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/fetch-url.XXXXXX") || exit 1
ticker=""
trap 'rm -f "$err"; [ -z "$ticker" ] || kill "$ticker" 2>/dev/null' EXIT

mb() { echo "$(( $1 / 1000000 )).$(( $1 / 100000 % 10 ))"; }
size() { if [ -f "$1" ]; then wc -c <"$1" | tr -d ' '; else echo 0; fi; }

try=0 why=""
while [ "$try" -lt "$tries" ]; do
  left=$((end - $(date +%s)))
  if [ "$left" -le 0 ]; then
    [ -n "$why" ] || why="no time was left of its bound"
    break
  fi
  try=$((try + 1))
  rm -f "$file.part"
  curl -fsSL --connect-timeout 20 --speed-limit 1 --speed-time "$stall" --max-time "$left" \
    -o "$file.part" "$url" 2>"$err" &
  pid=$!
  (
    s=0
    while sleep 30 >/dev/null 2>&1; do
      s=$((s + 30))
      echo "fetch-url.sh: $what: $(mb "$(size "$file.part")") MB after $(( $(date +%s) - start )) s (try $try of $tries)" >&2
    done
  ) &
  ticker=$!
  wait "$pid"
  rc=$?
  kill "$ticker" 2>/dev/null
  wait "$ticker" 2>/dev/null
  ticker=""
  if [ "$rc" -eq 0 ]; then
    mv -f "$file.part" "$file" || exit 1
    bytes=$(size "$file")
    secs=$(( $(date +%s) - start ))
    [ "$secs" -gt 0 ] || secs=1
    echo "fetch-url.sh: $what: $(mb "$bytes") MB in $secs s ($(mb $((bytes / secs))) MB/s, $try of $tries tries)" >&2
    [ -z "${FETCH_ARTIFACT_LOG:-}" ] || printf '%s\t%s\n' "$what" "$secs" >>"$FETCH_ARTIFACT_LOG"
    exit 0
  fi
  case $rc in
  28)
    if [ "$(( $(date +%s) - start ))" -ge "$((end - start))" ]; then
      why="reached its $((end - start)) s bound"
    else
      why="stalled: no byte for $stall s"
    fi
    ;;
  6) why="could not resolve its host" ;;
  7) why="could not connect" ;;
  22) why="HTTP error" ;;
  *) why="curl exit status $rc" ;;
  esac
  msg=$(grep . "$err" | tail -n 1)
  why="$why${msg:+ ($msg)}; $(mb "$(size "$file.part")") MB received"
  echo "fetch-url.sh: $what: try $try of $tries failed: $why" >&2
  rm -f "$file.part"
  if [ "$try" -lt "$tries" ]; then
    wait=$((try * ${FETCH_URL_RETRY_WAIT:-5}))
    left=$((end - $(date +%s)))
    [ "$wait" -lt "$left" ] || wait=$left
    [ "$wait" -le 0 ] || sleep "$wait"
  fi
done
echo "::${FETCH_URL_ANNOTATION:-error} title=download failed::$what ($url): $why; gave up after $try of $tries tries in $(( $(date +%s) - start )) s (bounds: no byte for $stall s; $((end - start)) s in all)" >&2
[ -z "${FETCH_ARTIFACT_LOG:-}" ] || printf '%s\t%s\n' "$what" "$(( $(date +%s) - start ))" >>"$FETCH_ARTIFACT_LOG"
exit 1
