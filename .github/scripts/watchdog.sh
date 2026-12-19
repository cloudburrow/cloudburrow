# shellcheck shell=bash
# watchdog.sh: a test step's deadline, enforced before the job's (#2620).
# Sourced by every step that starts an instance and runs a suite on it
# (ci.yml's compat job, nightly-sql-ephemeral.yml's, functions.yml's and
# arm64.yml's cluster job; test/repo's TestTestStepsEndBeforeTheJobTimeout2620),
# and by ci.yml's unit and unit-cli race steps (#3125).
#
# Main run 47796761772's memorystore 5/16 hung in "Start an instance and
# run the compatibility suite" until the job's timeout-minutes cancelled it:
# no log, no diagnostics, no block logs were uploaded, and nothing named
# what hung. A go test -timeout bounds only the test binary; the step's
# other commands (prefetch, up, a docker build, env, a tee a leftover child
# keeps open) had no bound but the job's.
#
# The job's first step writes two deadlines, in seconds since the epoch,
# from the job's start and its timeout-minutes T:
#
#   STEP_DEADLINE = start + T*60 - 90   the watchdog fires
#   JOB_DEADLINE  = STEP_DEADLINE - 30  the latest any go test -timeout ends
#
# 90 s (WATCHDOG_RESERVE) is what the job keeps after a step is stopped:
# the watchdog's own stop (at most 20 s, below), then the failure path's
# steps, which took at most 33 s together in the 29 failed compat jobs of
# main's last 40 runs (the egress block's check 2 s, the three uploads 2 s
# each, diagnose 4 s, the teardown 21 s): so the compat log, the block's
# logs and the diagnostics are always uploaded. 30 s lets go test's own
# -timeout fire first: it panics naming the running tests ("running
# tests:") with every goroutine's stack, and the step fails on it.
#
#   watchdog_start [log...]   in the step, before its first command that
#                             can hang; the logs are where its go tests'
#                             -v output goes (compat.log, browser.log, ...)
#   left                      a go test -timeout: what is left of the part
#                             (PART_DEADLINE, else JOB_DEADLINE), at least
#                             60 s, and never past STEP_DEADLINE - 20 s
#
# At STEP_DEADLINE, if the step is still running, the watchdog:
#   1. prints an ::error naming the step's running tests: each "=== RUN" or
#      "=== CONT" in the logs with no "--- PASS/FAIL/SKIP" line yet, or, with
#      none, that the hang is outside the tests;
#   2. prints the step's process tree, so a hang in up, prefetch, docker or
#      a pipe is named too;
#   3. sends SIGQUIT to every Go test binary (*.test) under the step: Go
#      prints every goroutine's stack and exits;
#   4. 10 s later, SIGSTOP to every process of the step and to the step's
#      shell, sweep after sweep until none is left running, then SIGKILL to
#      them all, and again to anything of the step's still left; it exits
#      once nothing of the step's is.
# A process of the step is one under the step's shell, or one that carries
# the step's tag, WATCHDOG_TAG_<id>=1, which watchdog_start exports, so
# every process the step starts inherits it. The tag finds what the tree
# loses: a process forked after a sweep whose parent is then stopped is
# reparented to PID 1 (launchd, init) and is no longer under the step, but
# it still holds the step's output open. Main run 50162727119's repo-2
# (#3140): TestWatchdogStopsAHungStep2620's step ended, a descendant kept
# its output pipe, and go test waited on it until the job's watchdog. A
# process that clears its environment (env -i) carries no tag.
# The step then fails, and the job's always() and failure() steps run.
# Every 60 s until then it prints one line: the time left, the running
# tests, and the runner's free memory and load, so a step that starves the
# runner shows it in the log.
#
# A step whose go test runs its test binaries through scripts/race-shards.sh
# exec (ci.yml's unit and unit-cli, #3256) exports RACE_PROGRESS, the file
# where each binary's start and end are written: with no -v log, the
# minute's line and the ::error name the packages whose binaries are
# running from it.

WATCHDOG_RESERVE=90

# left: a go test -timeout ("<n>s").
left() {
  local now d s cap
  now=$(date +%s)
  d=${PART_DEADLINE:-${JOB_DEADLINE:?left: no JOB_DEADLINE, which the first step of the job writes}}
  if [ -n "${JOB_DEADLINE:-}" ] && [ "$d" -gt "$JOB_DEADLINE" ]; then d=$JOB_DEADLINE; fi
  s=$(( d - now ))
  [ "$s" -ge 60 ] || s=60
  if [ -n "${STEP_DEADLINE:-}" ]; then
    cap=$(( STEP_DEADLINE - 20 - now ))
    [ "$s" -le "$cap" ] || s=$cap
  fi
  [ "$s" -ge 1 ] || s=1
  echo "${s}s"
}

# _watchdog_running <log...>: the tests started and not yet ended.
_watchdog_running() {
  local f logs=()
  for f in "$@"; do [ -r "$f" ] && logs+=("$f"); done
  [ ${#logs[@]} -gt 0 ] || return 0
  awk '
    /^=== (RUN|CONT) / { if (!($3 in run)) order[++n] = $3; run[$3] = 1 }
    /^ *--- (PASS|FAIL|SKIP): / { delete run[$3] }
    END { for (i = 1; i <= n; i++) if (order[i] in run) { printf "%s%s", (k++ ? " " : ""), order[i] } }
  ' "${logs[@]}"
}

# _watchdog_packages: the packages RACE_PROGRESS has started and not ended.
_watchdog_packages() {
  [ -n "${RACE_PROGRESS:-}" ] && [ -r "$RACE_PROGRESS" ] || return 0
  awk '
    $1 == "start" { if (!($2 in run)) order[++n] = $2; run[$2] = 1 }
    $1 == "end" { delete run[$2] }
    END { for (i = 1; i <= n; i++) if (order[i] in run) { printf "%s%s", (k++ ? " " : ""), order[i] } }
  ' "$RACE_PROGRESS"
}

# _watchdog_tree <root> <skip>: the PIDs under <root>, those under <skip>
# (the watchdog) left out.
_watchdog_tree() {
  ps -A -o pid= -o ppid= | awk -v root="$1" -v skip="$2" '
    { parent[$1] = $2 }
    END {
      for (p in parent) {
        x = p
        while (x in parent && x != root && x != skip && x > 1) x = parent[x]
        if (x == root && p != root) print p
      }
    }'
}

# _watchdog_ps <pid...>: the processes, their command lines cut short and
# any token in them redacted.
_watchdog_ps() {
  [ $# -gt 0 ] || return 0
  ps -o pid=,ppid=,etime=,stat=,args= -p "$(echo "$@" | tr ' ' ',')" 2>/dev/null |
    cut -c1-240 | sed -E "s/(token[^=:]*[=:][[:space:]]*['\"]?)[A-Za-z0-9._~+/=-]+/\1<redacted>/Ig; s/(Bearer )[A-Za-z0-9._~+/=-]+/\1<redacted>/g"
}

_watchdog_mem() {
  if [ -r /proc/meminfo ]; then
    awk '/^MemAvailable:/ { printf "%.1f GiB free", $2 / 1048576 }' /proc/meminfo
  else
    vm_stat 2>/dev/null | awk '/Pages free/ { gsub("\\.", "", $3); printf "%.1f GiB free", $3 * 16384 / 1073741824 }'
  fi
  printf ', load %s' "$(uptime | sed -E 's/.*load averages?: //')"
}

watchdog_start() {
  [ -n "${STEP_DEADLINE:-}" ] || { echo "watchdog_start: no STEP_DEADLINE (the job's first step writes it)" >&2; return 2; }
  # The step's tag (#3140), exported so every process the step starts
  # carries it; a variable of its own a watchdog, so a step's watchdog and
  # one of a step under it (test/repo's) each find their own.
  WATCHDOG_ID="$$_${RANDOM}${RANDOM}_$(date +%s)"
  export "WATCHDOG_TAG_${WATCHDOG_ID}=1"
  # A process of its own (this file, run), so its $$ is its PID and it can
  # leave itself out of what it stops; without the tag (env -u, which
  # execs bash in the same process), so it never finds itself.
  env -u "WATCHDOG_TAG_${WATCHDOG_ID}" bash "${BASH_SOURCE[0]}" "$$" "$STEP_DEADLINE" "${JOB_START:-}" "$WATCHDOG_ID" "$@" &
  WATCHDOG_PID=$!
  # A step that ends before its deadline ends its watchdog.
  trap 'kill "$WATCHDOG_PID" 2>/dev/null' EXIT
}

# _watchdog_tagged <id>: the PIDs that carry WATCHDOG_TAG_<id>=1 in their
# environment: from /proc on Linux (GNU grep, one NUL-ended entry a line),
# ps -E on macOS (which shows no environment for Apple's own binaries:
# those the tree and the freeze below must catch). Neither searches the
# arguments of a process, and the watchdog and its children carry no tag;
# on macOS the id reaches awk by ENVIRON, never as the tag's whole text.
_watchdog_tagged() {
  if [ -r /proc/self/environ ]; then
    grep -lzxF -- "WATCHDOG_TAG_$1=1" /proc/[0-9]*/environ 2>/dev/null |
      while read -r p; do
        p=${p#/proc/}
        echo "${p%/environ}"
      done
  else
    ps -A -E -ww -o pid=,command= 2>/dev/null |
      WD_ID=$1 awk 'BEGIN { t = "WATCHDOG_TAG_" ENVIRON["WD_ID"] "=1" } { s = $0 " "; if (index(s, " " t " ")) print $1 }'
  fi
}

# _watchdog_procs <step> <self> <id>: the step's processes: its shell, those
# under it, and those carrying its tag; the watchdog and its own left out.
_watchdog_procs() {
  local p mine
  mine=" $(_watchdog_tree "$2" 0 | tr '\n' ' ') $2 "
  {
    kill -0 "$1" 2>/dev/null && echo "$1"
    _watchdog_tree "$1" "$2"
    _watchdog_tagged "$3"
  } | sort -un | while read -r p; do
    case "$mine" in *" $p "*) ;; *) echo "$p" ;; esac
  done
}

# _watchdog_run <step shell PID> <deadline> <job start> <id> [log...]
_watchdog_run() {
  local step=$1 deadline=$2 start=$3 id=$4 self=$$ next now running elapsed tests p alive left frozen new pkgs
  shift 4
  next=$(( $(date +%s) + 60 ))
  while :; do
    kill -0 "$step" 2>/dev/null || exit 0
    now=$(date +%s)
    [ "$now" -lt "$deadline" ] || break
    if [ "$now" -ge "$next" ]; then
      running=$(_watchdog_running "$@")
      [ -n "$running" ] || running=$(_watchdog_packages)
      echo "watchdog: $(date -u +%T), $(( deadline - now )) s to the step's deadline; running: $running; $(_watchdog_mem)" >&2
      next=$(( now + 60 ))
    fi
    sleep 1
  done
  # From here the step's own exit, which the stop below causes, must not
  # end the watchdog before its SIGKILL.
  trap '' TERM INT
  running=$(_watchdog_running "$@")
  tests=""
  for p in $(_watchdog_procs "$step" "$self" "$id"); do
    case "$(ps -o comm= -p "$p" 2>/dev/null)" in *.test) tests+=" $p" ;; esac
  done
  # A step with no -v log (ci.yml's unit and unit-cli, #3125) cannot name
  # its running tests, but its test binaries' stacks below do.
  if [ -z "$running" ]; then
    pkgs=$(_watchdog_packages)
    if [ -n "$tests" ] && [ $# -eq 0 ] && [ -n "$pkgs" ]; then
      running="the tests of $pkgs (no -v log names them): see each test binary's goroutine stacks below"
    elif [ -n "$tests" ] && [ $# -eq 0 ]; then
      running="the tests of the test binaries below (no -v log names them): see each one's goroutine stacks"
    else
      running="no test: the hang is outside the test binaries, see the processes below"
    fi
  fi
  elapsed=""
  [ -z "$start" ] || elapsed=", $(( $(date +%s) - start )) s into the job"
  echo "::error title=step deadline (#2620)::the step was still running at its deadline ($(date -u +%T)${elapsed}, $WATCHDOG_RESERVE s before the job's timeout-minutes) and is stopped so the logs and diagnostics upload. Running: $running" >&2
  echo "== watchdog: the step's processes ($(_watchdog_mem))" >&2
  # shellcheck disable=SC2046
  _watchdog_ps $(_watchdog_procs "$step" "$self" "$id") >&2
  if [ -n "$tests" ]; then
    echo "== watchdog: SIGQUIT to the test binaries ($tests ): each prints every goroutine's stack" >&2
    # shellcheck disable=SC2086
    kill -QUIT $tests 2>/dev/null
    for _ in $(seq 1 10); do
      alive=""
      for p in $tests; do kill -0 "$p" 2>/dev/null && alive=1; done
      [ -n "$alive" ] || break
      sleep 1
    done
  fi
  # Then the rest of the step, frozen first and killed after (#3140): a
  # process signalled while it runs can fork on the signal (a trap) or
  # between a sweep and the kill, and exit, and its child, reparented to
  # PID 1, leaves the tree with the step's output still open. So: SIGSTOP
  # to the step's processes, sweep after sweep, until a sweep finds none
  # not yet stopped (a stopped process forks nothing, and a child forked
  # before its parent stopped is under it at the next sweep); then SIGKILL
  # to all of them at once, which runs no handler. Then, each 0.5 s, SIGKILL
  # to anything of the step's still left (by its tag), and the watchdog
  # ends as soon as nothing is: it holds the step's output open while it
  # runs, and so does anything of the step's that outlives it.
  frozen=" "
  for _ in $(seq 1 40); do
    new=""
    for p in $(_watchdog_procs "$step" "$self" "$id"); do
      case "$frozen" in *" $p "*) ;; *) new+=" $p" ;; esac
    done
    [ -n "$new" ] || break
    # shellcheck disable=SC2086
    kill -STOP $new 2>/dev/null
    frozen+="${new# } "
  done
  # shellcheck disable=SC2086
  kill -KILL $frozen 2>/dev/null
  for _ in $(seq 1 20); do
    left=$(_watchdog_procs "$step" "$self" "$id")
    [ -n "$left" ] || exit 0
    # shellcheck disable=SC2086
    kill -KILL $left 2>/dev/null
    sleep 0.5
  done
  left=$(_watchdog_procs "$step" "$self" "$id")
  if [ -n "$left" ]; then
    echo "::error title=step deadline (#2620)::processes of the step outlived SIGKILL and may hold its output open:" >&2
    # shellcheck disable=SC2086
    _watchdog_ps $left >&2
  fi
  exit 0
}

# Run, not sourced: the watchdog itself (watchdog_start).
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  _watchdog_run "$@"
fi
