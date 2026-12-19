#!/usr/bin/env bash
# kind-node-image.sh: the pinned kind node image (config.DefaultNodeImage),
# stored once a run by the kind-node-image job and handed to the jobs that
# start kind clusters as the run's kind-node-image-<digest> artifact, so
# none of them has `kind create cluster` or `cloudburrow prefetch` pull it
# from Docker Hub (#3244; docs/ci.md, "The kind node image, once a run").
#
#   kind-node-image.sh ref           prints the pinned reference
#   kind-node-image.sh name          prints the artifact's name,
#                                    kind-node-image-<the pin's sha256>
#   kind-node-image.sh path <dir>    prints where <dir> keeps the archive:
#                                    <dir>/images/<the ref as a file name>.tar,
#                                    as tools/sampleimage -node-image and
#                                    `cloudburrow prefetch` keep it
#   kind-node-image.sh check <dir>   checks the archive by digest: its
#                                    index.json names the pinned reference
#                                    and points at the pinned digest, and
#                                    that blob's SHA-256 is the digest
#   kind-node-image.sh load <dir>    check, then docker load it, confirm
#                                    Docker resolves the pinned reference,
#                                    and tag it as the pin's tag
#                                    (kindest/node:v1.36.4) too, which the
#                                    cluster package's integration tests name
#
# Why: main run 50421065300's on-demand node images (workloads) needed one
# registry.k8s.io image, started a throwaway kind cluster for it, and kind
# pulled the 1 GB node image from Docker Hub itself, which took the step's
# whole 4 minutes. The 25 instance-images shards pulled it too, each run.
# docker load checks every blob against its digest as containerd imports
# it; check verifies the index the reference resolves to.
set -euo pipefail

usage="usage: kind-node-image.sh ref|name|path <dir>|check <dir>|load <dir>"
root=$(cd "$(dirname "$0")/../.." && pwd)

ref=$(sed -n 's/^const DefaultNodeImage = "\(kindest\/node:[^"@]*@sha256:[0-9a-f]\{64\}\)"$/\1/p' "$root/internal/config/config.go")
if [ -z "$ref" ]; then
  echo "::error title=kind node image::no pinned DefaultNodeImage (kindest/node:<tag>@sha256:<digest>) in internal/config/config.go" >&2
  exit 1
fi
digest=${ref#*@sha256:}
repo_tag=${ref%@*}

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum | cut -d' ' -f1; else shasum -a 256 | cut -d' ' -f1; fi
}

# The archive's file name, as internal/prefetch's fileName makes it.
archive() {
  printf '%s/images/%s.tar\n' "$1" "$(printf '%s' "$ref" | sed -E 's/[^A-Za-z0-9._-]+/_/g; s/^_+//; s/_+$//')"
}

check() {
  local a got name
  a=$(archive "$1")
  if [ ! -s "$a" ]; then
    echo "::error title=kind node image::$a is missing (the run's $(name) artifact, from the kind-node-image job)" >&2
    exit 1
  fi
  # The name prefetch.Name gives it: docker.io/kindest/node@sha256:<digest>.
  name="docker.io/${repo_tag%:*}@sha256:$digest"
  if ! tar -xOf "$a" index.json | jq -e --arg d "sha256:$digest" --arg n "$name" \
    '[.manifests[] | select(.digest == $d and .annotations["io.containerd.image.name"] == $n)] | length == 1' >/dev/null; then
    echo "::error title=kind node image::$a does not name $name at the pinned digest sha256:$digest in its index.json" >&2
    exit 1
  fi
  got=$(tar -xOf "$a" "blobs/sha256/$digest" | sha256)
  if [ "$got" != "$digest" ]; then
    echo "::error title=kind node image::$a's blob sha256:$digest has SHA-256 $got" >&2
    exit 1
  fi
  echo "kind-node-image: $a holds $ref, checked by digest ($(du -h "$a" | cut -f1))" >&2
}

name() {
  echo "kind-node-image-$digest"
}

cmd=${1:-}
case $cmd in
ref)
  [ $# -eq 1 ] || { echo "$usage" >&2; exit 2; }
  echo "$ref"
  ;;
name)
  [ $# -eq 1 ] || { echo "$usage" >&2; exit 2; }
  name
  ;;
path)
  [ $# -eq 2 ] || { echo "$usage" >&2; exit 2; }
  archive "$2"
  ;;
check)
  [ $# -eq 2 ] || { echo "$usage" >&2; exit 2; }
  check "$2"
  ;;
load)
  [ $# -eq 2 ] || { echo "$usage" >&2; exit 2; }
  check "$2"
  start=$(date +%s)
  if ! docker image inspect "$ref" >/dev/null 2>&1; then
    docker load --quiet --input "$(archive "$2")" >&2
  fi
  if ! docker image inspect --format '{{.Id}}' "$ref" >/dev/null; then
    echo "::error title=kind node image::loaded $(archive "$2"), but Docker does not resolve $ref (the archive is for Docker's containerd image store)" >&2
    exit 1
  fi
  docker tag "$ref" "$repo_tag"
  echo "kind-node-image: Docker holds $ref (and $repo_tag), loaded in $(($(date +%s) - start)) s" >&2
  ;;
*)
  echo "$usage" >&2
  exit 2
  ;;
esac
