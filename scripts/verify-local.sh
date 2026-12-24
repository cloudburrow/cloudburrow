#!/usr/bin/env bash
# verify-local.sh: ci.yml's compat job, shard by shard, on this machine, with
# a dated, machine-readable result (#705). GitHub's macOS runners cannot run
# the cluster, so this is how macOS (Docker Desktop) is verified: `up
# --detach`, the environment from scripts/compat-env.sh, the compat suite,
# the acceptance tests and the restart probes, then stop and delete; with
# every compat shard run, the compat-coverage check that each compat test
# ran in one of them (#1568).
#
# What each shard starts and runs is read from scripts/compat-shards.sh, the
# file ci.yml's compat job sources, so the two cannot drift. It needs no CI
# variable: it makes its own instances, each named verify-<run>-<shard> (<run>
# is the run's start time in base 36, so every shard's name fits an
# instance name's 32 characters) at
# --port-base (default 41000, clear of a default instance's 9000-9090), in a
# state directory of its own, so a running instance is never touched.
#
# Usage: scripts/verify-local.sh [options]
#
# Options:
#   --shards A,B,...  the shards to run, in order; default every one:
#                     storage,served,gke,gkeupgrade,computevms,vpcvms,run,crossservice,scale,emulators,
#                     memorystore,sql,
#                     sqlreplicas,alloydb,alloydbmetrics,acceptance,iam,localai,localaispeech,alloydbai,bqforecast,mgtimesfm,mgtimesfm1,managedkafka,remotehosts
#                     (localai, localaispeech and alloydbai, #1985, #2287, need make build-onnx's CLI, which it builds
#                     unless --no-build, ONNXRUNTIME_LIB, and the pinned
#                     generation model at CLOUDBURROW_LOCALAI_MODEL:
#                     scripts/localai-models.sh <dir> fetches it)
#   --port-base N     the instances' port layout (default 41000)
#   --out DIR         where the result and logs go (default ./verify-local)
#   --no-build        use bin/cloudburrow as it is instead of `make build`
#   --no-sdk-suites   skip the Node.js and Python client suites
#   --no-browser      skip the console's headless-browser suite
#   --keep-images     keep the Docker images this run pulled or built
#   --names           print each shard's instance name and exit
#
# The result is <out>/<UTC time>-<os>-<arch>.json, with each suite's pass,
# fail and skip counts and the failed tests, and the logs beside it. Exit 0
# when nothing failed, 1 otherwise, 2 on a usage error.
#
# Cleanup, on any exit: only what this run made. Its instances are stopped
# and deleted (their kind clusters are cloudburrow-verify-*), its state
# directory removed, and, unless --keep-images, the Docker images that were
# not present when it started removed by ID, never by name and never
# forced. No global prune, and no other kind cluster or instance is touched.
#
# It refuses to run with cloud credentials in the environment, as the
# harness does. Requires bash, jq, go, kind, docker and make.
set -euo pipefail

usage() { sed -n '/^# Usage:/,/^# Cleanup/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//' >&2; }

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
# shellcheck source=scripts/compat-shards.sh
. scripts/compat-shards.sh
# compat.test, browser.test and the e2e and test/k8s binaries run through
# test/tools/gocage (go test -exec, #2389): behind its network-layer block
# on a Linux host with cgroup v2 and sudo -n, as ci.yml runs them; as they
# are elsewhere (macOS), with a line saying so.
if [ -z "${GOCAGE:-}" ]; then
  go build -o "$ROOT/bin/gocage" ./test/tools/gocage
  GOCAGE=$ROOT/bin/gocage
fi

shards=${COMPAT_SHARDS// /,} port_base=41000 out=verify-local
build=1 sdk=1 browser=1 keep_images="" names=""
while [ $# -gt 0 ]; do
  case "$1" in
    --shards) shards=${2:?--shards needs a list}; shift 2 ;;
    --shards=*) shards=${1#*=}; shift ;;
    --port-base) port_base=${2:?--port-base needs a port}; shift 2 ;;
    --port-base=*) port_base=${1#*=}; shift ;;
    --out) out=${2:?--out needs a directory}; shift 2 ;;
    --out=*) out=${1#*=}; shift ;;
    --no-build) build=""; shift ;;
    --no-sdk-suites) sdk=""; shift ;;
    --no-browser) browser=""; shift ;;
    --keep-images) keep_images=1; shift ;;
    --names) names=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "verify-local: unknown argument $1" >&2; usage; exit 2 ;;
  esac
done
case "$port_base" in
  ''|*[!0-9]*) echo "verify-local: --port-base must be a number" >&2; exit 2 ;;
esac
if [ "$port_base" -lt 1024 ] || [ "$port_base" -gt 64536 ]; then
  echo "verify-local: --port-base $port_base is outside 1024-64536 (its port range runs to base+999)" >&2; exit 2
fi
if [ "$port_base" -gt 8900 ] && [ "$port_base" -lt 9200 ]; then
  echo "verify-local: --port-base $port_base overlaps a default instance's 9000-9090 layout" >&2; exit 2
fi
IFS=', ' read -r -a SHARD_LIST <<< "$shards"
for s in "${SHARD_LIST[@]}"; do
  case " $COMPAT_SHARDS " in
    *" $s "*) ;;
    *) echo "verify-local: unknown shard $s (one of: $COMPAT_SHARDS)" >&2; exit 2 ;;
  esac
done

# Each shard's instance is verify-<run>-<shard>. <run> is this run's start,
# UTC seconds since 1970 in base 36: 6 characters until 2039, unique to the
# second as the date stamp it replaces was, and short enough that every
# shard's name fits an instance name's 32 characters (internal/config;
# verify-<yymmddHHMMSS>-localaispeech was 33, and up refused it).
base36() {
  local n=$1 digits=0123456789abcdefghijklmnopqrstuvwxyz s=""
  while [ "$n" -gt 0 ]; do s=${digits:n%36:1}$s; n=$((n / 36)); done
  printf '%s' "${s:-0}"
}
RUN_ID=$(base36 "$(date -u +%s)")
instance_name() { printf 'verify-%s-%s' "$RUN_ID" "$1"; }
for s in $COMPAT_SHARDS; do
  n=$(instance_name "$s")
  if [ "${#n}" -gt 32 ]; then
    echo "verify-local: shard $s's instance name $n is ${#n} characters; an instance name is at most 32" >&2; exit 2
  fi
done
if [ -n "$names" ]; then
  for s in "${SHARD_LIST[@]}"; do echo "$s $(instance_name "$s")"; done
  exit 0
fi

# The harness refuses these (test/compat/harness.go), and a run with them set
# could reach Google with a developer's own account; refuse before starting
# anything.
for v in GOOGLE_APPLICATION_CREDENTIALS GOOGLE_CLOUD_PROJECT GCLOUD_PROJECT GOOGLE_CREDENTIALS \
  GOOGLE_OAUTH_ACCESS_TOKEN CLOUDSDK_AUTH_ACCESS_TOKEN CLOUDSDK_AUTH_ACCESS_TOKEN_FILE \
  CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE CLOUDSDK_CORE_PROJECT; do
  if [ -n "${!v:-}" ]; then
    echo "verify-local: $v is set; unset it (the compat harness refuses cloud credentials in the environment)" >&2
    exit 2
  fi
done
# The localai shard (#1985) runs the onnx build with the pinned generation
# model; refuse before starting anything when either is missing.
case " ${SHARD_LIST[*]} " in
  *" localai "*|*" localaispeech "*|*" alloydbai "*)
    [ -n "${ONNXRUNTIME_LIB:-}" ] && [ -r "$ONNXRUNTIME_LIB" ] ||
      { echo "verify-local: the localai shard needs ONNXRUNTIME_LIB, the ONNX Runtime library (docs/embeddings.md)" >&2; exit 2; }
    [ -n "${CLOUDBURROW_LOCALAI_MODEL:-}" ] && [ -r "$CLOUDBURROW_LOCALAI_MODEL" ] ||
      { echo "verify-local: the localai shard needs CLOUDBURROW_LOCALAI_MODEL, the pinned generation model: run scripts/localai-models.sh <dir>" >&2; exit 2; }
    ;;
esac
for c in jq go kind docker make; do
  command -v "$c" >/dev/null || { echo "verify-local: $c is required" >&2; exit 2; }
done
docker info >/dev/null 2>&1 || { echo "verify-local: docker is not running" >&2; exit 2; }

mkdir -p "$out"
out=$(cd "$out" && pwd)
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
OS=$(go env GOOS) ARCH=$(go env GOARCH)
LOGS="$out/$STAMP-$OS-$ARCH"
RESULT="$LOGS.json"
mkdir -p "$LOGS"
WORK=$(mktemp -d "${TMPDIR:-/tmp}/cb-verify.XXXXXX")
STATE="$WORK/state"
mkdir -p "$STATE"
CLI="$ROOT/bin/cloudburrow"
CREATED=()   # instance names this run started
IMAGES_BEFORE="$WORK/images-before"
docker images -q --no-trunc | sort -u > "$IMAGES_BEFORE"

log() { echo "== verify-local: $*" >&2; }

# cleanup removes only what this run made; it runs on every exit.
cleanup() {
  local rc=$? n cluster id
  trap - EXIT INT TERM
  set +e
  for n in ${CREATED[@]+"${CREATED[@]}"}; do
    case "$n" in verify-*) ;; *) continue ;; esac
    if [ -e "$STATE/$n/up.json" ]; then
      "$CLI" stop --name "$n" --state-dir "$STATE" >/dev/null 2>&1
      pid=$(jq -r '.pid // empty' "$STATE/$n/up.json" 2>/dev/null)
      [ -z "$pid" ] || kill "$pid" 2>/dev/null
    fi
    "$CLI" delete --name "$n" --state-dir "$STATE" >/dev/null 2>&1
    cluster="cloudburrow-$n"
    if kind get clusters 2>/dev/null | grep -qx "$cluster"; then
      kind delete cluster --name "$cluster" >/dev/null 2>&1 || log "could not delete kind cluster $cluster"
    fi
  done
  # The remotehosts shard's stand-in hosts and fakes, by ID and PID.
  [ ! -d "$WORK/remotecompute" ] || scripts/remote-compute-shard.sh cleanup "$WORK/remotecompute" >/dev/null 2>&1
  if [ -z "$keep_images" ]; then
    docker images -q --no-trunc | sort -u | comm -13 "$IMAGES_BEFORE" - | while read -r id; do
      docker rmi "$id" >/dev/null 2>&1 || log "kept image $id (in use, or shared with a tag present before)"
    done
  fi
  rm -rf "$WORK"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [ -n "$build" ]; then
  log "make build"
  make build > "$LOGS/build.log" 2>&1 || { tail -n 20 "$LOGS/build.log" >&2; exit 1; }
  case " ${SHARD_LIST[*]} " in
    *" localai "*|*" localaispeech "*|*" alloydbai "*)
      log "make build-onnx"
      make build-onnx > "$LOGS/build-onnx.log" 2>&1 || { tail -n 20 "$LOGS/build-onnx.log" >&2; exit 1; } ;;
  esac
fi
[ -x "$CLI" ] || { echo "verify-local: no $CLI; run make build" >&2; exit 2; }
# AlloyDB's server images (#2302, #2310, #2311, #2315), built once for the
# run as ci.yml's alloydb-ext-images, alloydb-rdkit-1 to 3 and
# alloydb-images jobs build them (every stage: RDKit's libraries and each
# version's extensions, PostGIS and plv8 and rdkit images), before the
# first shard whose instance serves AlloyDB (sql, sqlreplicas and the
# alloydb* shards): each of those instances would otherwise build every
# version's images on its first server of that version (several minutes a
# version, and RDKit's libraries several more), past its tests' waits, and
# its delete removes what it built (#2152), so the next shard built them
# again.
# tools/alloydbimages leaves them unlabelled, so no instance's stop or
# delete removes them; the cleanup above does, unless --keep-images, as
# they were not present when the run started. A version already built is
# kept as it is.
alloydb_shards=""
for s in "${SHARD_LIST[@]}"; do
  if (compat_shard "$s" >/dev/null 2>&1 && case ",$SERVICES," in *,alloydb,*) true ;; *) false ;; esac); then
    alloydb_shards+=" $s"
  fi
done
if [ -n "$alloydb_shards" ]; then
  log "AlloyDB's server images, for$alloydb_shards (go run ./tools/alloydbimages)"
  go run ./tools/alloydbimages -stage all > "$LOGS/alloydb-images.log" 2>&1 ||
    { tail -n 20 "$LOGS/alloydb-images.log" >&2; echo "verify-local: AlloyDB's server images did not build; see $LOGS/alloydb-images.log" >&2; exit 1; }
fi
# shellcheck source=.github/scripts/retry-flaky.sh
. .github/scripts/retry-flaky.sh

# Results, as JSON lines in $WORK, one file per shard.
SUITES="" CHECKS=""
suite_json() {  # <name> <passed> <failed> <skipped> <failed tests, newline-separated> [note]
  jq -cn --arg name "$1" --argjson p "$2" --argjson f "$3" --argjson s "$4" --arg failed "$5" --arg note "${6:-}" \
    '{name: $name, passed: $p, failed: $f, skipped: $s,
      failed_tests: ($failed | split("\n") | map(select(. != "")))}
     + (if $note == "" then {} else {note: $note} end)' >> "$SUITES"
}
check() {  # <name> <pass|fail|skip> [detail]
  jq -cn --arg name "$1" --arg r "$2" --arg d "${3:-}" \
    '{name: $name, result: $r} + (if $d == "" then {} else {detail: $d} end)' >> "$CHECKS"
  [ "$2" != fail ] || log "check failed: $1${3:+: $3}"
}
# A go test -v log's top-level results; RETRIED lines name retries.
# With "strict", a skip is a failure, as CI's all_passed makes it for the
# acceptance tests and the browser suite: each skips on a missing variable
# or tool, and go test exits 0 on a skip.
go_suite() {  # <name> <log> [note] [strict]
  local p f s failed retried note=${3:-}
  p=$(grep -c '^--- PASS: ' "$2" || true)
  f=$(grep -c '^--- FAIL: ' "$2" || true)
  s=$(grep -c '^--- SKIP: ' "$2" || true)
  failed=$(grep '^--- FAIL: ' "$2" | awk '{print $3}' | sort -u || true)
  if [ "${4:-}" = strict ] && [ "$s" -gt 0 ]; then
    f=$((f + s))
    failed=$(printf '%s\n' "$failed"; grep '^--- SKIP: ' "$2" | awk '{print $3 " (skipped; CI requires a pass)"}')
    s=0
  fi
  retried=$(grep -h '^RETRIED:' "$2" | sed 's/RETRIED: //' | tr '\n' ' ' || true)
  [ -z "$retried" ] || note="${note:+$note; }retried once: $retried"
  # A package-level failure (a timeout or panic) names no test. A retried
  # run's first FAIL line is settled by settle_retries instead.
  if [ "$f" -eq 0 ] && [ -z "$retried" ] && grep -qE '^(FAIL[[:space:]]|panic: )' "$2"; then
    f=1 failed="(package-level failure: $(grep -E '^(FAIL[[:space:]]|panic: )' "$2" | head -1))"
  fi
  suite_json "$1" "$p" "$f" "$s" "$failed" "$note"
}
# A retried go test run's log: a test that failed and then passed on its
# retry counts as passed, as in CI.
settle_retries() {  # <log>
  local t
  grep '^--- FAIL: ' "$1" | awk '{print $3}' | sort -u > "$1.failed" || true
  while read -r t; do
    if grep -q -- "^--- PASS: $t (" "$1"; then
      sed -i.bak "/^--- FAIL: $t (/d" "$1" && rm -f "$1.bak"
    fi
  done < "$1.failed"
  rm -f "$1.failed"
}

run_shard() {
  local shard=$1 name dir="$LOGS/$1" t0 rc
  name=$(instance_name "$1")
  t0=$(date +%s)
  mkdir -p "$dir"
  SUITES="$WORK/$shard.suites" CHECKS="$WORK/$shard.checks"
  : > "$SUITES"; : > "$CHECKS"
  compat_shard "$shard"
  if [ "$shard" = remotehosts ]; then
    # As in CI: the stand-in tests, then the stand-in host this shard's
    # instance runs on, whose target compat_shard reads (#2259).
    log "$shard: the stand-in remote hosts and their tests"
    local HOSTS_ENV
    if ! HOSTS_ENV=$(scripts/remote-compute-shard.sh hosts "$WORK/remotecompute" "$STATE" "$name" "$dir/standin.log" 2> "$dir/standin.err"); then
      go_suite "stand-in tests" "$dir/standin.log" "" strict
      check "the stand-in remote hosts" fail "$(tail -n 3 "$dir/standin.err" | tr '\n' ' ')"
      shard_done "$shard" "$name" "$t0"
      return
    fi
    go_suite "stand-in tests" "$dir/standin.log" "" strict
    eval "$HOSTS_ENV"
    compat_shard "$shard"
  fi
  # The localai shard's instance is the onnx build (#1985), as in CI; the
  # functions this calls see this CLI too.
  local CLI=$CLI
  case "$shard" in localai|localaispeech|alloydbai) CLI="$ROOT/bin/cloudburrow-onnx" ;; esac
  # The hooks write where RUNNER_TEMP names; here, the shard's own directory.
  export RUNNER_TEMP="$WORK/$shard"
  mkdir -p "$RUNNER_TEMP"
  # --port-range: every port the instance chooses itself, its control
  # port and the other 0s below among them, comes from the block (#2376);
  # a thousand ports, for the resources a shard creates.
  local CB=(--name "$name" --state-dir "$STATE" ${FIXTURES[@]+"${FIXTURES[@]}"} --port-base "$port_base" --port-range "$port_base-$((port_base + 999))"
    --port-control 0 --port-storage 0 --port-pubsub 0 --port-run 0 --port-memorystore 0 --port-cloudsql-mysql 0 --port-cloudsql 0
    --services "$SERVICES" ${UP_FLAGS[@]+"${UP_FLAGS[@]}"})
  local RUNTIME="$STATE/$name/up.json" UPLOG="$STATE/$name/up.log" PID
  CREATED+=("$name")
  CLUSTER_HOST=""
  log "$shard: up --detach $name ($SERVICES) at --port-base $port_base"
  if ! "$CLI" up --detach --detach-timeout 15m "${CB[@]}" > "$dir/up.out" 2>&1; then
    check "up --detach" fail "$(tail -n 5 "$dir/up.out" | tr '\n' ' ')"
    cp "$UPLOG" "$dir/up.log" 2>/dev/null || true
    shard_done "$shard" "$name" "$t0"
    return
  fi
  check "up --detach" pass
  # How pods reach the CLI-hosted services: host.docker.internal on Docker
  # Desktop, the kind gateway through the CLI's relay on Docker Engine (#575).
  CLUSTER_HOST=$(grep -o 'pods reach .*' "$UPLOG" | head -1 || true)
  PID=$(jq -r .pid "$RUNTIME")
  "$CLI" up --detach "${CB[@]}" > "$dir/detach2.log" 2>&1 || true
  if grep -q 'already running' "$dir/detach2.log" && [ "$(jq -r .pid "$RUNTIME")" = "$PID" ]; then
    check "a second up --detach leaves the instance alone" pass
  else
    check "a second up --detach leaves the instance alone" fail
  fi
  if "$CLI" wait --timeout 1m "${CB[@]}" > "$dir/wait.log" 2>&1; then check wait pass; else check wait fail; fi
  if [ "$shard" = storage ]; then
    local seeded ready
    seeded=$(grep -n 'seeded .* from .*seed.json' "$UPLOG" | head -1 | cut -d: -f1 || true)
    ready=$(grep -n 'press Ctrl-C to stop' "$UPLOG" | head -1 | cut -d: -f1 || true)
    if [ -n "$seeded" ] && [ -n "$ready" ] && [ "$seeded" -lt "$ready" ]; then
      check "the seed file is applied before the ready line" pass
    else
      check "the seed file is applied before the ready line" fail
    fi
  fi
  if [ "$shard" = emulators ]; then
    # CI checks BigQuery's default port; here it moved with --port-base.
    "$CLI" status "${CB[@]}" > "$dir/status.log" 2>&1 || true
    if grep -q "^  bigquery  *127.0.0.1:$((port_base + 14))" "$dir/status.log"; then
      check "status names the BigQuery endpoint" pass
    else
      check "status names the BigQuery endpoint" fail
    fi
  fi

  if ! "$CLI" env "${CB[@]}" --format json > "$WORK/env.json" 2> "$dir/env.err"; then
    check "cloudburrow env" fail "$(tail -n 3 "$dir/env.err" | tr '\n' ' ')"
    shard_done "$shard" "$name" "$t0"
    return
  fi
  # Not --strict, unlike CI: a tool CI installs (the pinned gcloud, OpenTofu)
  # may be missing here, and its tests then skip; the variables left unset
  # are recorded.
  local COMPAT_ENV
  COMPAT_ENV=$(scripts/compat-env.sh --only "$TEST_VARS" --env-json "$WORK/env.json" --cli "$CLI" -- "${CB[@]}" 2> "$dir/compat-env.err" || true)
  eval "$COMPAT_ENV"
  # As in CI: the remotehosts shard's DOCKER_HOST and ingress.
  compat_remote_exports "$shard" "$WORK/env.json" 2>> "$dir/compat-env.err" || check "the remote instance's DOCKER_HOST and ingress" fail
  local unset_vars
  unset_vars=$(sed -n 's/^compat-env: not set, so the tests that need them skip: //p' "$dir/compat-env.err")
  [ -z "$unset_vars" ] || check "compat-env.sh sets every shard variable" skip "unset: $unset_vars"
  if [ -s "${CLOUDBURROW_TEST_KUBECONFIG:-}" ] && kind get clusters | grep -qx "${CLOUDBURROW_TEST_CLUSTER:-}"; then
    check "the instance's kubeconfig and kind cluster" pass
  else
    check "the instance's kubeconfig and kind cluster" fail
  fi

  if [ "$shard" = acceptance ]; then
    local ACCEPTANCE_ENV=() line
    while IFS= read -r line; do [ -z "$line" ] || ACCEPTANCE_ENV+=("$line"); done < <(
      scripts/compat-env.sh --plain --only STORAGE,PUBSUB,RUN,CREDENTIALS --env-json "$WORK/env.json" --cli "$CLI" -- "${CB[@]}")
    ACCEPTANCE_ENV+=(
      "CLOUDBURROW_TEST_STORAGE_INCLUSTER=$(grep -oE 'storage +host [^ ]+ +in-cluster [^ ]+' "$UPLOG" | head -1 | awk '{print $NF}' || true)"
      "CLOUDBURROW_TEST_INGRESS=$(jq -r '.CLOUDBURROW_INGRESS // empty | sub("^.*:"; "")' "$WORK/env.json")"
    )
    log "$shard: test/e2e and test/k8s"
    env "${ACCEPTANCE_ENV[@]}" go test -tags=e2e -exec "$GOCAGE" -count=1 -timeout 20m -v ./test/e2e/... > "$dir/e2e.log" 2>&1 || true
    go_suite e2e "$dir/e2e.log" "" strict
    env "${ACCEPTANCE_ENV[@]}" go test -tags=integration -exec "$GOCAGE" -count=1 -timeout 20m -v ./test/k8s/... > "$dir/k8s.log" 2>&1 || true
    go_suite k8s "$dir/k8s.log" "" strict
  else
    log "$shard: compat suite"
    # As in CI: Google's pinned Cloud SQL Auth Proxy for
    # TestCloudSQLAuthProxyBinary (#1421) in the sql shard; the test skips
    # without it.
    if [ "$shard" = sql ]; then
      CLOUDBURROW_TEST_CLOUD_SQL_PROXY=$(make -s cloud-sql-proxy 2> "$dir/cloud-sql-proxy.err" || true)
      export CLOUDBURROW_TEST_CLOUD_SQL_PROXY
    fi
    rc=0
    # CI's timeout: the emulators and sql shards pass 25m.
    # The iam shard runs only the enforcement tests (COMPAT_RUN, #1879).
    local select_run=()
    [ -n "$COMPAT_RUN" ] && select_run=(-run "$COMPAT_RUN")
    # The sql shard skips the replica tests, which sqlreplicas runs, and
    # the AlloyDB and Database Migration Service tests, which alloydb runs.
    [ -n "$COMPAT_SKIP" ] && select_run+=(-skip "$COMPAT_SKIP")
    go test -tags=compat -exec "$GOCAGE" -count=1 -timeout "$COMPAT_TIMEOUT" -v ${select_run[@]+"${select_run[@]}"} ./test/compat/... > "$dir/compat.log" 2>&1 || rc=$?
    if [ "$rc" -ne 0 ]; then
      retry_flaky "$dir/compat.log" go test -tags=compat -exec "$GOCAGE" -count=1 -timeout 10m -v ./test/compat/... > "$dir/retry.out" 2>&1 || true
      settle_retries "$dir/compat.log"
    fi
    go_suite compat "$dir/compat.log"
  fi
  # The remotehosts shard's DOCKER_HOST is the running up's socket, gone
  # after the stop below: the rest of the shard uses this machine's Docker.
  unset DOCKER_HOST

  if [ -n "$sdk" ] && { [ "$shard" = storage ] || [ "$shard" = emulators ]; }; then
    node_suite "$shard" "$dir" "${CB[*]}"
  fi
  if [ -n "$sdk" ] && [ "$shard" = storage ]; then
    log "$shard: Python suite"
    make compat-python CLOUDBURROW_ARGS="${CB[*]}" > "$dir/python.log" 2>&1 || true
    local pp pf ps
    pp=$(grep -cE ' PASSED( |$)' "$dir/python.log" || true)
    pf=$(grep -cE ' (FAILED|ERROR)( |$)' "$dir/python.log" || true)
    ps=$(grep -cE ' SKIPPED( |$)' "$dir/python.log" || true)
    if [ "$pp" -eq 0 ] && [ "$pf" -eq 0 ]; then pf=1; fi
    suite_json python "$pp" "$pf" "$ps" "$(grep -E ' (FAILED|ERROR)( |$)' "$dir/python.log" | awk '{print $1}' || true)" "$(python3 --version 2>&1)"
  fi
  if [ "$shard" = storage ]; then
    "$CLI" logs "${CB[@]}" --service pubsub --tail 20 > "$dir/logs.txt" 2>&1 || true
    if [ -s "$dir/logs.txt" ] && [ "$(wc -l < "$dir/logs.txt")" -le 20 ]; then
      check "logs --tail 20" pass
    else
      check "logs --tail 20" fail
    fi
    local fpid code=0
    "$CLI" logs "${CB[@]}" --service pubsub --follow > "$dir/follow.txt" 2>&1 &
    fpid=$!
    sleep 5
    kill -INT "$fpid" 2>/dev/null || true
    wait "$fpid" || code=$?
    if [ "$code" = 130 ]; then check "logs --follow exits 130 on SIGINT" pass; else check "logs --follow exits 130 on SIGINT" fail "exit $code"; fi
  fi

  if [ -n "$SETUP_TESTS" ]; then
    compat_setup_exports "$shard" "$RUNNER_TEMP"
    go test -tags=compat -exec "$GOCAGE" -count=1 -v -run "^($(echo "$SETUP_TESTS" | tr ' ' '|'))$" ./test/compat/ > "$dir/probe-setup.log" 2>&1 || true
    go_suite "restart probe setup" "$dir/probe-setup.log"
  fi

  "$CLI" stop "${CB[@]}" > "$dir/stop.log" 2>&1 || true
  if kill -0 "$PID" 2>/dev/null; then check "stop ends up" fail "pid $PID survived"; else check "stop ends up" pass; fi
  if [ "$shard" = storage ]; then
    if grep -q '"cloudburrow-hook-bucket"' "$RUNNER_TEMP/cb-shutdown-hook.json" 2>/dev/null; then
      check "the shutdown.d hook reaches storage before the cluster stops" pass
    else
      check "the shutdown.d hook reaches storage before the cluster stops" fail
    fi
  fi
  if [ ! -e "$RUNTIME" ]; then check "stop removes the runtime file" pass; else check "stop removes the runtime file" fail; fi

  if [ -n "$PROBE_TESTS" ]; then
    local PROBE_RUN expect
    PROBE_RUN="^($(echo "$PROBE_TESTS" | tr ' ' '|'))$"
    : > "$dir/restart.log"
    for expect in present absent; do
      local mode=()
      [ "$expect" = present ] || mode=(--mode ephemeral)
      log "$shard: restart probes, $expect"
      if ! "$CLI" up --detach --detach-timeout 15m "${CB[@]}" ${mode[@]+"${mode[@]}"} > "$dir/up-$expect.out" 2>&1; then
        check "up --detach for the $expect probes" fail "$(tail -n 5 "$dir/up-$expect.out" | tr '\n' ' ')"
        continue
      fi
      "$CLI" env "${CB[@]}" ${mode[@]+"${mode[@]}"} --format json > "$WORK/env-restart.json"
      local PENV=() line
      while IFS= read -r line; do [ -z "$line" ] || PENV+=("$line"); done < <(
        scripts/compat-env.sh --plain --only "$PROBE_VARS" --env-json "$WORK/env-restart.json" --cli "$CLI" -- "${CB[@]}"
        compat_probe_expect "$expect" "$RUNNER_TEMP")
      # The restarted instance's endpoints only: the suite's ($TEST_VARS,
      # exported above) name the ports before the restart, and the harness
      # refuses a run whose CLI and endpoints disagree (#927). The
      # fixtures' *_PROBE paths stay.
      probe_vars() {
        local v
        for v in ${TEST_VARS//,/ }; do unset "CLOUDBURROW_TEST_$v"; done
        for line in "${PENV[@]}"; do export "${line?}"; done
      }
      ( probe_vars; go test -tags=compat -exec "$GOCAGE" -count=1 -v -run "$PROBE_RUN" ./test/compat/ ) > "$dir/probe-$expect.log" 2>&1 || true
      if grep -q -- '^--- FAIL: ' "$dir/probe-$expect.log"; then
        # A subshell, not env(1): retry_flaky is a shell function.
        (
          probe_vars
          retry_flaky "$dir/probe-$expect.log" go test -tags=compat -exec "$GOCAGE" -count=1 -v ./test/compat/ > "$dir/probe-$expect.retry" 2>&1
        ) || true
        settle_retries "$dir/probe-$expect.log"
      fi
      go_suite "restart probes ($expect)" "$dir/probe-$expect.log"
      "$CLI" stop "${CB[@]}" ${mode[@]+"${mode[@]}"} >> "$dir/stop.log" 2>&1 || true
    done
  fi

  if [ -n "$browser" ]; then
    case " $COMPAT_BROWSER_SHARDS " in
      *" $shard "*) browser_suite "$shard" "$dir" "${CB[@]}" ;;
    esac
  fi
  cp "$UPLOG" "$dir/up.log" 2>/dev/null || true
  shard_done "$shard" "$name" "$t0"
  unset DOCKER_HOST
  [ "$shard" != remotehosts ] || scripts/remote-compute-shard.sh cleanup "$WORK/remotecompute" >/dev/null 2>&1 || true
}

node_suite() {  # <shard> <dir> <flags>
  local shard=$1 dir=$2 args=$3 np nf ns
  if ! command -v node >/dev/null || ! command -v npm >/dev/null; then
    suite_json node 0 0 0 "" "not run: no node or npm"
    return
  fi
  log "$shard: Node.js suite"
  if [ "$shard" = emulators ]; then
    NO_COLOR=1 make compat-node CLOUDBURROW_ARGS="$args" COMPAT_NODE_TESTS="firestore.test.mjs examples.test.mjs" \
      COMPAT_NODE_FLAGS=--test-name-pattern=Firestore > "$dir/node.log" 2>&1 || true
  else
    NO_COLOR=1 make compat-node CLOUDBURROW_ARGS="$args" COMPAT_NODE_FLAGS=--test-skip-pattern=Firestore > "$dir/node.log" 2>&1 || true
  fi
  np=$(sed -n 's/^ℹ pass //p' "$dir/node.log" | tail -1)
  nf=$(sed -n 's/^ℹ fail //p' "$dir/node.log" | tail -1)
  ns=$(sed -n 's/^ℹ skipped //p' "$dir/node.log" | tail -1)
  # No summary means the suite never ran: a failure.
  suite_json node "${np:-0}" "${nf:-1}" "${ns:-0}" "$(grep '^✖ ' "$dir/node.log" | sed 's/^✖ //; s/ ([0-9.]*ms)$//' | sort -u || true)" "$(node --version)"
}

browser_suite() {  # <shard> <dir> <flags...>
  local shard=$1 dir=$2; shift 2
  local chrome="" select=() pick
  # As in CI: each shard's -run and -skip patterns, from
  # compat_browser_select (scripts/compat-shards.sh).
  compat_browser_select "$shard"
  # BROWSER_OWN_INSTANCE's tests start an instance of their own, after.
  select=(-skip "$BROWSER_SKIP${BROWSER_OWN_INSTANCE:+|$BROWSER_OWN_INSTANCE}"); [ -z "$BROWSER_RUN" ] || select+=(-run "$BROWSER_RUN")
  for c in "${CLOUDBURROW_TEST_CHROME:-}" "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
    "$(command -v google-chrome || true)" "$(command -v google-chrome-stable || true)" "$(command -v chromium || true)"; do
    if [ -n "$c" ] && [ -x "$c" ]; then chrome=$c; break; fi
  done
  if [ -z "$chrome" ]; then
    suite_json browser 0 0 0 "" "not run: no Chrome found (set CLOUDBURROW_TEST_CHROME)"
    return
  fi
  log "$shard: console in headless Chrome"
  if ! "$CLI" up --detach --detach-timeout 15m "$@" > "$dir/up-browser.out" 2>&1; then
    check "up --detach for the browser suite" fail "$(grep -E '^ *cloudburrow: ' "$dir/up-browser.out" | sed 's/^ *//' | head -2 | tr '\n' ' ')"
    return
  fi
  local BROWSER_ENV BROWSER_VARS=CONSOLE,CONTROL,ADMIN_TOKEN,CLUSTER,CREDENTIALS
  # As in CI: the emulators shard's tests also read back through the
  # Datastore, Firestore and Bigtable emulators (#895, #1198).
  # And Cloud KMS, whose key the Create a Firestore database page chooses
  # (#1881).
  if [ "$shard" = emulators ]; then BROWSER_VARS+=,DATASTORE,FIRESTORE,BIGTABLE,SPANNER,KMS,DATATRANSFER,ANALYTICSHUB,BIGQUERY; fi
  # The memorystore shard's read back through the Memorystore admin API.
  if [ "$shard" = memorystore ]; then BROWSER_VARS+=,MEMORYSTORE_ADMIN,MEMORYSTORE_PROJECT; fi
  # The Logs Explorer reads entries written through the Logging API (#1410).
  if [ "$shard" = storage ]; then BROWSER_VARS+=,LOGGING,STORAGE,PUBSUB,TASKS,SCHEDULER,RESOURCEMANAGER,SERVICEUSAGE,APIKEYS,STORAGE_BATCH,STORAGE_INSIGHTS,STORAGE_TRANSFER,KUBECONFIG,MONITORING; fi
  # The run shard's read back through Cloud Run, Cloud KMS, Secret Manager,
  # Cloud Logging and BigQuery's official clients, and enable the Container
  # Scanning API through its Service Usage, RUN_SERVICEUSAGE (#1912),
  # Cloud Storage, for the Document AI and Speech batch pages' output, Cloud
  # Monitoring's Cloud Run metrics, and the kubeconfig that port-forwards the
  # gateway a service's URL is reached through (#2049).
  if [ "$shard" = run ] || [ "$shard" = crossservice ]; then BROWSER_VARS+=,RUN,KMS,SECRETS,LOGGING,BIGQUERY,BIGQUERY_PROJECT,RUN_SERVICEUSAGE,WORKFLOWS,STORAGE,MONITORING,KUBECONFIG,RUN_FIRESTORE,RUN_DATASTORE,DATAFORM; fi
  # The sql shard's read back through the Cloud SQL Admin API, the Backup
  # and DR Service and Secret Manager, which holds Run SQL's password, and
  # the Compute Engine API for Backup and DR's VM and disk pages, and Cloud
  # Storage, which AlloyDB's Export writes to (#2191), and Cloud KMS, whose
  # key Database Migration Service's AlloyDB destination uses (#2257).
  if [ "$shard" = sql ]; then BROWSER_VARS+=,SQLADMIN,BACKUPDR,SECRETS,COMPUTE,STORAGE,ALLOYDB,KMS; fi
  # The served shard's: the Kubernetes Engine API and the kubeconfig (#1913).
  # And the Compute Engine API, through which the managed instance
  # groups' configuration and target pools tests (#2319) read back what
  # the pages made: without it they would skip, which fails the part.
  if [ "$shard" = served ]; then BROWSER_VARS+=,GKE,KUBECONFIG,TRACE,LOGGING,COMPUTE; fi
  # The vpcvms shard's: the Compute Engine API, which the load balancer,
  # router and IPv6 pages' fixtures and read-backs go through (Landing 168).
  if [ "$shard" = vpcvms ]; then BROWSER_VARS+=,COMPUTE; fi
  # The localai shard's: the Embeddings page's Cloud Storage objects (#1985).
  if [ "$shard" = localai ]; then BROWSER_VARS+=,STORAGE,LOCALAI,EMBEDDINGS; fi
  # The remotehosts shard's: the kubeconfig TestRemoteComputeConsoleGPUs2209
  # advertises a GPU on the compute host's node with (#2209 round 8).
  if [ "$shard" = remotehosts ]; then BROWSER_VARS+=,KUBECONFIG; fi
  BROWSER_ENV=$(scripts/compat-env.sh --only "$BROWSER_VARS" --cli "$CLI" -- "$@" 2>/dev/null)
  (
    eval "$BROWSER_ENV"
    # As in CI: 30m in run, crossservice, storage (#2080), sql (AlloyDB's clusters,
    # #2191) and vpcvms (Landing 168's Compute Engine and VPC pages), 20m in
    # served, 10m elsewhere.
    local timeout=10m
    case "$shard" in served) timeout=20m ;; run|crossservice|storage|sql|vpcvms) timeout=30m ;; esac
    # As in CI: what the restarted instance needs before its tests (#1985).
    compat_browser_prepare "$shard" 2>> "$dir/browser-prepare.err" || true
    export CLOUDBURROW_TEST_CHROME="$chrome" CLOUDBURROW_TEST_SCREENSHOTS="$dir/browser-screenshots"
    go test -tags=browser -exec "$GOCAGE" -count=1 -timeout "$timeout" -v "${select[@]}" ./test/browser/ > "$dir/browser.log" 2>&1 || true
    # As in CI: the remotehosts shard's walk-through, on its own
    # instance and stand-ins (#2259), its results with the suite's: each of
    # its phases (BROWSER_OWN_INSTANCE's tests) on an instance of its own.
    if [ "$shard" = remotehosts ] && [ -n "$BROWSER_OWN_INSTANCE" ]; then
      for walk in $(go test -tags=browser -list "$BROWSER_OWN_INSTANCE" ./test/browser/ | grep '^Test'); do
        scripts/remote-compute-shard.sh walkthrough "$WORK/remotecompute" "$CLI" "$dir/walk.log" "$walk" > /dev/null 2>> "$dir/browser-prepare.err" || true
        cat "$dir/walk.log" >> "$dir/browser.log" 2>/dev/null || true
      done
    fi
  )
  go_suite browser "$dir/browser.log" "$("$chrome" --version 2>/dev/null || echo chrome)" strict
  # As in CI: every test of this shard's selection must have passed, so one
  # that never ran (a panic, a timeout) is a failure too.
  for pick in $(go test -tags=browser -list '.*' ./test/browser/ | grep '^Test' | grep -E "${BROWSER_RUN:-^Test}" | grep -vE "$BROWSER_SKIP"); do
    grep -q -- "^--- [A-Z]*: $pick (" "$dir/browser.log" || check "browser test $pick ran" fail "no result"
  done
  "$CLI" stop "$@" >> "$dir/stop.log" 2>&1 || true
}

# shard_done writes the shard's result and deletes its instance.
shard_done() {  # <shard> <name> <t0>
  local shard=$1 name=$2 t0=$3
  "$CLI" stop --name "$name" --state-dir "$STATE" >/dev/null 2>&1 || true
  "$CLI" delete --name "$name" --state-dir "$STATE" > "$LOGS/$shard/delete.log" 2>&1 || true
  if kind get clusters 2>/dev/null | grep -qx "cloudburrow-$name"; then
    kind delete cluster --name "cloudburrow-$name" >/dev/null 2>&1 || true
  fi
  rm -rf "${STATE:?}/$name"
  jq -n --arg shard "$shard" --arg name "$name" --arg services "$SERVICES" --arg host "$CLUSTER_HOST" \
    --argjson secs "$(( $(date +%s) - t0 ))" \
    --slurpfile suites "$SUITES" --slurpfile checks "$CHECKS" \
    '{shard: $shard, instance: $name, services: ($services | split(",")), cluster_host: $host, duration_seconds: $secs,
      suites: $suites, checks: $checks}
     | .passed = ([.suites[].passed] | add // 0)
     | .failed = ([.suites[].failed] | add // 0) + ([.checks[] | select(.result == "fail")] | length)
     | .skipped = ([.suites[].skipped] | add // 0)
     | .failed_tests = ([.suites[] | .name as $s | .failed_tests[] | "\($s): \(.)"] + [.checks[] | select(.result == "fail") | "check: \(.name)"])
     | .result = (if .failed == 0 then "pass" else "fail" end)' > "$WORK/$shard.json"
  log "$shard: $(jq -r '"\(.result): \(.passed) passed, \(.failed) failed, \(.skipped) skipped in \(.duration_seconds)s"' "$WORK/$shard.json")"
  # Unset the shard's CLOUDBURROW_TEST_* so the next shard starts clean.
  local v
  for v in $(env | sed -n 's/^\(CLOUDBURROW_TEST_[A-Z0-9_]*\)=.*/\1/p'); do unset "$v"; done
}

tool_version() { command -v "$1" >/dev/null 2>&1 && "$@" 2>/dev/null | head -1 || echo ""; }
# shellcheck disable=SC1091
os_version() {
  if [ "$OS" = darwin ]; then echo "macOS $(sw_vers -productVersion) ($(sw_vers -buildVersion))"
  elif [ -r /etc/os-release ]; then (. /etc/os-release && echo "${PRETTY_NAME:-linux}")
  else uname -sr; fi
}

T0=$(date +%s)
for s in "${SHARD_LIST[@]}"; do
  run_shard "$s"
done

# ci.yml's compat-coverage job: with every compat shard run, each compat
# test passed or failed in one of them, but for the never-run list, read
# from ci.yml so the two cannot drift, and the nightly spark shard's.
compat_coverage() {
  local s never none
  for s in storage served gke gkeupgrade computevms vpcvms run crossservice scale emulators memorystore sql sqlreplicas alloydb alloydbmetrics iam localai localaispeech alloydbai bqforecast mgtimesfm mgtimesfm1 managedkafka remotehosts; do
    case " ${SHARD_LIST[*]} " in *" $s "*) ;; *) return 0 ;; esac
  done
  SUITES="$WORK/coverage.suites" CHECKS="$WORK/coverage.checks"
  : > "$SUITES"; : > "$CHECKS"
  never=$(sed -n "s/^ *never='\(.*\)'\$/\1/p" .github/workflows/ci.yml)
  go test -tags=compat -list '.*' ./test/compat/ | grep '^Test' | sort > "$WORK/all.txt"
  # A shard without restart probes has no probe-*.log, and cat's exit 1
  # for the unmatched glob would end the script under set -e.
  for s in storage served gke gkeupgrade computevms vpcvms run crossservice scale emulators memorystore sql sqlreplicas alloydb alloydbmetrics iam localai localaispeech alloydbai bqforecast mgtimesfm mgtimesfm1 managedkafka remotehosts; do
    cat "$LOGS/$s"/compat.log "$LOGS/$s"/probe-*.log 2>/dev/null || true
  done | grep -oE -- '^--- (PASS|FAIL): Test[A-Za-z0-9_]+' | awk '{print $3}' | sort -u > "$WORK/ran.txt"
  # And the nightly spark and dataflow shards' (COMPAT_NIGHTLY_TESTS), which
  # ci.yml's job leaves to nightly-sql-ephemeral.yml the same way (#2245).
  none=$(comm -23 "$WORK/all.txt" "$WORK/ran.txt" | grep -vE "${never:-^$}" | grep -vE "$COMPAT_NIGHTLY_TESTS" || true)
  printf '%s\n' "$none" > "$LOGS/ran-in-no-shard.txt"
  if [ -z "$never" ]; then
    check "every compat test ran in a shard" fail "no never= list in ci.yml"
  elif [ -n "$none" ]; then
    check "every compat test ran in a shard" fail "$(echo "$none" | paste -sd' ' -)"
  else
    check "every compat test ran in a shard" pass
  fi

  jq -n --slurpfile checks "$CHECKS" \
    '{shard: "compat-coverage", instance: "", services: [], cluster_host: "", duration_seconds: 0, suites: [], checks: $checks,
      passed: 0, skipped: 0, failed: ([$checks[] | select(.result == "fail")] | length),
      failed_tests: [$checks[] | select(.result == "fail") | "check: \(.name)"]}
     | .result = (if .failed == 0 then "pass" else "fail" end)' > "$WORK/compat-coverage.json"
  log "compat-coverage: $(jq -r .result "$WORK/compat-coverage.json")"
  SHARD_RESULTS+=(compat-coverage)
}
SHARD_RESULTS=("${SHARD_LIST[@]}")
compat_coverage

DOCKER_JSON=$(docker info --format '{{json .}}' | jq -c '{operating_system: .OperatingSystem, server_version: .ServerVersion,
  architecture: .Architecture, kernel: .KernelVersion, cpus: .NCPU, memory_bytes: .MemTotal}')
jq -n --arg date "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --arg os "$OS" --arg arch "$ARCH" --arg osv "$(os_version)" \
  --argjson docker "$DOCKER_JSON" \
  --arg cli "$("$CLI" version)" --arg cliv "$("$CLI" version -short)" \
  --arg commit "$(git rev-parse HEAD 2>/dev/null || echo unknown)" \
  --arg dirty "$(git status --porcelain --untracked-files=no 2>/dev/null | head -1)" \
  --argjson port_base "$port_base" --argjson secs "$(( $(date +%s) - T0 ))" \
  --arg go "$(go version)" --arg kind "$(tool_version kind version)" --arg kubectl "$(tool_version kubectl version --client)" \
  --arg node "$(tool_version node --version)" --arg python "$(tool_version python3 --version)" \
  --arg terraform "$(tool_version terraform version)" --arg tofu "$(tool_version tofu version)" \
  --arg gcloud "$(tool_version gcloud version)" \
  --slurpfile shards <(for s in "${SHARD_RESULTS[@]}"; do cat "$WORK/$s.json"; done) \
  '{schema: 1, date: $date, host: {os: $os, arch: $arch, os_version: $osv}, docker: $docker,
    cli: {version: $cliv, detail: $cli, git_commit: $commit, tracked_changes: ($dirty != "")},
    tools: {go: $go, kind: $kind, kubectl: $kubectl, node: $node, python: $python, terraform: $terraform, tofu: $tofu, gcloud: $gcloud},
    port_base: $port_base, duration_seconds: $secs, shards: $shards}
   | .passed = ([.shards[].passed] | add // 0)
   | .failed = ([.shards[].failed] | add // 0)
   | .skipped = ([.shards[].skipped] | add // 0)
   | .failed_tests = [.shards[] | .shard as $s | .failed_tests[] | "\($s)/\(.)"]
   | .result = (if .failed == 0 then "pass" else "fail" end)' > "$RESULT"
log "result: $RESULT"
jq -r '"\(.result): \(.passed) passed, \(.failed) failed, \(.skipped) skipped", (.failed_tests[] | "  failed: \(.)")' "$RESULT" >&2
[ "$(jq -r .result "$RESULT")" = pass ]
