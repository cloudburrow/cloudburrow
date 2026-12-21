#!/usr/bin/env bash
# kind-egress-block.sh: the network-layer egress block round an instance's
# kind nodes in a test or CI run (test/tools/kindblock, #2390), started
# before `up` and checked after the suite, by ci.yml's compat job,
# functions.yml, nightly-sql-ephemeral.yml, arm64.yml and
# scripts/verify-local.sh. The product leaves its workloads' egress alone;
# this is the harness's opt-in. Bash 3.2 compatible: macOS runs it.
#
#   scripts/kind-egress-block.sh start <dir> <kind cluster> [<image caches, comma-separated>]
#   scripts/kind-egress-block.sh check <dir> <kind cluster>
#   scripts/kind-egress-block.sh stop  <dir> <kind cluster>
#
# start builds test/tools/kindblock into <dir> (or copies KINDBLOCK_PREBUILT,
# a build of it, there), runs `kindblock watch` in
# the background (it outlives this script, and a CI step: it blocks every
# node of <kind cluster> and of its Kubernetes Engine clusters as Docker
# starts it) and returns once the nodes already running are blocked. The
# tests read the directory as CLOUDBURROW_TEST_KIND_EGRESS. With
# tools/sampleimage's cache directory, the watch imports the workload images
# cached there (test/sampleimage.Workloads) into each node it blocks: a
# Kubernetes Engine cluster's nodes start mid-test and pull nothing. When a
# node's containerd asks for an image one of the caches holds, the watch
# imports it into that node. With KINDBLOCK_FETCH_NODE_IMAGES=1 (and gh's
# GH_TOKEN, in a GitHub Actions job), the run's node-images-<group>
# artifact is downloaded the first time a node asks for one of its images
# (components.OnDemandNodeImages: Cloud SQL's, Memorystore's and Managed
# Kafka's other versions, ci.yml's node-images job). With
# KINDBLOCK_RELAY=1, on Linux, the watch also runs the Model Garden relay
# (test/tools/kindblock/relay.go) on the Docker bridge's gateway, which the
# block lets pods reach, and writes its URL to <dir>/relay-url for `up
# --model-garden-proxy`: an HTTPS CONNECT proxy to PyPI's, PyTorch's,
# Hugging Face's and GitHub's download hosts alone, for the pods of Model
# Garden deployments alone. check fails on any request it refused.
#
# check fails on any attempt to reach a Google host from those nodes, on a
# node whose block failed or is gone, and when the watch is not running;
# it prints every blocked attempt, and names each image a node asked for
# that no cache held (UNPREFETCHED). stop ends the watch and removes the
# block from the nodes still running (a developer's instance is then as it
# was). Run from the repository's root.
set -euo pipefail

cmd=${1:-} dir=${2:-} cluster=${3:-} images=${4:-}
case $cmd in start|check|stop) ;; *) cmd="" ;; esac
if [ -z "$cmd" ] || [ -z "$dir" ] || [ -z "$cluster" ]; then
  echo "usage: $0 start|check|stop <dir> <kind cluster>" >&2
  exit 2
fi
bin=$dir/kindblock

case $cmd in
start)
  mkdir -p "$dir"
  rm -f "$dir/ready"
  if [ -n "${KINDBLOCK_PREBUILT:-}" ]; then
    # test/tools/kindblock built once for a CI run (nightly-sql-ephemeral.yml's
    # test-binaries): compiled here with no build cache, it took 24 to 58 s
    # of each nightly spark part's setup (#3295). A missing file fails.
    cp "$KINDBLOCK_PREBUILT" "$bin"
    chmod +x "$bin"
  else
    go build -o "$bin" ./test/tools/kindblock
  fi
  fetch=()
  if [ "${KINDBLOCK_FETCH_NODE_IMAGES:-}" = 1 ]; then
    fetch=(-fetch-artifacts)
    # Each group's artifact in parallel ranges, not gh's one stream.
    export KINDBLOCK_FETCH_SCRIPT="$PWD/.github/scripts/fetch-artifact.sh"
  fi
  if [ "${KINDBLOCK_RELAY:-}" = 1 ] && [ "$(uname -s)" = Linux ]; then
    gw=$(docker network inspect bridge -f '{{range .IPAM.Config}}{{.Gateway}}{{end}}')
    [ -n "$gw" ] || { echo "kind-egress-block: the Docker bridge has no gateway for the relay" >&2; exit 1; }
    fetch+=(-relay-listen "$gw:0")
  fi
  nohup "$bin" watch -cluster "$cluster" -dir "$dir" -images "$images" ${fetch[@]+"${fetch[@]}"} > "$dir/watch.out" 2>&1 < /dev/null &
  pid=$!
  for _ in $(seq 1 180); do
    [ -e "$dir/ready" ] && break
    kill -0 "$pid" 2>/dev/null || break
    sleep 1
  done
  if [ ! -e "$dir/ready" ]; then
    echo "kindblock watch did not come up:" >&2
    cat "$dir/watch.out" >&2
    exit 1
  fi
  echo "kind-egress-block: watching $cluster's kind nodes (pid $pid, $dir)"
  if [ -s "$dir/relay-url" ]; then echo "kind-egress-block: the Model Garden relay is at $(cat "$dir/relay-url")"; fi
  ;;
check)
  [ -x "$bin" ] || { echo "kind-egress-block: the block was never started ($bin)" >&2; exit 1; }
  "$bin" check -cluster "$cluster" -dir "$dir"
  ;;
stop)
  [ -x "$bin" ] || exit 0
  "$bin" stop -cluster "$cluster" -dir "$dir"
  ;;
esac
