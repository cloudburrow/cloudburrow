#!/usr/bin/env bash
# remote-compute-shard.sh: the remotehosts shard's stand-in hosts and the
# tests that need them (#2209, #2259), for ci.yml's compat job and
# scripts/verify-local.sh alike. Every host is the Docker-in-Docker sshd
# stand-in scripts/remote-compute-standin.sh starts, on 127.0.0.1 only;
# the clouds are test/tools/byocfakes's local fakes. Nothing leaves the
# machine and nothing signs in to a cloud.
#
# Usage:
#   remote-compute-shard.sh hosts <dir> <state-dir> <instance> <log>
#       The stand-in tests of internal/remotecompute and cmd/cloudburrow
#       against two stand-ins that accept one bootstrap key, with the
#       pinned busybox image (CLOUDBURROW_TEST_REMOTE_IMAGE), into <log>:
#       every one of them must pass. Then the stand-in <instance> runs on,
#       its own key already authorized, and its variables printed for eval
#       (CLOUDBURROW_TEST_REMOTE_HOST, the `up --compute` target;
#       CLOUDBURROW_TEST_REMOTE_STANDIN; CLOUDBURROW_TEST_REMOTE_COMPUTE).
#   remote-compute-shard.sh standin-tests <dir> <log>
#       The first half of hosts alone: the stand-in tests, into <log>.
#       With REMOTECOMPUTE_TEST and CLOUDBURROW_CMD_TEST naming the two
#       packages' compiled test binaries (go test -c; ci.yml's
#       remotehosts-binaries job, #2309) hosts and standin-tests run those,
#       as go test runs them, rather than build them with go test.
#   remote-compute-shard.sh instance-host <dir> <state-dir> <instance>
#       The second half of hosts alone: the stand-in <instance> runs on, its
#       variables printed for eval. ci.yml runs the two halves in parts of
#       their own (docs/ci.md, "No job over 15 minutes"): the stand-in
#       tests took about 11 minutes when the part built them (#2309).
#       With REMOTEHOST_INTERNAL=1 that stand-in has no route off the
#       machine (scripts/remote-compute-standin.sh, #2641): what the
#       instance runs must be prefetched (`cloudburrow prefetch --compute`).
#   remote-compute-shard.sh docker-socket <dir> <port>
#       The Docker socket of the stand-in on <port>, forwarded to a Unix
#       socket here by an ssh of its own with the stand-in's bootstrap key,
#       which it prints as a DOCKER_HOST (unix://...). For the harness's
#       egress block round the instance's kind nodes on that host
#       (scripts/kind-egress-block.sh, #2641), which starts before up and
#       is checked after the instance has stopped, so it cannot use the
#       socket up's own connection forwards. The ssh ends with cleanup.
#   remote-compute-shard.sh walkthrough <dir> <cli> <log> [<test>]
#       <test>, TestByocFirstRunWalkThrough unless given (or one of its
#       phases, TestByocWalkThrough*; with BROWSER_TEST naming the browser
#       package's compiled test binary it runs that, not go test): two more stand-ins (the AWS and the
#       Azure VM), byocfakes, an instance of its own on this machine's
#       Docker started with CLOUDBURROW_BYOC_FAKES, and the browser test,
#       into <log>; it must pass. The instance is stopped and deleted after.
#       A failed run keeps, in <log>'s directory under
#       walkthrough-artifacts/: byocfakes's log, the instance's up log and
#       its state directory's logs, its cluster's pods, Cloud Run services
#       and events, and the page's network log, HTML and
#       screenshot (CLOUDBURROW_TEST_BYOC_ARTIFACTS).
#       The browser suite's variables (CLOUDBURROW_TEST_CHROME and the
#       rest) come from the caller's environment. The test's output goes to
#       stdout too, as it runs, so a job cancelled mid-phase still shows
#       how far it got; WALK_TIMEOUT is its go test -timeout (120m unless
#       given), BYOCFAKES a prebuilt byocfakes (built here unless given).
#   remote-compute-shard.sh cleanup <dir>
#       Removes every stand-in this script started, by container ID (and
#       an internal stand-in's network, by name), and ends byocfakes and
#       docker-socket's ssh by their PIDs. Images are left to the caller, which
#       removes the ones it did not have before by ID.
#
# Ports 23022 to 23026 (the stand-ins' sshd) and 23200 (the walk-through
# instance's --port-base) on 127.0.0.1.
set -euo pipefail
# The stand-ins, fakes and the walk-through's instance are this machine's
# Docker's, whatever instance the caller's DOCKER_HOST names.
unset DOCKER_HOST DOCKER_CONTEXT

root=$(cd "$(dirname "$0")/.." && pwd)
cmd=${1:?usage: remote-compute-shard.sh hosts|standin-tests|instance-host|docker-socket|walkthrough|cleanup <dir> ...}
dir=${2:?usage: remote-compute-shard.sh $cmd <dir> ...}
mkdir -p "$dir"
dir=$(cd "$dir" && pwd)

# The image the stand-in tests run on the hosts: sh, nc, httpd, true and
# rm, and no VOLUME of its own (hostmount_standin_test.go counts the
# model container's mounts): busybox, pinned by its multi-platform index
# digest (dependencies.json components.realTools.busybox).
image="busybox:$(jq -er '.components.realTools.busybox.version' "$root/dependencies.json")@$(jq -er '.components.realTools.busybox.digest' "$root/dependencies.json")"

# The file the started stand-ins' containers are recorded in, for
# remove_standins: the walk-through's are its own, removed when it ends, so
# a part can run its phases one after another.
containers=$dir/containers

# standin <port> <key dir> [<state-dir> <instance>]: starts one, records its
# containers (and an internal one's network) for cleanup, and prints its
# variables.
standin() {
  local out
  out=$("$root/scripts/remote-compute-standin.sh" "$2" "$1" ${3:+"$3"} ${4:+"$4"})
  sed -n 's/^# container \([0-9a-f]*\), image .*/\1/p' <<< "$out" >> "$containers"
  sed -n 's/^# network \(.*\)/\1/p' <<< "$out" >> "$containers.networks"
  printf '%s\n' "$out"
}

# all_passed <log> <tags> <pattern> <package> [<test binary>]: every test
# of the package that the pattern selects passed (go test exits 0 on a
# skip), listed by the package's compiled test binary when one is given.
# A list that fails or selects no test fails.
all_passed() {
  local log=$1 tags=$2 pattern=$3 pkg=$4 bin=${5:-} list t bad=
  if [ -n "$bin" ]; then
    list=$(cd "$root/$pkg" && "$bin" -test.list "$pattern" | grep '^Test') ||
      { echo "$bin -test.list '$pattern' listed no tests" >&2; return 1; }
  else
    list=$(cd "$root" && go test ${tags:+-tags="$tags"} -list "$pattern" "$pkg" | grep '^Test') ||
      { echo "go test -list '$pattern' $pkg listed no tests" >&2; return 1; }
  fi
  for t in $list; do
    grep -q -- "^--- PASS: $t (" "$log" ||
      { echo "$t did not pass: $(grep -- "^--- [A-Z]*: $t (" "$log" || echo 'no result')" >&2; bad=1; }
  done
  [ -z "$bad" ]
}

remove_standins() {
  local id
  if [ -s "$containers" ]; then
    while read -r id; do
      [ -n "$id" ] && docker rm -f -v "$id" >/dev/null 2>&1 || true
    done < "$containers"
    : > "$containers"
  fi
  if [ -s "$containers.networks" ]; then
    while read -r id; do
      [ -n "$id" ] && docker network rm "$id" >/dev/null 2>&1 || true
    done < "$containers.networks"
    : > "$containers.networks"
  fi
}

# stop_sockets: ends each docker-socket ssh by its PID.
stop_sockets() {
  local pid
  [ -s "$dir/socket-pids" ] || return 0
  while read -r pid; do
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  done < "$dir/socket-pids"
  : > "$dir/socket-pids"
}

# pkg_test <binary or empty> <package> <timeout> <pattern>: the package's
# tests that the pattern selects, -v, from its compiled test binary when
# one is given (in the package's directory, as go test runs it), else
# built and run by go test.
pkg_test() {
  local bin=$1 pkg=$2 timeout=$3 pattern=$4
  if [ -n "$bin" ]; then
    (cd "$root/$pkg" && "$bin" -test.count=1 -test.timeout "$timeout" -test.v -test.run "$pattern")
  else
    (cd "$root" && go test -count=1 -timeout "$timeout" -v -run "$pattern" "$pkg")
  fi
}

# standin_tests <log>: the stand-in tests against two stand-ins, every one
# of which must pass; the stand-ins are removed after. Each phase's
# seconds go to stderr, so a run shows where the step's time went.
standin_tests() {
  local log=$1 a b rc=0 rbin=${REMOTECOMPUTE_TEST:-} cbin=${CLOUDBURROW_CMD_TEST:-} t0=$SECONDS
  for b in "$rbin" "$cbin"; do
    [ -z "$b" ] || [ -x "$b" ] || { echo "$b is not an executable test binary" >&2; return 1; }
  done
  docker pull -q "$image" >/dev/null
  echo "== stand-in tests: busybox pulled in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  a=$(standin 23022 "$dir/key")
  standin 23023 "$dir/key" >/dev/null
  echo "== stand-in tests: two stand-ins started in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  eval "$(grep '^export ' <<< "$a")"
  export CLOUDBURROW_TEST_REMOTE_HOST_2=ssh://cb@127.0.0.1:23023 CLOUDBURROW_TEST_REMOTE_IMAGE="$image"
  pkg_test "$rbin" ./internal/remotecompute/ 30m 'StandIn|Provisioned|SessionManagerTunnel' > "$log" 2>&1 || rc=1
  echo "== stand-in tests: internal/remotecompute ${rbin:+(prebuilt) }in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  pkg_test "$cbin" ./cmd/cloudburrow/ 10m '^TestProvisionedCompute' >> "$log" 2>&1 || rc=1
  echo "== stand-in tests: cmd/cloudburrow ${cbin:+(prebuilt) }in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  all_passed "$log" "" 'StandIn|Provisioned|SessionManagerTunnel' ./internal/remotecompute/ "$rbin" || rc=1
  all_passed "$log" "" '^TestProvisionedCompute' ./cmd/cloudburrow/ "$cbin" || rc=1
  echo "== stand-in tests: $(grep -c -- '^--- PASS' "$log") passed, $(grep -c -- '^--- FAIL' "$log") failed, $(grep -c -- '^--- SKIP' "$log") skipped" >&2
  remove_standins
  unset CLOUDBURROW_TEST_REMOTE_HOST CLOUDBURROW_TEST_REMOTE_HOST_2 CLOUDBURROW_TEST_REMOTE_BOOTSTRAP_KEY CLOUDBURROW_TEST_REMOTE_STANDIN
  [ "$rc" = 0 ] || { echo "the stand-in tests did not all pass (see $log)" >&2; return 1; }
}

# instance_host <state-dir> <instance>: the stand-in the instance runs on,
# its variables printed for eval.
instance_host() {
  local c
  c=$(standin 23024 "$dir/key-instance" "$1" "$2")
  grep '^export ' <<< "$c"
  echo "export CLOUDBURROW_TEST_REMOTE_COMPUTE='ssh://cb@127.0.0.1:23024'"
}

case "$cmd" in
  hosts)
    state=${3:?usage: remote-compute-shard.sh hosts <dir> <state-dir> <instance> <log>}
    instance=${4:?usage: remote-compute-shard.sh hosts <dir> <state-dir> <instance> <log>}
    log=${5:?usage: remote-compute-shard.sh hosts <dir> <state-dir> <instance> <log>}
    standin_tests "$log"
    instance_host "$state" "$instance"
    ;;
  standin-tests)
    log=${3:?usage: remote-compute-shard.sh standin-tests <dir> <log>}
    standin_tests "$log"
    ;;
  instance-host)
    state=${3:?usage: remote-compute-shard.sh instance-host <dir> <state-dir> <instance>}
    instance=${4:?usage: remote-compute-shard.sh instance-host <dir> <state-dir> <instance>}
    instance_host "$state" "$instance"
    ;;
  docker-socket)
    port=${3:?usage: remote-compute-shard.sh docker-socket <dir> <port>}
    key=$dir/key-instance/bootstrap
    [ -f "$key" ] || { echo "remote-compute-shard.sh: no bootstrap key at $key: start the stand-in with instance-host first" >&2; exit 1; }
    # A short path: sun_path holds 104 bytes on macOS.
    tmp=${TMPDIR:-/tmp}
    sockdir=$(mktemp -d "${tmp%/}/cbkb.XXXXXX")
    sock=$sockdir/docker.sock
    ssh -i "$key" -o IdentitiesOnly=yes -o IdentityAgent=none -o BatchMode=yes \
      -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
      -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=8 \
      -o StreamLocalBindUnlink=yes -N -p "$port" -L "$sock:/var/run/docker.sock" cb@127.0.0.1 \
      > "$dir/docker-socket-$port.log" 2>&1 < /dev/null &
    echo $! >> "$dir/socket-pids"
    for _ in $(seq 1 30); do
      [ -S "$sock" ] && DOCKER_HOST="unix://$sock" docker version >/dev/null 2>&1 && break
      sleep 1
    done
    DOCKER_HOST="unix://$sock" docker version >/dev/null 2>&1 ||
      { echo "remote-compute-shard.sh: the stand-in's Docker socket was not forwarded: $(cat "$dir/docker-socket-$port.log")" >&2; exit 1; }
    echo "unix://$sock"
    ;;
  walkthrough)
    cli=${3:?usage: remote-compute-shard.sh walkthrough <dir> <cli> <log>}
    log=${4:?usage: remote-compute-shard.sh walkthrough <dir> <cli> <log> [<test>]}
    test=${5:-TestByocFirstRunWalkThrough}
    case "$test" in TestByocFirstRunWalkThrough | TestByocWalkThrough[A-Za-z]*) ;; *) echo "remote-compute-shard.sh: $test is not a walk-through test" >&2; exit 2 ;; esac
    containers=$dir/walk-containers
    standin 23025 "$dir/walk-key" >/dev/null
    standin 23026 "$dir/walk-key" >/dev/null
    # byocfakes, prebuilt when BYOCFAKES names it (ci.yml's test-binaries
    # job: its build here took a minute of each walk-through part).
    fakesbin=${BYOCFAKES:-}
    if [ -z "$fakesbin" ]; then
      (cd "$root" && go build -o "$dir/byocfakes" ./test/tools/byocfakes)
      fakesbin=$dir/byocfakes
    fi
    # Each phase's fakes and instance state in directories of its own.
    "$fakesbin" --dir "$dir/fakes-$test" --aws-standin cb-remotehost-23025=127.0.0.1:23025 \
      --azure-standin cb-remotehost-23026=127.0.0.1:23026 > "$dir/fakes.log" 2>&1 &
    echo $! > "$dir/fakes.pid"
    for _ in $(seq 1 60); do [ -s "$dir/fakes-$test/fakes.json" ] && break; sleep 1; done
    [ -s "$dir/fakes-$test/fakes.json" ] || { echo "byocfakes wrote no fakes file: $(cat "$dir/fakes.log")" >&2; exit 1; }
    fakes="$dir/fakes-$test/fakes.json"
    wstate="$dir/walk-state-$test" name=cbwalk
    WALK=(--name "$name" --state-dir "$wstate" --port-base 23200)
    CLOUDBURROW_BYOC_FAKES=$fakes "$cli" up --detach --detach-timeout 15m "${WALK[@]}" > "$dir/walk-up.log" 2>&1 ||
      { tail -n 20 "$dir/walk-up.log" >&2; exit 1; }
    rc=0
    artifacts="$(cd "$(dirname "$log")" && pwd)/walkthrough-artifacts"
    (
      eval "$("$root/scripts/compat-env.sh" --only CONSOLE,CONTROL,ADMIN_TOKEN,CLUSTER --cli "$cli" -- "${WALK[@]}" 2>/dev/null)"
      export CLOUDBURROW_TEST_BYOC_ARTIFACTS=$artifacts
      export CLOUDBURROW_TEST_BYOC_WALKTHROUGH=$fakes CLOUDBURROW_TEST_BYOC_INSTANCE_DIR=$wstate/$name \
        CLOUDBURROW_TEST_REMOTE_STANDIN=cb-remotehost-23025 CLOUDBURROW_TEST_REMOTE_STANDIN_2=cb-remotehost-23026
      # Behind test/tools/gocage's block when GOCAGE names it (ci.yml,
      # -mode require; #2389), as test_bin runs every other test binary.
      if [ -n "${BROWSER_TEST:-}" ]; then
        cd "$root/test/browser" && ${GOCAGE:+"$GOCAGE" -mode require --} "$BROWSER_TEST" -test.count=1 -test.timeout "${WALK_TIMEOUT:-120m}" -test.v -test.run "^$test\$"
      else
        cd "$root" && go test -tags=browser ${GOCAGE:+-exec "$GOCAGE"} -count=1 -timeout "${WALK_TIMEOUT:-120m}" -v -run "^$test\$" ./test/browser/
      fi
    ) 2>&1 | tee "$log" || rc=1
    grep -q -- "^--- PASS: $test (" "$log" || rc=1
    if [ "$rc" != 0 ]; then
      # What the test cannot see itself: the fakes' side and the instance's.
      mkdir -p "$artifacts"
      cp "$dir/fakes.log" "$dir/walk-up.log" "$artifacts/" 2>/dev/null || true
      find "$wstate/$name" -maxdepth 2 -name '*.log' -exec cp {} "$artifacts/" \; 2>/dev/null || true
      cp "$wstate/$name/move.json" "$artifacts/" 2>/dev/null || true
      # The cluster as the failure left it, wherever it runs now (the
      # instance's kubeconfig reaches a VM's through up's forward).
      if [ -s "$wstate/$name/kubeconfig" ] && command -v kubectl >/dev/null; then
        for what in "get pods -A -o wide" "get ksvc,revisions,configurations -A" "get events -A --sort-by=.lastTimestamp"; do
          echo "== kubectl $what"
          # shellcheck disable=SC2086 # $what is the command's words
          timeout 60 kubectl --kubeconfig "$wstate/$name/kubeconfig" $what 2>&1 || true
        done > "$artifacts/cluster.txt" 2>&1
      fi
      echo "the walk-through's logs and the page's network log: $artifacts" >&2
    fi
    CLOUDBURROW_BYOC_FAKES=$fakes "$cli" stop "${WALK[@]}" >> "$dir/walk-up.log" 2>&1 || true
    CLOUDBURROW_BYOC_FAKES=$fakes "$cli" delete "${WALK[@]}" >> "$dir/walk-up.log" 2>&1 || true
    # Its stand-ins and fakes go with it: the next phase starts its own.
    remove_standins
    if [ -s "$dir/fakes.pid" ]; then kill "$(cat "$dir/fakes.pid")" 2>/dev/null || true; rm -f "$dir/fakes.pid"; fi
    [ "$rc" = 0 ] || { echo "$test did not pass: $(grep -- "^--- [A-Z]*: $test " "$log" || echo 'no result')" >&2; exit 1; }
    ;;
  cleanup)
    if [ -s "$dir/fakes.pid" ]; then kill "$(cat "$dir/fakes.pid")" 2>/dev/null || true; rm -f "$dir/fakes.pid"; fi
    stop_sockets
    remove_standins
    containers=$dir/walk-containers
    remove_standins
    ;;
  *) echo "remote-compute-shard.sh: unknown command $cmd (hosts, standin-tests, instance-host, docker-socket, walkthrough or cleanup)" >&2; exit 2 ;;
esac
