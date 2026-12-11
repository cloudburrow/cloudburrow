#!/usr/bin/env bash
# bounded.sh: runs one network command (gh, docker pull, git fetch) with a
# bound on its time, a line every 30 s while it runs, a bounded number of
# tries, and an ::error naming what it was for when it gives up, so no CI
# step waits silently on a stalled connection until its job's limit
# (docs/ci.md, "Bounded network calls"; #2620).
#
#   bounded.sh [-m seconds] [-t tries] [-q] <what> -- <command>...
#
# -m (default 120) bounds each try: the command is sent SIGTERM when it is
# reached, and SIGKILL 5 s later. -t (default 1) is the tries; only a
# command that is safe to repeat (a read, a pull, a fetch) is given more
# than one. A try's bound never runs past SETUP_DEADLINE (seconds since the
# epoch) when it is set, so a compat part's setup gives up, naming the
# call, before its job's 15 minutes run out. The command's stdin, stdout
# and exit status are its own; bounded.sh writes to stderr only, and exits
# 124 when the last try ran out of time. With -q a command that fails (not
# one that runs out of time) is not retried and gets no ::error: for a
# check such as `gh release view`, whose failure is an answer.
set -uo pipefail

usage="usage: bounded.sh [-m seconds] [-t tries] [-q] <what> -- <command>..."
max=120
tries=1
quiet=0
while getopts m:t:q o; do
  case $o in
  m) max=$OPTARG ;;
  t) tries=$OPTARG ;;
  q) quiet=1 ;;
  *) echo "$usage" >&2; exit 2 ;;
  esac
done
shift $((OPTIND - 1))
[ $# -ge 3 ] && [ "$2" = -- ] || { echo "$usage" >&2; exit 2; }
what=$1
shift 2

start=$(date +%s)
flag=$(mktemp "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/bounded.XXXXXX") || exit 1
trap 'rm -f "$flag"' EXIT
# The command's stdin, which a background job would otherwise lose.
exec 3<&0

try=0 rc=0 reason=""
while [ "$try" -lt "$tries" ]; do
  try=$((try + 1))
  bound=$max
  if [ -n "${SETUP_DEADLINE:-}" ]; then
    left=$((SETUP_DEADLINE - $(date +%s)))
    [ "$left" -ge "$bound" ] || bound=$left
  fi
  if [ "$bound" -le 0 ]; then
    reason="setup's deadline (SETUP_DEADLINE) had passed"
    rc=124
    break
  fi
  : >"$flag"
  "$@" <&3 3<&- &
  pid=$!
  (
    s=0
    while sleep 1 >/dev/null 2>&1; do
      s=$((s + 1))
      kill -0 "$pid" 2>/dev/null || exit 0
      if [ "$s" -ge "$bound" ]; then
        echo timeout >"$flag"
        kill -TERM "$pid" 2>/dev/null
        sleep 5 >/dev/null 2>&1
        kill -KILL "$pid" 2>/dev/null
        exit 0
      fi
      [ $((s % 30)) -ne 0 ] || echo "bounded.sh: $what: still running after $s s (try $try of $tries, bound $bound s)" >&2
    done
  ) 3<&- &
  dog=$!
  wait "$pid"
  rc=$?
  kill "$dog" 2>/dev/null
  wait "$dog" 2>/dev/null
  if [ -s "$flag" ]; then
    rc=124
    reason="no result in $bound s (killed)"
  elif [ "$rc" -eq 0 ]; then
    secs=$(($(date +%s) - start))
    [ "$secs" -lt 30 ] || echo "bounded.sh: $what: done in $secs s" >&2
    exit 0
  else
    [ "$quiet" = 0 ] || exit "$rc"
    reason="exit status $rc"
  fi
  echo "bounded.sh: $what: try $try of $tries failed: $reason" >&2
  [ "$try" -lt "$tries" ] && sleep $((try * 5))
done
echo "::error title=network call failed::$what: $reason; gave up after $try of $tries tries in $(($(date +%s) - start)) s (bound $max s a try)" >&2
exit "$rc"
