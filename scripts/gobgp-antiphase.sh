#!/usr/bin/env bash
# gobgp-antiphase.sh: the reproduction of third_party/gobgp's patch 0001
# (main run 47643502032: Cloud Router's and the on-premises site's gobgpd
# both Idle for 5 minutes over an ESTABLISHED tunnel).
#
#   scripts/gobgp-antiphase.sh IMAGE [TRIALS] [A_GOBGPD B_GOBGPD]
#
# IMAGE is one with sh, gobgpd and gobgp: an on-premises site's
# (cloudburrow-onprem:<tag>, which a test with a site builds). Two
# containers on an --internal Docker network (no route out) run gobgpd as
# a Cloud Router speaker (a, AS 64530) and a site (b, AS 65097), with the
# neighbour settings both use (keepalive 20, hold 60, connect-retry 5,
# local-address). A_GOBGPD and B_GOBGPD, linux binaries for the Docker
# host's architecture, replace each side's gobgpd (e.g. one built from
# upstream v3.37.0 and one with the patches applied). Each trial waits for
# the session, disables b's peer for 8 s plus a random 0-7 s, enables it,
# and times the session's return. Upstream gobgpd on both sides stays Idle
# for minutes in about a third of the trials, each side closing the
# other's connections ("Closed an accepted connection") in antiphase; with
# the patch on either side every trial returns within one retry cycle (7
# s). It exits 1 if a trial took 30 s or more. Its containers and network
# are removed on exit.
set -u
img=${1:?usage: $0 IMAGE [TRIALS] [A_GOBGPD B_GOBGPD]}
trials=${2:-10}
bin_a=${3:-}
bin_b=${4:-}
net=cb-gobgp-antiphase-$$
dir=$(mktemp -d)
cleanup() {
  docker rm -f -v "$net-a" "$net-b" >/dev/null 2>&1
  docker network rm "$net" >/dev/null 2>&1
  rm -f "$dir"/a.toml "$dir"/b.toml
  rmdir "$dir" 2>/dev/null
}
trap cleanup EXIT
docker network create --internal --subnet 10.77.0.0/24 "$net" >/dev/null || exit 1
for n in a b; do
  if [ "$n" = a ]; then me=10.77.0.11 peer=10.77.0.12 as=64530 pas=65097 bin=$bin_a
  else me=10.77.0.12 peer=10.77.0.11 as=65097 pas=64530 bin=$bin_b; fi
  printf '[global.config]\n  as = %d\n  router-id = "%s"\n[[neighbors]]\n  [neighbors.config]\n    neighbor-address = "%s"\n    peer-as = %d\n  [neighbors.timers.config]\n    keepalive-interval = 20\n    hold-time = 60\n    connect-retry = 5\n  [neighbors.transport.config]\n    local-address = "%s"\n' \
    "$as" "$me" "$peer" "$pas" "$me" > "$dir/$n.toml"
  docker run -d --name "$net-$n" --network "$net" --ip "$me" --entrypoint sleep "$img" infinity >/dev/null || exit 1
  docker cp "$dir/$n.toml" "$net-$n:/etc/gobgpd-antiphase.toml" || exit 1
  [ -z "$bin" ] || docker cp "$bin" "$net-$n:/usr/bin/gobgpd" || exit 1
  docker exec -d "$net-$n" sh -c 'gobgpd -f /etc/gobgpd-antiphase.toml -t toml --api-hosts 127.0.0.1:50051 > /var/log/gobgpd.log 2>&1'
done
up() { docker exec "$net-a" gobgp neighbor 2>/dev/null | grep -q Establ && docker exec "$net-b" gobgp neighbor 2>/dev/null | grep -q Establ; }
worst=0
for i in $(seq 1 "$trials"); do
  t0=$(date +%s)
  until up; do
    sleep 1
    [ $(( $(date +%s) - t0 )) -lt 300 ] || { echo "trial $i: no session to start from after 300 s"; exit 1; }
  done
  docker exec "$net-b" gobgp neighbor 10.77.0.11 disable >/dev/null
  sleep 8
  sleep "$(awk -v s="$(date +%s)$i" 'BEGIN { srand(s); printf "%.1f", rand() * 7 }')"
  docker exec "$net-b" gobgp neighbor 10.77.0.11 enable >/dev/null
  t0=$(date +%s)
  until up || [ $(( $(date +%s) - t0 )) -ge 120 ]; do sleep 0.5; done
  took=$(( $(date +%s) - t0 ))
  echo "trial $i: the session is back after ${took} s"
  [ "$took" -le "$worst" ] || worst=$took
done
echo "slowest: ${worst} s"
[ "$worst" -lt 30 ]
