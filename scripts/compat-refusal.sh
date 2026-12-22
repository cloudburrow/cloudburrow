#!/bin/sh
# compat-refusal.sh: ci.yml's compat parts refused at setup, and their one
# retry (#2902; docs/ci.md, "Parts refused at setup").
#
# A part whose setup (downloads, cache restores, image loads, `up`) leaves
# its tests less time than they are planned at refuses to start them ("setup
# ran long"). A slow runner's network and disk did that, not the code under
# test, so a part refused before any test of its job started is run once
# more, on a new runner, by the compat-retry job. So is one whose setup
# could not download an artifact of the run (download-failed, #3364: main
# run 51009628246's run 4/31 lost a range of compat-tools-image to setup's
# deadline, failed its setup, and was not retried, so its 92 tests ran
# nowhere). Nothing else is retried: a part in which any test started, or
# the retry itself, still fails.
#
#   compat-refusal.sh refuse <message>
#       At a "setup ran long" gate, in the part's workspace (SHARD, PART,
#       PARTS, JOB_START, GITHUB_ENV; COMPAT_RETRY set in the retry). When no
#       test has started in this job (no test line in the workspace's *.log)
#       and this is not the retry, it writes compat-refused.tsv, sets
#       COMPAT_REFUSED=1 in GITHUB_ENV, warns, and succeeds: the part's
#       later test steps skip, and its compat-refused-<shard>-<part>
#       artifact asks for the retry. Otherwise it prints the ::error and
#       fails.
#   compat-refusal.sh download-failed
#       In a setup step whose artifact download failed (#3364): when
#       .github/scripts/fetch-artifact.sh noted, in FETCH_ARTIFACT_FAILED,
#       an artifact it could not list or download (an API call, a range or
#       a digest that failed, or setup's deadline that ran out: a new
#       runner's network may well get it), refuses as refuse does, naming
#       them, and succeeds when the part is to be retried, so the step
#       passes and the part's later steps skip. Otherwise (no such note: the
#       step failed on something else, or an artifact that does not exist)
#       it fails, and so does the step.
#   compat-refusal.sh tests-ran <dir> [<maxdepth>]
#       Prints the first *.log under <dir> with a test's start or result
#       line, and succeeds only if there is one.
#   compat-refusal.sh matrix <dir> <output-file>
#       Reads the compat-refused-* artifacts downloaded into <dir> and
#       appends to <output-file> (GITHUB_OUTPUT) matrix=, the retry's
#       {"include":[{"shard":..,"part":..,"parts":..,"retry":"-retry"}]},
#       and any=true or any=false; warns once a part, with its setup time.
#   compat-refusal.sh retried <log-dir>
#       For compat-coverage, on a part's compat-log artifact: succeeds (0)
#       if the part was refused before any test, so its retry's logs
#       (<log-dir>-retry) stand for it; 1 if it was not refused; 2, naming
#       the log, if it was marked refused yet a test ran.
set -eu

marker=compat-refused.tsv

tests_ran() {
  dir=$1
  if [ -n "${2:-}" ]; then
    set -- -maxdepth "$2"
  else
    set --
  fi
  # go test -v's lines: a test's start (=== RUN, PAUSE, CONT) or its result
  # (--- PASS, FAIL, SKIP), a subtest's indented.
  find "$dir" "$@" -type f -name '*.log' -exec grep -lE '^ *(=== (RUN|PAUSE|CONT)|--- (PASS|FAIL|SKIP):) +Test' {} + 2>/dev/null | head -n 1
}

refuse() {
  msg=$1
  case "${SHARD:-}" in '' | *[!a-z0-9]*) echo "compat-refusal.sh: SHARD (${SHARD:-}) is not a shard name" >&2; return 2 ;; esac
  case "${PART:-}" in '' | *[!0-9]*) echo "compat-refusal.sh: PART (${PART:-}) is not a number" >&2; return 2 ;; esac
  case "${PARTS:-}" in '' | *[!0-9]*) echo "compat-refusal.sh: PARTS (${PARTS:-}) is not a number" >&2; return 2 ;; esac
  [ -n "${GITHUB_ENV:-}" ] || { echo "compat-refusal.sh: no GITHUB_ENV" >&2; return 2; }
  now=$(date +%s)
  setup=$((now - ${JOB_START:-$now}))
  if [ -n "${COMPAT_RETRY:-}" ]; then
    echo "::error title=setup ran long::$msg This was the part's retry, so it is not retried again (#2902): re-run the part."
    return 1
  fi
  ran=$(tests_ran . 1)
  if [ -n "$ran" ]; then
    echo "::error title=setup ran long::$msg Tests had already run in this job ($ran), so it is not retried (#2902): re-run the part."
    return 1
  fi
  printf '%s\t%s\t%s\t%s\t%s\n' "$SHARD" "$PART" "$PARTS" "$setup" "$(printf '%s' "$msg" | tr '\t\n' '  ')" >"$marker"
  echo "COMPAT_REFUSED=1" >>"$GITHUB_ENV"
  echo "::warning title=setup ran long; part retried::$msg No test had started in this job, so the compat-retry job runs this part once more on a new runner, as \"official SDK compatibility retry ($SHARD $PART/$PARTS)\" (#2902)."
}

download_failed() {
  f=${FETCH_ARTIFACT_FAILED:-}
  if [ -z "$f" ] || [ ! -s "$f" ]; then
    echo "compat-refusal.sh: the step failed, and fetch-artifact.sh noted no download it could not finish (FETCH_ARTIFACT_FAILED${f:+ $f} has none), so the part is not refused and retried: the lines above say why it failed"
    return 1
  fi
  # Each artifact once, with its first reason.
  what=$(awk -F '\t' 'NF >= 1 && $1 != "" && !seen[$1]++ { printf "%s%s (%s)", (n++ ? ", " : ""), $1, $2 }' "$f")
  now=$(date +%s)
  refuse "setup took $((now - ${JOB_START:-$now})) s and a download failed: $what (the fetch-artifact.sh lines above). The tests were not started."
}

matrix() {
  dir=$1 out=$2
  rows=$(mktemp)
  # download-artifact puts one matched artifact at <dir> itself, several
  # each in <dir>/<name>.
  for f in "$dir/$marker" "$dir"/*/"$marker"; do
    [ -f "$f" ] || continue
    cat "$f" >>"$rows"
  done
  # awk, not read: with a tab IFS, read folds empty fields away.
  sort -u "$rows" | awk -F '\t' -v out="$out" '
    NF == 0 { next }
    {
      shard = $1; part = $2; parts = $3; setup = $4; msg = $5
      if (shard !~ /^[a-z0-9]+$/) {
        printf "::error title=compat refusal::a refusal names no shard: %s\n", $0; bad = 1; next
      }
      if (part !~ /^[0-9]+$/ || parts !~ /^[0-9]+$/ || part + 0 < 1 || part + 0 > parts + 0) {
        printf "::error title=compat refusal::%s'"'"'s refusal names part %s of %s\n", shard, part, parts; bad = 1; next
      }
      if (setup !~ /^[0-9]+$/) setup = "?"
      e = e (n++ ? "," : "") sprintf("{\"shard\":\"%s\",\"part\":%d,\"parts\":%d,\"retry\":\"-retry\"}", shard, part, parts)
      printf "::warning title=compat part retried::%s %d/%d refused its tests after %s s of setup, before any test started; its retry runs as \"official SDK compatibility retry (%s %d/%d)\". %s\n", shard, part, parts, setup, shard, part, parts, msg
    }
    END {
      if (bad) exit 1
      printf "matrix={\"include\":[%s]}\n", e >> out
      printf "any=%s\n", (n ? "true" : "false") >> out
      printf "== %d compat parts refused at setup, to retry\n", n
    }' || { rm -f "$rows"; return 1; }
  rm -f "$rows"
}

retried() {
  d=$1
  [ -f "$d/$marker" ] || return 1
  ran=$(tests_ran "$d")
  if [ -n "$ran" ]; then
    echo "$d was refused at setup, yet a test ran in it ($ran)"
    return 2
  fi
  return 0
}

[ $# -ge 1 ] || { echo "usage: compat-refusal.sh refuse|download-failed|tests-ran|matrix|retried ..." >&2; exit 2; }
cmd=$1
shift
case "$cmd" in
  refuse)
    [ $# -eq 1 ] || { echo "usage: compat-refusal.sh refuse <message>" >&2; exit 2; }
    refuse "$1"
    ;;
  download-failed)
    [ $# -eq 0 ] || { echo "usage: compat-refusal.sh download-failed" >&2; exit 2; }
    download_failed
    ;;
  tests-ran)
    [ $# -ge 1 ] && [ $# -le 2 ] || { echo "usage: compat-refusal.sh tests-ran <dir> [<maxdepth>]" >&2; exit 2; }
    ran=$(tests_ran "$@")
    [ -n "$ran" ] || exit 1
    echo "$ran"
    ;;
  matrix)
    [ $# -eq 2 ] || { echo "usage: compat-refusal.sh matrix <dir> <output-file>" >&2; exit 2; }
    matrix "$1" "$2"
    ;;
  retried)
    [ $# -eq 1 ] || { echo "usage: compat-refusal.sh retried <log-dir>" >&2; exit 2; }
    retried "$1"
    ;;
  *)
    echo "compat-refusal.sh: unknown command $cmd" >&2
    exit 2
    ;;
esac
