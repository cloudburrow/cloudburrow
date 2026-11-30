#!/bin/sh
# race-shards.sh: the parts `make test-race` is split into in ci.yml's unit
# job, one job a part, so no job passes 15 minutes (docs/ci.md, "No job over
# 15 minutes"): the whole of test-race took 30 to 47 minutes in one job
# (main run 46104074032; macOS the slowest). Every package runs in exactly
# one part, and each test of a split package in exactly one of its parts
# (test/repo's TestRaceShardsRunEveryPackageOnce).
#
#   race-shards.sh list                     the parts, one a line
#   race-shards.sh pkgs <part> <wasm-pkg>...
#                                           the packages a part runs
#   race-shards.sh run <part> <timeout> <wasm-timeout> <wasm-pkg>...
#                                           runs a part's go test -race
#
# The packages that run WebAssembly on wazero (the Makefile's WASM_PKGS)
# run one package at a time (-p 1) under the wasm timeout, as test-race runs
# them, each in a part of its own; internal/service/vertexai, the slowest
# (up to 600 s on macos-latest), in two: its three wasm tests
# (TestSpeechBatchRecognize, TestDocumentAIBatchShards and TestRecognize,
# 151 of its 226 s under -race on an M-series Mac) and the rest.
# cmd/cloudburrow, which imports every service and so takes the longest to
# compile under -race (its part of rest-1 took 13 of that job's 14 minutes
# on ubuntu-latest, PR #2274's first run, and 12.8 alone in its second), is
# in two parts of its own, cli-1 and cli-2, its tests split by a hash of
# their names (cli-tests); ci.yml compiles its race test binary once
# (go test -c -race, the race-binaries job) and both run it, named by
# CLI_RACE_TEST, from cmd/cloudburrow. Without CLI_RACE_TEST they run go
# test -race with the half's -run. The other packages are split over RACE_REST_PARTS parts by their measured seconds
# (RACE_WEIGHTS, macos-latest, run 46314075305; seven parts' worth of
# packages in four had rest-4 at 13.4 minutes there, so six since),
# longest first to the lightest part, and those with no weight by a hash
# of their path.
set -eu

RACE_REST_PARTS=6
RACE_CLI_PARTS=2
VERTEXAI_WASM_TESTS='^(TestSpeechBatchRecognize|TestDocumentAIBatchShards|TestRecognize)$'
RACE_WEIGHTS='./test/repo 302
./internal/bigqueryfront 136
./internal/netfwd 119
./internal/ocr 93
./tools/coverage 73
./test/install 48
./internal/service/storage 43
./third_party/aac-go 41
./internal/archtest 41
./internal/modelgarden 36
./internal/service/compute 33
./internal/adapter/run 32
./internal/service/kms 25
./internal/service/resourcemanager 24
./internal/supervisor 19
./internal/pubsubfront 14
./internal/service/workflows 13
./third_party/govpx/vp9hbd 11
./internal/speaker 10
./internal/firestoreadmin 10
./internal/bigtablefront 10
./internal/osvscan 9
./third_party/zetasketch/hllplus 8
./internal/service/networkservices 8
./internal/service/logging 7
./internal/service/datamigration 7
./internal/cluster 7'

list() {
  echo vertexai-wasm
  echo vertexai-rest
  echo embedding
  echo speech
  i=1
  while [ "$i" -le "$RACE_CLI_PARTS" ]; do
    echo "cli-$i"
    i=$((i + 1))
  done
  i=1
  while [ "$i" -le "$RACE_REST_PARTS" ]; do
    echo "rest-$i"
    i=$((i + 1))
  done
}

# rest <n>: the packages of rest-<n>, as ./relative paths.
rest() {
  # Separate commands, so a go list failure fails the script (sh has no
  # pipefail) rather than leaving the wasm packages, or cmd/cloudburrow
  # (the cli part), in a rest part.
  wasm=$(go list "$@" ./cmd/cloudburrow/)
  all=$(go list ./...)
  printf '%s\n' "$all" | grep -vxF -e "$wasm" | sed 's|^github.com/cloudburrow/cloudburrow|.|' |
    RACE_WEIGHTS=$RACE_WEIGHTS LC_ALL=C awk '
      BEGIN { n = split(ENVIRON["RACE_WEIGHTS"], l, "\n"); for (i = 1; i <= n; i++) { split(l[i], f, " "); w[f[1]] = f[2] } }
      { print (($1 in w) ? w[$1] : -1) "\t" $1 }' |
    LC_ALL=C sort -t "	" -k1,1nr -k2,2 |
    LC_ALL=C awk -F '\t' -v parts="$RACE_REST_PARTS" -v part="$part" '
      BEGIN { for (i = 1; i <= parts; i++) load[i] = 0; for (i = 32; i < 127; i++) ord[sprintf("%c", i)] = i }
      {
        if ($1 >= 0) {
          b = 1
          for (i = 2; i <= parts; i++) if (load[i] < load[b]) b = i
          load[b] += $1
        } else {
          h = 5381
          for (i = 1; i <= length($2); i++) h = (h * 33 + ord[substr($2, i, 1)]) % 2147483647
          b = h % parts + 1
        }
        if (b == part) print $2
      }'
}

# pkgs <part> <wasm-pkg>...: the part's packages.
pkgs() {
  part=$1
  shift
  case "$part" in
    vertexai-wasm | vertexai-rest) echo ./internal/service/vertexai/ ;;
    embedding) echo ./internal/embedding/ ;;
    speech) echo ./internal/speech/ ;;
    cli-*)
      n=${part#cli-}
      case "$n" in '' | *[!0-9]*) echo "race-shards.sh: unknown part $part" >&2; exit 2 ;; esac
      [ "$n" -ge 1 ] && [ "$n" -le "$RACE_CLI_PARTS" ] || { echo "race-shards.sh: unknown part $part" >&2; exit 2; }
      echo ./cmd/cloudburrow/
      ;;
    rest-*)
      part=${part#rest-}
      case "$part" in '' | *[!0-9]*) echo "race-shards.sh: unknown part rest-$part" >&2; exit 2 ;; esac
      [ "$part" -ge 1 ] && [ "$part" -le "$RACE_REST_PARTS" ] || { echo "race-shards.sh: unknown part rest-$part" >&2; exit 2; }
      rest "$@"
      ;;
    *) echo "race-shards.sh: unknown part $part" >&2; exit 2 ;;
  esac
}

# cli_tests <n> <list>: the tests of cmd/cloudburrow (one a line in the
# file <list>, as -test.list prints them) that cli-<n> runs, by a hash of
# each name.
cli_tests() {
  grep '^Test' "$2" | LC_ALL=C awk -v parts="$RACE_CLI_PARTS" -v part="$1" '
    BEGIN { for (i = 32; i < 127; i++) ord[sprintf("%c", i)] = i }
    {
      h = 5381
      for (i = 1; i <= length($0); i++) h = (h * 33 + ord[substr($0, i, 1)]) % 2147483647
      if (h % parts + 1 == part) print
    }'
}

cmd=${1:-}
case "$cmd" in
  list) list ;;
  cli-tests)
    [ $# -eq 3 ] || { echo "usage: race-shards.sh cli-tests <n> <list-file>" >&2; exit 2; }
    cli_tests "$2" "$3"
    ;;
  pkgs)
    [ $# -ge 2 ] || { echo "usage: race-shards.sh pkgs <part> <wasm-pkg>..." >&2; exit 2; }
    shift
    pkgs "$@"
    ;;
  run)
    [ $# -ge 4 ] || { echo "usage: race-shards.sh run <part> <timeout> <wasm-timeout> <wasm-pkg>..." >&2; exit 2; }
    part=$2 timeout=$3 wasm_timeout=$4
    shift 4
    p=$(pkgs "$part" "$@")
    [ -n "$p" ] || { echo "race-shards.sh: part $part has no packages" >&2; exit 1; }
    case "$part" in
      cli-*)
        n=${part#cli-}
        tmp=$(mktemp)
        if [ -n "${CLI_RACE_TEST:-}" ]; then
          (cd cmd/cloudburrow && "$CLI_RACE_TEST" -test.list '.*') >"$tmp"
        else
          go test -race -list '.*' ./cmd/cloudburrow/ >"$tmp"
        fi
        run="^($(cli_tests "$n" "$tmp" | paste -sd'|' -))\$"
        [ "$run" != '^()$' ] || { echo "race-shards.sh: $part has no tests" >&2; exit 1; }
        echo "== $part: $(cli_tests "$n" "$tmp" | wc -l | tr -d ' ') of cmd/cloudburrow's $(grep -c '^Test' "$tmp") tests"
        rm -f "$tmp"
        if [ -n "${CLI_RACE_TEST:-}" ]; then
          cd cmd/cloudburrow
          exec "$CLI_RACE_TEST" -test.timeout "$timeout" -test.run "$run"
        fi
        exec go test -race -timeout "$timeout" -run "$run" ./cmd/cloudburrow/
        ;;
      vertexai-wasm) set -- -p 1 -timeout "$wasm_timeout" -run "$VERTEXAI_WASM_TESTS" ;;
      vertexai-rest) set -- -p 1 -timeout "$wasm_timeout" -skip "$VERTEXAI_WASM_TESTS" ;;
      embedding | speech) set -- -p 1 -timeout "$wasm_timeout" ;;
      *) set -- -timeout "$timeout" ;;
    esac
    # The package list is the part's, one word a package.
    # shellcheck disable=SC2086
    exec go test -race "$@" $p
    ;;
  *) echo "usage: race-shards.sh list|pkgs|run ..." >&2; exit 2 ;;
esac
