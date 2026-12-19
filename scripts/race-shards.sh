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
#   race-shards.sh cli-tests|repo-tests <n> <list-file>
#                                           the tests of cmd/cloudburrow
#                                           (test/repo) cli-<n> (repo-<n>)
#                                           runs, of a -list output
#
#   race-shards.sh exec <test-binary> <arg>...
#                                           go test's -exec: runs a test
#                                           binary on RACE_DEADLINE
#
# RACE_DEADLINE (#3256), in seconds since the epoch, is the latest any of a
# part's tests may run: ci.yml's unit and unit-cli steps set it to the job's
# JOB_DEADLINE (.github/scripts/watchdog.sh). go test's -timeout counts from
# each test binary's own start, after its compile and link, and one go test
# runs a part's packages one binary after another (-p at a time), so a
# -timeout of what was left at the step's start let a binary started
# minutes in run past the job's 15 minutes: Go's timeout panic, which names
# the running tests with every goroutine's stack, could fire only for the
# first binaries. With RACE_DEADLINE set, run gives go test -exec
# "race-shards.sh exec", which starts each binary with -test.timeout of
# what is left to RACE_DEADLINE at that moment (at least 1 s), so every
# binary's panic comes by the deadline; and, with RACE_PROGRESS set (a
# file), writes "start <package>" when it starts and "end <package> <exit>
# <seconds>" when it ends, which the watchdog reads to name the packages
# still running each minute and at its deadline.
#
# The packages that run WebAssembly on wazero (the Makefile's WASM_PKGS)
# run one package at a time (-p 1) under the wasm timeout, as test-race runs
# them, each in a part of its own; internal/service/vertexai, the slowest
# (up to 600 s on macos-latest), in three: its three wasm tests
# (TestSpeechBatchRecognize, TestDocumentAIBatchShards and TestRecognize,
# 151 of its 226 s under -race on an M-series Mac) in two, the first
# alone (vertexai-wasm-1 and -2, #2621), and the rest.
# internal/bigqueryfront, 487 files over 1,035 packages, is a part of its
# own, bigquery (#2621): its compile under -race and its 135 s of tests
# held macOS's rest-1 at 12.5 and 12.8 minutes (main runs 47766943133 and
# 47796761772), the part's other 41 packages compiling beside it, though
# its weight was the 145 s of its tests alone.
# cmd/cloudburrow, which imports every service and so takes the longest to
# compile under -race (its part of rest-1 took 13 of that job's 14 minutes
# on ubuntu-latest, PR #2274's first run, and 12.8 alone in its second), is
# in two parts of its own, cli-1 and cli-2, its tests split by a hash of
# their names (cli-tests); ci.yml compiles its race test binary once
# (go test -c -race, the race-binaries job) and both run it, named by
# CLI_RACE_TEST, from cmd/cloudburrow. Without CLI_RACE_TEST they run go
# test -race with the half's -run. test/repo, the repository's checks,
# is in RACE_REPO_PARTS parts of its own, repo-1 to repo-7: alone it took
# 708 s of rest-1's go test on macos-latest (main run 47374693358, which
# cancelled the job at its 15 minutes, every package passed; 650 s and
# 643 s in 47239808392 and 47303490173), up from the 302 it weighed in
# 46314075305. Its tests are split by their measured seconds
# (RACE_REPO_WEIGHTS, under -race on an M-series Mac, every test of 1.5 s
# or more in Landing 203's go test -race -json run: 454 s in all, about
# 1.25 times that on ubuntu-latest and 2.2 on macos-latest, from main run
# 49063106371's repo parts), longest first to the lightest part, and
# those with no weight by a hash of their name (repo-tests;
# TestRaceShardsSplitTheRepoTestsOnce). #3114 (2026-12-17): four parts
# took repo-2 on macos-latest to 12.6 to 14.3 minutes in four main runs
# (50096994316's go test 714 s; 630 to 657 s in 49995044167, 50040287564
# and 50075765438), mostly TestAuthProxiesAndConnectorsOptOutOfTelemetry
# (141 s, no weight, so hashed into repo-2) and other unweighed tests.
# Every test of 1.5 s or more in a go test -race -json run of main
# 170739ca5 on an M-series Mac (912 s in all; macos-latest took 2.4 to
# 2.8 times a part's local seconds in those runs) is weighed now, at the
# larger of that run and its earlier weight: 915 s in seven parts is at
# most 141 s a part (183 at five, 153 at six), about 400 s on
# macos-latest. The other packages are split over
# RACE_REST_PARTS parts by their weights (RACE_WEIGHTS), heaviest first
# to the lightest part, and those with no weight by a hash of their path.
# They were four until rest-4 took 13.4 minutes on macOS in run
# 46314075305, six until rest-3 took 11.5 to 12.3 in four main runs
# (#2621), and seven until rest-5 took 13.6 and 13.0 minutes on
# macos-latest (main runs 50252123894 and 50255312386, #3174). rest-5's
# tests were 200 s of its 11-minute go test, its slowest package 48 s:
# a rest part's time is compiling and linking its race test binaries
# (the runner showed 0.1 GiB free), so the weights since #3174 are a
# package's estimated seconds on macos-latest with its build: 2 s a MB
# of Go source in its test binary's dependencies that fewer than a tenth
# of the rest packages share (compiled for it alone), 0.21 s a MB of all
# its dependencies (the link) and a third of its longest test time in
# main runs 50222639724, 50236691894, 50252123894 and 50255312386 (three
# test binaries run at once), fitted to those runs' rest-1 to rest-7
# step times (within a minute of each part's mean). Packages under 10 s
# are hashed. Eight parts plan 365 to 374 s each, tools/coverage (174 MB
# of dependencies) alone in rest-1, and about 7.5 minutes of go test at
# most, 9 minutes a job; seven would plan up to 8 minutes of go test,
# too near 12 at rest-5's 1.6 minutes of run-to-run spread.
set -eu

RACE_REST_PARTS=8
RACE_CLI_PARTS=2
RACE_REPO_PARTS=7
# vertexai's wasm tests, in two parts (#2621): on an M-series Mac under
# -race TestSpeechBatchRecognize took 75 s, TestDocumentAIBatchShards 45
# and TestRecognize 30; the three in one part ran 471 s on macos-latest
# (main run 47692260063, a 13.9-minute job with the package's compile).
VERTEXAI_WASM_1='TestSpeechBatchRecognize'
VERTEXAI_WASM_2='TestDocumentAIBatchShards|TestRecognize'
VERTEXAI_WASM_TESTS="^($VERTEXAI_WASM_1|$VERTEXAI_WASM_2)\$"
RACE_WEIGHTS='./tools/coverage 367
./internal/console 262
./internal/service/compute 104
./internal/marketplace 88
./internal/service/alloydb 88
./internal/service/sqladmin 84
./internal/iameval 81
./internal/bigtablefront 77
./internal/service/storage 74
./internal/adapter/run 73
./internal/remotecompute 72
./internal/netfwd 69
./internal/service/redisadmin 67
./internal/byoc/awsprov 58
./internal/localclient 51
./internal/bqiceberg 47
./internal/service/resourcemanager 46
./internal/ocr 45
./internal/modelgarden 43
./internal/gkelb 42
./internal/service/networksecurity 39
./internal/firestoreadmin 37
./internal/service/gke 37
./internal/service/managedkafka 37
./internal/service/storage/storagev2pb 36
./internal/spannerfront 34
./internal/service/certificatemanager 33
./internal/service/logging 33
./internal/callfront 32
./internal/service/storagejobs 32
./internal/vmimages 32
./internal/components 31
./internal/service/backupdr 31
./internal/service/datastream 31
./internal/service/vpcaccess 30
./internal/storageserver 30
./internal/byoc/azureprov 28
./internal/videodecode 28
./test/install 27
./internal/service/dataform 25
./internal/poolstats 24
./internal/service/kms 24
./internal/sparkproc 23
./test/tools/kindblock 22
./internal/service/networkservices 21
./internal/iamgate 20
./internal/pubsubfront 20
./tools/sampleimage 20
./internal/kafkaconnectimage 19
./test/sampleimage 19
./internal/osvscan 18
./internal/service/datamigration 16
./internal/service/monitoring 16
./tools/osvmirror 16
./internal/admin 15
./internal/cluster 15
./internal/archtest 13
./internal/service/dataproc 13
./internal/service/tasks 13
./internal/service/workflows 13
./third_party/aac-go 13
./tools/spannerlicences 13
./tools/surface 13
./internal/metadata 11
./internal/service/dns 11
./internal/service/scheduler 11
./internal/service/dataplex 10
./internal/service/filestore 10
./internal/service/privateca 10'
RACE_REPO_WEIGHTS='TestAuthProxiesAndConnectorsOptOutOfTelemetry 141
TestEveryPartThatBootsAVMLoadsTheVMImages 49
TestNoJobFetchesFromMavenCentralBeyondItsCache 45
TestCIStepsServicesListEachServiceOnce 31
TestTestImagesArePrebuiltAndLoaded 31
TestAlloyDBVersionsCoverTheTests 29
TestNothingAcceptsOracleInstantClientTerms 28
TestUnverifiedMarkersAreDated 27
TestDocsDoNotDenyVerifiedFeatures 26
TestNoFakeGCSServerReferences 25
TestCompatPartsFitTheirShardsTime 24
TestCompatPartsSplitEachShardOnce 22
TestWatchdogStopsAHungStep2620 22
TestFetchArtifactWaitsOutTheRateLimit 20
TestResultsTokenIsDroppedBeforeTests 18
TestNothingAcceptsTheAlloyDBOmniTerms 15
TestNothingAcceptsTheGatedModelLicences 15
TestRaceShardsRunEveryPackageOnce 15
TestCompatVMShardsSplitTheServedShard 13
TestImageBuildsReachTheCagesRelay 13
TestNoJobFetchesFromApacheBeyondItsCache 13
TestFetchURLGivesUpOnAStalledServer 12
TestOfficialClientsGoThroughLocalclient 12
TestEveryAlloyDBPartLoadsItsTestsVersions 11
TestFetchArtifactGivesUpOnAStalledBlob 11
TestSpannerEmulatorFetch 11
TestFetchArtifactGivesUpOnAStalledAPI 10
TestVetWarmGroupsCoverEveryDependencyOnce 10
TestBoundedEndsAStalledCommand 9
TestCIJobDurationsFailsWhenTheRateLimitOutlastsItsBound 9
TestBoundedRateLimitedReleaseViewIsNotNotFound 8
TestFetchArtifactThroughTheResultsService 8
TestONNXPackages 8
TestBoundedWaitsOutTheRateLimit 7
TestCLILicencesComplete 7
TestEveryHostListenerTakesItsPortFromTheRange 7
TestFetchArtifactGlobGetsEveryMatchWhileTheListMoves 7
TestOSVMirrorUploadWaitsOutTheRateLimit 7
TestCIJobDurationsWaitsOutTheRateLimit 6
TestEveryForwardAndPublishTakesItsPortFromTheRange 6
TestEveryHTTPListenerIsGuarded 6
TestFetchArtifactGlobGetsEveryMatchWhenAnOverwriteMovesRows 6
TestFetchArtifactWaitsForTheRateLimitReset 6
TestNightlyRangerPartsGetTheImage 6
TestNoLibraryListensOnAPortOfItsOwn 6
TestRaceWarmGroupsCoverEveryDependencyOnce 6
TestCompatTestsSkipWhereTheirEndpointsAreNotServed 5
TestFetchArtifactStopsAtSetupDeadline 5
TestNightlyPrebuildsAreCachedAndShared 5
TestArm64WorkflowRunsCheckUpAndACompatSubset 4
TestCompatShardsAreComplete 4
TestFetchArtifactRerequestsACrawlingRange 4
TestFetchURLGivesUpAtItsWholeBound 4
TestGhAPIIsPOSIX 4
TestNoticeNamesMPLModules 4
TestAlloyDBImagesFailLoudly 3
TestCompatBrowserTestsRunWhereTheirServicesAre 3
TestCompatCleanupsDoNotUseACancelledContext 3
TestCompatConnectorListenersReadInOnePlace 3
TestCompatGKEShardsSplitTheKubernetesEngineTests 3
TestCompatTerraformTestsTakeAContextPerCall 3
TestDataflowPartModulesMatchTheTests 3
TestDataflowPartModulesShell 3
TestDocsPinTheLatestRelease 3
TestEveryOnDemandGroupHasAnOfflineRun2696 3
TestFetchArtifactGlobFailsWhenAMatchFails 3
TestFunctionsWorkflowRunsTheGatedTests 3
TestBuildJobsCompileBesideTheEmbeddedJob 2
TestCIJobTrendFailsAJobOverTheLimitInEveryRun 2
TestCloudSQLMLImagesLoadSideBySide2620 2
TestDebianSourcesFetchesAndChecks 2
TestEveryAlloyDBWorkflowLoadsTheImages 2
TestLinuxBinariesNeverImportPurego 2
TestVerifyLocalInstanceNamesFit 2
TestVerifyLocalRefusesBeforeStarting 2'

list() {
  echo vertexai-wasm-1
  echo vertexai-wasm-2
  echo vertexai-rest
  echo embedding
  echo speech
  echo bigquery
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
  i=1
  while [ "$i" -le "$RACE_REPO_PARTS" ]; do
    echo "repo-$i"
    i=$((i + 1))
  done
}

# rest <n>: the packages of rest-<n>, as ./relative paths.
rest() {
  # Separate commands, so a go list failure fails the script (sh has no
  # pipefail) rather than leaving the wasm packages, cmd/cloudburrow
  # (the cli parts), test/repo (the repo parts) or internal/bigqueryfront
  # (the bigquery part) in a rest part.
  wasm=$(go list "$@" ./cmd/cloudburrow/ ./test/repo/ ./internal/bigqueryfront/)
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
    vertexai-wasm-1 | vertexai-wasm-2 | vertexai-rest) echo ./internal/service/vertexai/ ;;
    embedding) echo ./internal/embedding/ ;;
    speech) echo ./internal/speech/ ;;
    bigquery) echo ./internal/bigqueryfront/ ;;
    cli-*)
      n=${part#cli-}
      case "$n" in '' | *[!0-9]*) echo "race-shards.sh: unknown part $part" >&2; exit 2 ;; esac
      [ "$n" -ge 1 ] && [ "$n" -le "$RACE_CLI_PARTS" ] || { echo "race-shards.sh: unknown part $part" >&2; exit 2; }
      echo ./cmd/cloudburrow/
      ;;
    repo-*)
      n=${part#repo-}
      case "$n" in '' | *[!0-9]*) echo "race-shards.sh: unknown part $part" >&2; exit 2 ;; esac
      [ "$n" -ge 1 ] && [ "$n" -le "$RACE_REPO_PARTS" ] || { echo "race-shards.sh: unknown part $part" >&2; exit 2; }
      echo ./test/repo/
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

# repo_tests <n> <list>: the tests of test/repo (one a line in the file
# <list>, as -list prints them) that repo-<n> runs: those with a weight in
# RACE_REPO_WEIGHTS longest first, each to the lightest part, the others by
# a hash of their name.
repo_tests() {
  grep '^Test' "$2" | RACE_REPO_WEIGHTS=$RACE_REPO_WEIGHTS LC_ALL=C awk '
      BEGIN { n = split(ENVIRON["RACE_REPO_WEIGHTS"], l, "\n"); for (i = 1; i <= n; i++) { split(l[i], f, " "); w[f[1]] = f[2] } }
      { print (($1 in w) ? w[$1] : -1) "\t" $1 }' |
    LC_ALL=C sort -t "	" -k1,1nr -k2,2 |
    LC_ALL=C awk -F '\t' -v parts="$RACE_REPO_PARTS" -v part="$1" '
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

# deadline_timeout: the -test.timeout a test binary starting now gets,
# what is left to RACE_DEADLINE, at least 1 s.
deadline_timeout() {
  case "$RACE_DEADLINE" in '' | *[!0-9]*) echo "race-shards.sh: RACE_DEADLINE=$RACE_DEADLINE is not seconds since the epoch" >&2; exit 2 ;; esac
  s=$((RACE_DEADLINE - $(date +%s)))
  [ "$s" -ge 1 ] || s=1
  echo "${s}s"
}

cmd=${1:-}
case "$cmd" in
  list) list ;;
  exec)
    [ $# -ge 2 ] || { echo "usage: race-shards.sh exec <test-binary> <arg>..." >&2; exit 2; }
    shift
    # Both physical paths (pwd -P): macOS's temporary and home directories
    # are reached through symbolic links.
    pkg=$(pwd -P)
    pkg=${pkg#"${RACE_ROOT:-}"/}
    # The last -test.timeout is the one the binary takes: go test passes
    # its own -timeout's first.
    [ -z "${RACE_DEADLINE:-}" ] || set -- "$@" "-test.timeout=$(deadline_timeout)"
    [ -z "${RACE_PROGRESS:-}" ] || echo "start $pkg" >>"$RACE_PROGRESS"
    began=$(date +%s)
    rc=0
    "$@" || rc=$?
    [ -z "${RACE_PROGRESS:-}" ] || echo "end $pkg $rc $(($(date +%s) - began))" >>"$RACE_PROGRESS"
    exit "$rc"
    ;;
  cli-tests)
    [ $# -eq 3 ] || { echo "usage: race-shards.sh cli-tests <n> <list-file>" >&2; exit 2; }
    cli_tests "$2" "$3"
    ;;
  repo-tests)
    [ $# -eq 3 ] || { echo "usage: race-shards.sh repo-tests <n> <list-file>" >&2; exit 2; }
    repo_tests "$2" "$3"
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
    # On RACE_DEADLINE (#3256): each test binary through exec, above.
    # go test splits -exec's value into words itself, so the quotes
    # around the script's path are its, not the shell's.
    gx=""
    if [ -n "${RACE_DEADLINE:-}" ]; then
      deadline_timeout >/dev/null
      RACE_ROOT=$(pwd -P)
      export RACE_ROOT RACE_DEADLINE
      # shellcheck disable=SC2089
      gx="-exec=sh '$RACE_ROOT/scripts/race-shards.sh' exec"
    fi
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
          [ -z "${RACE_DEADLINE:-}" ] || exec sh "$RACE_ROOT/scripts/race-shards.sh" exec "$CLI_RACE_TEST" -test.timeout "$timeout" -test.run "$run"
          exec "$CLI_RACE_TEST" -test.timeout "$timeout" -test.run "$run"
        fi
        # shellcheck disable=SC2090
        exec go test -race ${gx:+"$gx"} -timeout "$timeout" -run "$run" ./cmd/cloudburrow/
        ;;
      repo-*)
        n=${part#repo-}
        tmp=$(mktemp)
        go test -race -list '.*' ./test/repo/ >"$tmp"
        run="^($(repo_tests "$n" "$tmp" | paste -sd'|' -))\$"
        [ "$run" != '^()$' ] || { echo "race-shards.sh: $part has no tests" >&2; exit 1; }
        echo "== $part: $(repo_tests "$n" "$tmp" | wc -l | tr -d ' ') of test/repo's $(grep -c '^Test' "$tmp") tests"
        rm -f "$tmp"
        # shellcheck disable=SC2090
        exec go test -race ${gx:+"$gx"} -timeout "$timeout" -run "$run" ./test/repo/
        ;;
      vertexai-wasm-1) set -- -p 1 -timeout "$wasm_timeout" -run "^($VERTEXAI_WASM_1)\$" ;;
      vertexai-wasm-2) set -- -p 1 -timeout "$wasm_timeout" -run "^($VERTEXAI_WASM_2)\$" ;;
      vertexai-rest) set -- -p 1 -timeout "$wasm_timeout" -skip "$VERTEXAI_WASM_TESTS" ;;
      embedding | speech) set -- -p 1 -timeout "$wasm_timeout" ;;
      *) set -- -timeout "$timeout" ;;
    esac
    # The package list is the part's, one word a package.
    # shellcheck disable=SC2086,SC2090
    exec go test -race ${gx:+"$gx"} "$@" $p
    ;;
  *) echo "usage: race-shards.sh list|pkgs|run|exec|cli-tests|repo-tests ..." >&2; exit 2 ;;
esac
