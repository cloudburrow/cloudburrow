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
#       every one of them must pass. The two stand-ins have no route off
#       the machine (#2641): they share one --internal network
#       (scripts/remote-compute-standin.sh, REMOTEHOST_INTERNAL and
#       REMOTEHOST_NETWORK), and busybox is stored in the stand-in image
#       cache (STANDIN_CACHE, <dir>/standin-images unless given) from this
#       machine's Docker and loaded from there into theirs
#       (test/tools/standinimages, STANDINIMAGES a prebuilt one), so they
#       pull nothing; after the tests, the egress check (standin_check)
#       fails the step if either was off its internal network or its
#       Docker tried to pull an image. Then the stand-in <instance> runs on,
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
#   remote-compute-shard.sh docker-socket <dir> <port> [<key dir>]
#       The Docker socket of the stand-in on <port>, forwarded to a Unix
#       socket here by an ssh of its own with the stand-in's bootstrap key
#       (<key dir>/bootstrap, <dir>/key-instance unless given), which it
#       prints as a DOCKER_HOST (unix://...). For the harness's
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
#       Everything it runs is behind the egress block (#2641): the two VMs'
#       stand-ins share one --internal network; the instance's images are
#       prefetched before up (`cloudburrow prefetch`, into WALK_CACHE,
#       <dir>/walk-cache unless given, which every phase shares; the
#       instance's own cache is all of it but the console terminal's image,
#       walk_cache) and the
#       sample images the walk-through deploys are imported into its node
#       (tools/sampleimage, from SAMPLE_CACHE, <dir>/sample-image unless
#       given), whence the moves carry them; and scripts/kind-egress-block.sh
#       watches the instance's kind nodes wherever they run, on this
#       machine's Docker and on each stand-in's (through docker-socket),
#       from before up. After the test each block is checked, and the
#       stand-ins too (standin_check), into <log> and
#       walkthrough-egress-<test>.log beside it; any failure fails the
#       phase, as a failed test does. WALK_PORTS ("23025 23026 23200"
#       unless given: the AWS and the Azure VM's stand-ins' ports and the
#       instance's --port-base) and WALK_NAME (cbwalk) let a second run on
#       one machine take others.
#       A failed run keeps, in <log>'s directory under
#       walkthrough-artifacts/: byocfakes's log, the instance's up log and
#       its state directory's logs, its cluster's pods, Cloud Run services
#       and events, and the page's network log, HTML and
#       screenshot (CLOUDBURROW_TEST_BYOC_ARTIFACTS).
#       The browser suite's variables (CLOUDBURROW_TEST_CHROME and the
#       rest) come from the caller's environment. The test's output goes to
#       stdout too, as it runs, so a job cancelled mid-phase still shows
#       how far it got, each move's steps with their times among it. Its
#       go test -timeout is, with WALK_DEADLINE (epoch seconds, by when the
#       phase, its checks and cleanup included, is to end), what is left of
#       it once the instance is up, less WALK_AFTER (60 s) (walk_timeout);
#       else WALK_TIMEOUT, 120m unless given. With WALK_TEST_SECONDS too
#       (the test's planned seconds, its compat-durations.tsv row), the
#       phase must start its test by WALK_DEADLINE less WALK_AFTER less
#       those seconds (walk_start_by): `up` waits for readiness no longer
#       (its --detach-timeout), and a phase whose stand-ins, prefetch, `up`
#       or sample images take it past that starts no test, says how long
#       each took, cleans up, and exits 3 ("refused": no test started),
#       which ci.yml turns into a "setup ran long" refusal and the part's
#       one retry on a new runner (#2902, #3048). Each of those steps' time
#       goes to stdout as it ends. BYOCFAKES is a prebuilt byocfakes (built
#       here unless given).
#   remote-compute-shard.sh cleanup <dir>
#       Removes every stand-in this script started, by container ID (and
#       an internal stand-in's network, by name), and ends byocfakes,
#       docker-socket's ssh and the walk-through's block watches by their
#       PIDs. Images are left to the caller, which removes the ones it did
#       not have before by ID.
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

# all_passed <log> <tags> <pattern> <package> [<test binary> [<skip>]]:
# every test of the package that the pattern selects, less those the skip
# pattern names, passed (go test exits 0 on a skip), listed by the
# package's compiled test binary when one is given. A list that fails or
# selects no test fails.
all_passed() {
  local log=$1 tags=$2 pattern=$3 pkg=$4 bin=${5:-} skip=${6:-} list t bad=
  if [ -n "$bin" ]; then
    list=$(cd "$root/$pkg" && "$bin" -test.list "$pattern" | grep '^Test') ||
      { echo "$bin -test.list '$pattern' listed no tests" >&2; return 1; }
  else
    list=$(cd "$root" && go test ${tags:+-tags="$tags"} -list "$pattern" "$pkg" | grep '^Test') ||
      { echo "go test -list '$pattern' $pkg listed no tests" >&2; return 1; }
  fi
  [ -z "$skip" ] || list=$(grep -vE -- "$skip" <<< "$list")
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

# stop_sockets [<pid file>]: ends each docker-socket ssh recorded in the
# file (<dir>/socket-pids unless given) by its PID.
stop_sockets() {
  local pid pids=${1:-$dir/socket-pids}
  [ -s "$pids" ] || return 0
  while read -r pid; do
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  done < "$pids"
  : > "$pids"
}

# stop_walk_watches: ends the walk-through's block watches by their PIDs,
# for cleanup after a phase that did not get to stop them.
stop_walk_watches() {
  local w pid
  for w in "$dir"/kindblock-walk-*/pid; do
    [ -s "$w" ] || continue
    pid=$(cat "$w")
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  done
}

# docker_socket <port> <key dir> <pid file>: forwards the Docker socket
# of the stand-in on <port> to a Unix socket here, with an ssh of its own
# signed in with <key dir>/bootstrap, records the ssh's PID in <pid file>
# and prints the socket as a DOCKER_HOST.
docker_socket() {
  local port=$1 key=$2/bootstrap pids=$3 tmp sockdir sock
  [ -f "$key" ] || { echo "remote-compute-shard.sh: no bootstrap key at $key: start the stand-in first" >&2; return 1; }
  # A short path: sun_path holds 104 bytes on macOS.
  tmp=${TMPDIR:-/tmp}
  sockdir=$(mktemp -d "${tmp%/}/cbkb.XXXXXX")
  sock=$sockdir/docker.sock
  ssh -i "$key" -o IdentitiesOnly=yes -o IdentityAgent=none -o BatchMode=yes \
    -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=8 \
    -o StreamLocalBindUnlink=yes -N -p "$port" -L "$sock:/var/run/docker.sock" cb@127.0.0.1 \
    > "$dir/docker-socket-$port.log" 2>&1 < /dev/null &
  echo $! >> "$pids"
  for _ in $(seq 1 30); do
    [ -S "$sock" ] && DOCKER_HOST="unix://$sock" docker version >/dev/null 2>&1 && break
    sleep 1
  done
  DOCKER_HOST="unix://$sock" docker version >/dev/null 2>&1 ||
    { echo "remote-compute-shard.sh: the stand-in's Docker socket was not forwarded: $(cat "$dir/docker-socket-$port.log")" >&2; return 1; }
  echo "unix://$sock"
}

# standin_images <container>...: busybox into each stand-in's Docker from
# the stand-in image cache, stored there from this machine's Docker first
# (test/tools/standinimages, #2641). The stand-ins are on an internal
# network and cannot pull it.
standin_images() {
  local into
  into=$(IFS=,; echo "$*")
  if [ -n "${STANDINIMAGES:-}" ]; then
    "$STANDINIMAGES" -cache "${STANDIN_CACHE:-$dir/standin-images}" -into "$into" "$image"
  else
    (cd "$root" && go run ./test/tools/standinimages -cache "${STANDIN_CACHE:-$dir/standin-images}" -into "$into" "$image")
  fi
}

# standin_check <container>...: the stand-ins' egress check (#2641), what
# kind-egress-block.sh check is for a kind node: each must be on one
# --internal network alone, so nothing in it had a route off the machine,
# and its Docker must not have tried to pull an image (the pull API's and
# a registry's errors in its log, which an internal network makes of any
# pull). Prints a line a stand-in; fails on any problem, naming it.
standin_check() {
  local c nets internal hits bad=
  for c in "$@"; do
    nets=$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}}{{"\n"}}{{end}}' "$c" 2>&1) ||
      { echo "STANDIN $c: not found: $nets"; bad=1; continue; }
    nets=$(grep . <<< "$nets" | paste -sd' ' -)
    case $nets in
      *" "* | "") echo "STANDIN $c: on the networks '$nets', not one internal network alone"; bad=1; continue ;;
    esac
    internal=$(docker network inspect -f '{{.Internal}}' "$nets" 2>&1)
    [ "$internal" = true ] || { echo "STANDIN $c: its network $nets is not --internal ($internal)"; bad=1; continue; }
    hits=$(docker logs "$c" 2>&1 | grep -E 'images/create|failed to resolve reference|pull access denied|error pulling|registry-1\.docker\.io|ghcr\.io|gcr\.io|pkg\.dev|quay\.io|registry\.k8s\.io' | head -20 || true)
    if [ -n "$hits" ]; then
      echo "STANDIN $c: its Docker tried to pull an image:"
      printf '  %s\n' "$hits"
      bad=1
      continue
    fi
    echo "STANDIN $c: on the internal network $nets; its Docker pulled nothing"
  done
  [ -z "$bad" ]
}

# walk_cache <full cache> <instance cache>: the walk-through instance's
# offline cache, <instance cache> (its state directory's cache/), made
# afresh as hard links (symbolic ones across file systems) to every file of
# <full cache> but the console terminal's image (internal/terminal's
# Image, cached under its reference as prefetch names it). up imports that
# image, about 1 GB compressed and 4 GB in the node, into the instance's
# node in the background whenever its cache has it (cmd/cloudburrow's
# terminalWarm), and does not pull it when the cache lacks it; the walk-
# through never opens the terminal, but each of its moves carried the
# node's /var with that image in it, or imported it again on the VM: the
# first move took 4.5 to 7.5 minutes against 3 before the phases took
# their images from the shared cache (#2641), and remotehosts 2/6 to 4/6
# ran out of their parts' time (main runs 49052439799 to 49089741994).
# Without it the instance is as one a user starts without having
# prefetched the terminal, the walk-through's case before #2641.
walk_cache() {
  local src=$1 dst=$2 ref skip f rel
  ref=$(sed -n 's/^const Image = "\(.*\)"$/\1/p' "$root/internal/terminal/terminal.go")
  [ -n "$ref" ] || { echo "remote-compute-shard.sh: no const Image in internal/terminal/terminal.go" >&2; return 1; }
  # prefetch's fileName: each run of other characters is one _, trimmed.
  skip=$(printf '%s' "$ref" | sed -E 's/[^A-Za-z0-9._-]+/_/g; s/^_+//; s/_+$//').tar
  if [ -L "$dst" ]; then
    rm -f "$dst"
  elif [ -d "$dst" ]; then
    # An earlier run's links (a phase run again in the same directory).
    find "$dst" \( -type f -o -type l \) -exec rm -f {} +
    find "$dst" -depth -type d -exec rmdir {} +
  fi
  mkdir -p "$dst"
  (cd "$src" && find . -type f) | while read -r rel; do
    rel=${rel#./}
    [ "$(basename "$rel")" != "$skip" ] || { echo "the walk-through instance's cache leaves out the console terminal image ($rel)"; continue; }
    mkdir -p "$dst/$(dirname "$rel")"
    f=$src/$rel
    ln "$f" "$dst/$rel" 2>/dev/null || ln -s "$f" "$dst/$rel"
  done
}

# walk_up_flags <test>: the services the walk-through phase's instance
# serves, as prefetch's and up's flags on one line (none: up's default
# services). TestByocWalkThroughCarriesAServiceAcrossClouds deploys only a
# Cloud Run service, and its instance serves Cloud Run alone (#2958): each
# of its two moves carried the default services' images in the node's
# volume, the Pub/Sub backend's Cloud SDK image (438 MiB compressed, more
# unpacked) the largest, 2.3 GiB in all, at 1m48s to 1m55s a copy on a CI
# runner, and the phase ran past its part's 15 minutes in main runs
# 49135698956, 49301631734 and 49362052346. Every move and check it makes
# is kept. A move restarts the instance with the flags up was given
# (cloudmove.go's UpArgs), so it serves Cloud Run alone wherever it runs.
# TestByocWalkThroughMovesAcrossClouds still carries an instance of the
# default services from one VM to the other.
walk_up_flags() {
  case "$1" in
    TestByocWalkThroughCarriesAServiceAcrossClouds) echo --services run ;;
  esac
}

# walk_timeout <deadline>: the walk-through test's go test -timeout ("<n>s"),
# what is left until <deadline> (epoch seconds, by when the phase is to
# have ended, its checks and cleanup too) less WALK_AFTER (60 s unless
# given) for them (24 s in main run 49123174743's remotehosts 2/6, a
# failure's artifacts included; 90 s kept the move to the Azure VM from
# its last 4 s, which ended 4 s past the test's deadline with 66 s of it
# unused, while the part's deadline still leaves the step's 50 s after), taken as the test starts, after prefetch, up and the
# sample images: a timeout taken before them (WALK_TIMEOUT=$(left), as
# ci.yml gave it) ran the test past the step's deadline by their 2 to 3
# minutes, so the watchdog stopped a move still under way and the test
# never failed on its own with the steps the move had reached
# (test/browser's awaitMove; main run 49089741994, remotehosts 2/6 to
# 4/6). Fails with under 60 s left.
walk_timeout() {
  local s
  s=$(( $1 - $(date +%s) - ${WALK_AFTER:-60} ))
  if [ "$s" -lt 60 ]; then
    echo "remote-compute-shard.sh: $s s left for the walk-through test once its instance is up (deadline $(date -u -d "@$1" +%T 2>/dev/null || echo "$1"), ${WALK_AFTER:-60} s kept for its checks and cleanup)" >&2
    return 1
  fi
  echo "${s}s"
}

# walk_start_by <deadline> <test seconds>: the epoch second by which the
# walk-through test must start to have its planned <test seconds> and
# still leave WALK_AFTER (60 s unless given) for the phase's checks and
# cleanup before <deadline>. Main run 49923569636's remotehosts 6/6
# (#3048): a runner that downloaded at 9 MB/s, not 105, took 300 s of
# setup, then 258 s to start the stand-ins and prefetch (13 to 21 s in the
# runs before) and over 3 minutes in `up`'s `docker run` of the kind node,
# and the phase, with nothing to stop it short of the step's watchdog,
# ran into the part's deadline before its test began.
walk_start_by() {
  echo $(( $1 - ${WALK_AFTER:-60} - $2 ))
}

# walk_late <start-by> <what>: fails, printing why, when it is past
# <start-by> (walk_start_by; empty: never) after <what>.
walk_late() {
  local now
  [ -n "$1" ] || return 1
  now=$(date +%s)
  [ "$now" -ge "$1" ] || return 1
  echo "the walk-through test was to start by $(date -u -d "@$1" +%T 2>/dev/null || echo "$1") to have its planned ${WALK_TEST_SECONDS:-?} s; $2 took it $(( now - $1 )) s past that"
}

# pkg_test <binary or empty> <package> <timeout> <pattern> [<skip>]: the
# package's tests that the pattern selects and the skip pattern does not,
# -v, from its compiled test binary when one is given (in the package's
# directory, as go test runs it), else built and run by go test.
pkg_test() {
  local bin=$1 pkg=$2 timeout=$3 pattern=$4 skip=${5:-}
  if [ -n "$bin" ]; then
    (cd "$root/$pkg" && "$bin" -test.count=1 -test.timeout "$timeout" -test.v -test.run "$pattern" ${skip:+-test.skip "$skip"})
  else
    (cd "$root" && go test -count=1 -timeout "$timeout" -v -run "$pattern" ${skip:+-skip "$skip"} "$pkg")
  fi
}

# standin_by_hand are the stand-in tests run by hand only, which the
# stand-in step neither runs nor requires: TestStandInMoveSpeed times a
# move of a few GiB (#2858) and skips without
# CLOUDBURROW_TEST_MOVE_SPEED_IMAGE, which CI does not set (main run
# 49165304090: remotehosts 5/6 failed on its SKIP). test/repo's
# TestStandInTestsRunOrAreByHand keeps this list and the tests in step.
standin_by_hand='^TestStandInMoveSpeed$'

# standin_tests <log>: the stand-in tests against two stand-ins, every one
# of which must pass; the stand-ins are removed after. Each phase's
# seconds go to stderr, so a run shows where the step's time went.
standin_tests() {
  local log=$1 a b rc=0 rbin=${REMOTECOMPUTE_TEST:-} cbin=${CLOUDBURROW_CMD_TEST:-} t0=$SECONDS
  for b in "$rbin" "$cbin"; do
    [ -z "$b" ] || [ -x "$b" ] || { echo "$b is not an executable test binary" >&2; return 1; }
  done
  # This machine's Docker, outside the block, has busybox (the carry
  # tests run it here too); the stand-ins get it from the cache.
  docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image" >/dev/null
  echo "== stand-in tests: busybox on this machine's Docker in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  # On one internal network: the direct copy between them dials the other
  # host's own address (#2297, #2641).
  a=$(REMOTEHOST_INTERNAL=1 REMOTEHOST_NETWORK=cb-remotehost-standin-net standin 23022 "$dir/key")
  REMOTEHOST_INTERNAL=1 REMOTEHOST_NETWORK=cb-remotehost-standin-net standin 23023 "$dir/key" >/dev/null
  echo "== stand-in tests: two stand-ins started in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  standin_images cb-remotehost-23022 cb-remotehost-23023 >&2
  echo "== stand-in tests: busybox loaded into them from the cache in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  eval "$(grep '^export ' <<< "$a")"
  export CLOUDBURROW_TEST_REMOTE_HOST_2=ssh://cb@127.0.0.1:23023 CLOUDBURROW_TEST_REMOTE_IMAGE="$image"
  pkg_test "$rbin" ./internal/remotecompute/ 30m 'StandIn|Provisioned|SessionManagerTunnel' "$standin_by_hand" > "$log" 2>&1 || rc=1
  echo "== stand-in tests: internal/remotecompute ${rbin:+(prebuilt) }in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  pkg_test "$cbin" ./cmd/cloudburrow/ 10m '^TestProvisionedCompute' >> "$log" 2>&1 || rc=1
  echo "== stand-in tests: cmd/cloudburrow ${cbin:+(prebuilt) }in $((SECONDS - t0)) s" >&2; t0=$SECONDS
  all_passed "$log" "" 'StandIn|Provisioned|SessionManagerTunnel' ./internal/remotecompute/ "$rbin" "$standin_by_hand" || rc=1
  all_passed "$log" "" '^TestProvisionedCompute' ./cmd/cloudburrow/ "$cbin" || rc=1
  echo "== stand-in tests: $(grep -c -- '^--- PASS' "$log") passed, $(grep -c -- '^--- FAIL' "$log") failed, $(grep -c -- '^--- SKIP' "$log") skipped" >&2
  # The block's verdict, before the stand-ins go.
  standin_check cb-remotehost-23022 cb-remotehost-23023 | tee -a "$log" >&2 ||
    { echo "the stand-in tests' stand-ins were not behind the block (see $log)" >&2; rc=1; }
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
    port=${3:?usage: remote-compute-shard.sh docker-socket <dir> <port> [<key dir>]}
    docker_socket "$port" "${4:-$dir/key-instance}" "$dir/socket-pids"
    ;;
  walkthrough)
    cli=${3:?usage: remote-compute-shard.sh walkthrough <dir> <cli> <log>}
    log=${4:?usage: remote-compute-shard.sh walkthrough <dir> <cli> <log> [<test>]}
    test=${5:-TestByocFirstRunWalkThrough}
    case "$test" in TestByocFirstRunWalkThrough | TestByocWalkThrough[A-Za-z]*) ;; *) echo "remote-compute-shard.sh: $test is not a walk-through test" >&2; exit 2 ;; esac
    containers=$dir/walk-containers
    # The VMs' stand-ins' ports and the instance's port base, and its name:
    # WALK_PORTS and WALK_NAME, so a second run on one machine can take
    # others.
    read -r pa pb pbase <<< "${WALK_PORTS:-23025 23026 23200}"
    # What an earlier phase that failed early left (its own cleanup is at
    # its end): its watches, sockets, stand-ins and fakes.
    stop_walk_watches
    stop_sockets "$dir/walk-socket-pids"
    remove_standins
    if [ -s "$dir/fakes.pid" ]; then kill "$(cat "$dir/fakes.pid")" 2>/dev/null || true; rm -f "$dir/fakes.pid"; fi
    # By when the test must start (walk_start_by), with WALK_DEADLINE and
    # WALK_TEST_SECONDS; empty, never too late. refused says why a phase
    # past it started no test (#3048).
    start_by="" refused=""
    if [ -n "${WALK_DEADLINE:-}" ] && [ -n "${WALK_TEST_SECONDS:-}" ]; then
      start_by=$(walk_start_by "$WALK_DEADLINE" "$WALK_TEST_SECONDS")
    fi
    t0=$SECONDS
    # The VMs' stand-ins, on one internal network: a move from one to the
    # other copies directly, host to host (#2297), and nothing leaves the
    # machine (#2641).
    REMOTEHOST_INTERNAL=1 REMOTEHOST_NETWORK="cb-remotehost-$pa-walk-net" standin "$pa" "$dir/walk-key" >/dev/null
    REMOTEHOST_INTERNAL=1 REMOTEHOST_NETWORK="cb-remotehost-$pa-walk-net" standin "$pb" "$dir/walk-key" >/dev/null
    echo "== walk-through $test: the two VMs' stand-ins in $((SECONDS - t0)) s"; t0=$SECONDS
    # byocfakes, prebuilt when BYOCFAKES names it (ci.yml's test-binaries
    # job: its build here took a minute of each walk-through part).
    fakesbin=${BYOCFAKES:-}
    if [ -z "$fakesbin" ]; then
      (cd "$root" && go build -o "$dir/byocfakes" ./test/tools/byocfakes)
      fakesbin=$dir/byocfakes
    fi
    # Each phase's fakes and instance state in directories of its own.
    "$fakesbin" --dir "$dir/fakes-$test" --aws-standin "cb-remotehost-$pa=127.0.0.1:$pa" \
      --azure-standin "cb-remotehost-$pb=127.0.0.1:$pb" > "$dir/fakes.log" 2>&1 &
    echo $! > "$dir/fakes.pid"
    for _ in $(seq 1 60); do [ -s "$dir/fakes-$test/fakes.json" ] && break; sleep 1; done
    [ -s "$dir/fakes-$test/fakes.json" ] || { echo "byocfakes wrote no fakes file: $(cat "$dir/fakes.log")" >&2; exit 1; }
    fakes="$dir/fakes-$test/fakes.json"
    echo "== walk-through $test: byocfakes in $((SECONDS - t0)) s"; t0=$SECONDS
    wstate="$dir/walk-state-$test" name=${WALK_NAME:-cbwalk}
    WALK=(--name "$name" --state-dir "$wstate" --port-base "$pbase")
    # The services the phase's instance serves (walk_up_flags), for its
    # prefetch and up.
    read -r -a WALK_SERVICES <<< "$(walk_up_flags "$test")"
    # The instance's images, prefetched outside the block into the cache
    # every phase shares (in CI the instance-images job's), so up loads
    # them and its nodes pull nothing (#2641).
    # Prefetch stores into that cache (through a state directory of its
    # own whose cache/ is it), and the instance gets all of it but the
    # console terminal's image (walk_cache).
    walkcache=${WALK_CACHE:-$dir/walk-cache}
    pstate=$dir/walk-prefetch-state
    mkdir -p "$wstate" "$walkcache" "$pstate"
    ln -sfn "$walkcache" "$pstate/cache"
    "$cli" prefetch --name "$name" --state-dir "$pstate" --port-base "$pbase" ${WALK_SERVICES[@]+"${WALK_SERVICES[@]}"} > "$dir/walk-prefetch.log" 2>&1 ||
      { tail -n 20 "$dir/walk-prefetch.log" >&2; exit 1; }
    walk_cache "$walkcache" "$wstate/cache" >> "$dir/walk-prefetch.log"
    tail -n 1 "$dir/walk-prefetch.log"
    echo "== walk-through $test: prefetch and the instance's cache in $((SECONDS - t0)) s"; t0=$SECONDS
    # The egress block round the instance's kind nodes, wherever a move
    # takes them: this machine's Docker and each VM's stand-in's, whose
    # socket an ssh of this script's forwards (docker_socket). Each watch
    # imports the workload images the sample cache holds into a node it
    # blocks, and any cached image a node asks for.
    sample=${SAMPLE_CACHE:-$dir/sample-image}
    # Each phase's watches in directories of their own, so every phase's
    # logs are there for the job to keep.
    kb=$dir/kindblock-walk-$test
    rm -rf "$kb-local" "$kb-$pa" "$kb-$pb"
    mkdir -p "$sample"
    (cd "$root" && scripts/kind-egress-block.sh start "$kb-local" "cloudburrow-$name" "$sample") > "$dir/walk-block.log" 2>&1 ||
      { tail -n 20 "$dir/walk-block.log" >&2; exit 1; }
    socka=$(docker_socket "$pa" "$dir/walk-key" "$dir/walk-socket-pids")
    sockb=$(docker_socket "$pb" "$dir/walk-key" "$dir/walk-socket-pids")
    (cd "$root" && DOCKER_HOST=$socka scripts/kind-egress-block.sh start "$kb-$pa" "cloudburrow-$name" "$sample") >> "$dir/walk-block.log" 2>&1 ||
      { tail -n 20 "$dir/walk-block.log" >&2; exit 1; }
    (cd "$root" && DOCKER_HOST=$sockb scripts/kind-egress-block.sh start "$kb-$pb" "cloudburrow-$name" "$sample") >> "$dir/walk-block.log" 2>&1 ||
      { tail -n 20 "$dir/walk-block.log" >&2; exit 1; }
    echo "== walk-through $test: the egress block's watches in $((SECONDS - t0)) s"; t0=$SECONDS
    refused=$(walk_late "$start_by" "the stand-ins, byocfakes, prefetch and the egress block") || refused=""
    if [ -z "$refused" ]; then
      # up waits for readiness until the test must start (walk_start_by),
      # else 15m: past it, up ends the instance it started and exits 2.
      wait_up=15m
      [ -z "$start_by" ] || wait_up="$(( start_by - $(date +%s) > 1 ? start_by - $(date +%s) : 1 ))s"
      urc=0
      CLOUDBURROW_BYOC_FAKES=$fakes "$cli" up --detach --detach-timeout "$wait_up" "${WALK[@]}" ${WALK_SERVICES[@]+"${WALK_SERVICES[@]}"} > "$dir/walk-up.log" 2>&1 || urc=$?
      echo "== walk-through $test: up in $((SECONDS - t0)) s (exit $urc; --detach-timeout $wait_up)"; t0=$SECONDS
      if [ "$urc" = 2 ] && [ -n "$start_by" ]; then
        tail -n 20 "$dir/walk-up.log" >&2
        refused="the walk-through instance was not ready by $(date -u -d "@$start_by" +%T 2>/dev/null || echo "$start_by"), when its test was to start to have its planned $WALK_TEST_SECONDS s (up's --detach-timeout $wait_up; walk-up.log above)"
      elif [ "$urc" != 0 ]; then
        tail -n 20 "$dir/walk-up.log" >&2; exit 1
      fi
    fi
    if [ -z "$refused" ]; then
      # The sample images the walk-through deploys, into the instance's node
      # here before the first move, which carries the node's images with it:
      # from the cache, or on a miss pulled once in a throwaway kind cluster
      # outside the block (#2339).
      (cd "$root" && go run ./tools/sampleimage -pull-in-throwaway -cache "$sample" -cluster "cloudburrow-$name") >> "$dir/walk-block.log" 2>&1 ||
        { tail -n 20 "$dir/walk-block.log" >&2; exit 1; }
      echo "== walk-through $test: the sample images in $((SECONDS - t0)) s"; t0=$SECONDS
      refused=$(walk_late "$start_by" "the instance's start and the sample images") || refused=""
    fi
    # The test's -timeout: WALK_DEADLINE's time left (walk_timeout), else
    # WALK_TIMEOUT, else 120m.
    timeout=${WALK_TIMEOUT:-120m}
    if [ -z "$refused" ] && [ -n "${WALK_DEADLINE:-}" ]; then
      timeout=$(walk_timeout "$WALK_DEADLINE") || timeout=
    fi
    rc=0
    artifacts="$(cd "$(dirname "$log")" && pwd)/walkthrough-artifacts"
    if [ -n "$refused" ]; then
      # No test line: the part's refusal (ci.yml, compat-refusal.sh)
      # finds no test started in it.
      echo "$test not started: $refused" | tee "$log"
      rc=3
    elif [ -z "$timeout" ]; then
      echo "--- FAIL: $test (0.00s): not started, no time left in the part once its instance was up" > "$log"
      rc=1
    else
    (
      eval "$("$root/scripts/compat-env.sh" --only CONSOLE,CONTROL,ADMIN_TOKEN,CLUSTER,CREDENTIALS --cli "$cli" -- "${WALK[@]}" 2>/dev/null)"
      export CLOUDBURROW_TEST_BYOC_ARTIFACTS=$artifacts
      export CLOUDBURROW_TEST_BYOC_WALKTHROUGH=$fakes CLOUDBURROW_TEST_BYOC_INSTANCE_DIR=$wstate/$name \
        CLOUDBURROW_TEST_REMOTE_STANDIN="cb-remotehost-$pa" CLOUDBURROW_TEST_REMOTE_STANDIN_2="cb-remotehost-$pb"
      # Behind test/tools/gocage's block when GOCAGE names it (ci.yml,
      # -mode require; #2389), as test_bin runs every other test binary.
      if [ -n "${BROWSER_TEST:-}" ]; then
        cd "$root/test/browser" && ${GOCAGE:+"$GOCAGE" -mode require --} "$BROWSER_TEST" -test.count=1 -test.timeout "$timeout" -test.v -test.run "^$test\$"
      else
        cd "$root" && go test -tags=browser ${GOCAGE:+-exec "$GOCAGE"} -count=1 -timeout "$timeout" -v -run "^$test\$" ./test/browser/
      fi
    ) 2>&1 | tee "$log" || rc=1
    fi
    [ "$rc" = 3 ] || grep -q -- "^--- PASS: $test (" "$log" || rc=1
    # The block's verdict for every place the instance's nodes ran, and the
    # stand-ins' own, beside the test's log and in it: any failure fails
    # the phase.
    egress="$(cd "$(dirname "$log")" && pwd)/walkthrough-egress-$test.log"
    erc=0
    {
      echo "== the walk-through's egress block ($test): this machine's Docker"
      (cd "$root" && scripts/kind-egress-block.sh check "$kb-local" "cloudburrow-$name") || erc=1
      echo "== the AWS VM's stand-in (cb-remotehost-$pa)"
      (cd "$root" && DOCKER_HOST=$socka scripts/kind-egress-block.sh check "$kb-$pa" "cloudburrow-$name") || erc=1
      echo "== the Azure VM's stand-in (cb-remotehost-$pb)"
      (cd "$root" && DOCKER_HOST=$sockb scripts/kind-egress-block.sh check "$kb-$pb" "cloudburrow-$name") || erc=1
      standin_check "cb-remotehost-$pa" "cb-remotehost-$pb" || erc=1
    } > "$egress" 2>&1
    cat "$egress" >> "$log"
    cat "$egress"
    [ "$erc" = 0 ] || { echo "$test: the walk-through's egress check failed (see $egress)" >&2; rc=1; }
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
    # The volumes the instance's node mounts here (its /var, which a move
    # back recreates by name), which delete must remove with it (#2641:
    # each phase left 3 to 7 GB until it did).
    nodevols=$(docker ps -a -q --filter "label=io.x-k8s.kind.cluster=cloudburrow-$name" |
      xargs -n1 docker container inspect --format '{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}}{{"\n"}}{{end}}{{end}}' 2>/dev/null | grep . || true)
    CLOUDBURROW_BYOC_FAKES=$fakes "$cli" stop "${WALK[@]}" >> "$dir/walk-up.log" 2>&1 || true
    CLOUDBURROW_BYOC_FAKES=$fakes "$cli" delete "${WALK[@]}" >> "$dir/walk-up.log" 2>&1 || true
    for v in $nodevols; do
      if docker volume inspect "$v" >/dev/null 2>&1; then
        echo "$test: cloudburrow delete left the node's volume $v" | tee -a "$log" >&2
        rc=1
      fi
    done
    # Its watches, sockets, stand-ins and fakes go with it: the next phase
    # starts its own.
    (cd "$root" && scripts/kind-egress-block.sh stop "$kb-local" "cloudburrow-$name") >> "$dir/walk-block.log" 2>&1 || true
    (cd "$root" && DOCKER_HOST=$socka scripts/kind-egress-block.sh stop "$kb-$pa" "cloudburrow-$name") >> "$dir/walk-block.log" 2>&1 || true
    (cd "$root" && DOCKER_HOST=$sockb scripts/kind-egress-block.sh stop "$kb-$pb" "cloudburrow-$name") >> "$dir/walk-block.log" 2>&1 || true
    stop_sockets "$dir/walk-socket-pids"
    remove_standins
    if [ -s "$dir/fakes.pid" ]; then kill "$(cat "$dir/fakes.pid")" 2>/dev/null || true; rm -f "$dir/fakes.pid"; fi
    # Refused: no test started, its checks and cleanup passed (#3048).
    [ "$rc" != 3 ] || { echo "$test was not started: $refused" >&2; exit 3; }
    [ "$rc" = 0 ] || { echo "$test did not pass: $(grep -- "^--- [A-Z]*: $test " "$log" || echo 'no result')" >&2; exit 1; }
    ;;
  cleanup)
    if [ -s "$dir/fakes.pid" ]; then kill "$(cat "$dir/fakes.pid")" 2>/dev/null || true; rm -f "$dir/fakes.pid"; fi
    stop_walk_watches
    stop_sockets
    stop_sockets "$dir/walk-socket-pids"
    remove_standins
    containers=$dir/walk-containers
    remove_standins
    ;;
  *) echo "remote-compute-shard.sh: unknown command $cmd (hosts, standin-tests, instance-host, docker-socket, walkthrough or cleanup)" >&2; exit 2 ;;
esac
