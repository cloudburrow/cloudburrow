#!/usr/bin/env bash
# remote-compute-standin.sh: start the stand-in remote compute host for
# `up --compute ssh://` (#2209) and its tests (docs/remote-compute.md).
#
# Builds testdata/remotehost (docker:27.5.1-dind by digest, plus Alpine's
# OpenSSH), runs it --privileged with its sshd on 127.0.0.1:<port> only,
# makes a throwaway bootstrap key in <dir> standing in for the user's own
# agent and config, and authorizes it in the stand-in. With an instance
# name it also makes that instance's own CloudBurrow key, where `up` looks
# for it, already authorized, so `up` signs in with it alone.
#
# Usage: scripts/remote-compute-standin.sh <dir> <port> [<state-dir> <instance>]
# Prints the CLOUDBURROW_TEST_REMOTE_* variables and the container's and
# image's IDs, for eval. Remove both by ID when done (the script prints the
# commands); the stand-in's Docker volume goes with `docker rm -v`.
#
# With REMOTEHOST_INTERNAL=1 the stand-in has no route off the machine
# (#2641): it runs on a network of its own made with `docker network create
# --internal`, so neither its Docker nor its kind nodes can pull an image
# or reach anything else outside, and its sshd is published on
# 127.0.0.1:<port> by a relay container (the pinned busybox's nc, which
# forwards that one port) on the default bridge and that network. A test
# against it then fails on anything the host would have downloaded, which
# is what `cloudburrow prefetch --compute` stores and loads beforehand.
# The relay's container and the network are printed as "# container" and
# "# network" lines, for removal by ID and name. Its Docker uses the
# containerd image store, as a provisioned VM's Docker 29 does, where
# `docker load` keeps the cache's digest references
# (testdata/remotehost/entrypoint.sh). With REMOTEHOST_NETWORK naming
# one, the internal network is that one, made by the first stand-in that
# names it and shared by the others: two stand-ins that copy to each other
# directly (internal/remotecompute's direct copy, which dials the other
# host's own address) are on one network, and still on no route off the
# machine. An existing network of that name that is not internal is
# refused.
set -euo pipefail

dir=${1:?usage: remote-compute-standin.sh <dir> <port> [<state-dir> <instance>]}
port=${2:?usage: remote-compute-standin.sh <dir> <port> [<state-dir> <instance>]}
state=${3:-}
instance=${4:-}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$dir"
chmod 700 "$dir"
dir=$(cd "$dir" && pwd)
name="cb-remotehost-$port"

image=$(docker build -q "$root/testdata/remotehost")
if [ "${REMOTEHOST_INTERNAL:-}" = 1 ]; then
  net=${REMOTEHOST_NETWORK:-$name-internal}
  if internal=$(docker network inspect -f '{{.Internal}}' "$net" 2>/dev/null); then
    [ "$internal" = true ] || { echo "remote-compute-standin.sh: the network $net is not --internal" >&2; exit 1; }
  else
    docker network create --internal "$net" >/dev/null
  fi
  container=$(docker run -d --privileged --name "$name" --network "$net" -e REMOTEHOST_CONTAINERD_STORE=1 "$image")
  # The relay: on the default bridge, where -p publishes, and on the
  # stand-in's network, where it reaches the stand-in's sshd by name.
  relay_image="busybox:$(jq -er '.components.realTools.busybox.version' "$root/dependencies.json")@$(jq -er '.components.realTools.busybox.digest' "$root/dependencies.json")"
  docker image inspect "$relay_image" >/dev/null 2>&1 || docker pull -q "$relay_image" >/dev/null
  relay=$(docker create --name "$name-relay" -p "127.0.0.1:$port:22" "$relay_image" nc -lk -p 22 -e nc "$name" 22)
  docker network connect "$net" "$relay"
  docker start "$relay" >/dev/null
fi
[ -n "${container:-}" ] || container=$(docker run -d --privileged --name "$name" -p "127.0.0.1:$port:22" "$image")

if [ ! -f "$dir/bootstrap" ]; then
  ssh-keygen -q -t ed25519 -N '' -C cloudburrow-standin-bootstrap -f "$dir/bootstrap"
fi
keys=$(cat "$dir/bootstrap.pub")
if [ -n "$state" ] && [ -n "$instance" ]; then
  kdir="$state/$instance/remote/cb_at_127.0.0.1_$port"
  mkdir -p "$kdir"
  chmod 700 "$state" "$state/$instance" "$state/$instance/remote" "$kdir"
  if [ ! -f "$kdir/id_ed25519" ]; then
    ssh-keygen -q -t ed25519 -N '' -C "cloudburrow-$instance" -f "$kdir/id_ed25519"
  fi
  echo "ssh://cb@127.0.0.1:$port" > "$kdir/id_ed25519.authorized"
  chmod 600 "$kdir"/*
  keys="$keys
$(cat "$kdir/id_ed25519.pub")"
fi
for _ in $(seq 1 30); do
  docker exec "$container" docker version >/dev/null 2>&1 && break
  sleep 1
done
printf '%s\n' "$keys" | docker exec -i "$container" sh -c \
  'cat > /home/cb/.ssh/authorized_keys && chown cb:cb /home/cb/.ssh/authorized_keys && chmod 600 /home/cb/.ssh/authorized_keys'

echo "export CLOUDBURROW_TEST_REMOTE_HOST='ssh://cb@127.0.0.1:$port'"
echo "export CLOUDBURROW_TEST_REMOTE_BOOTSTRAP_KEY='$dir/bootstrap'"
echo "export CLOUDBURROW_TEST_REMOTE_STANDIN='$name'"
echo "# container $container, image $image"
if [ -n "${relay:-}" ]; then
  echo "# container $relay, image $relay_image"
  echo "# network $net"
  echo "# when done: docker rm -f -v $container $relay; docker network rm $net; docker rmi $image; and delete $dir"
else
  echo "# when done: docker rm -f -v $container; docker rmi $image; and delete $dir"
fi
