#!/usr/bin/env bash
# tools-image.sh: the compat tools image (test/compat/testdata/tools, #2174),
# built once a run by ci.yml's tools-image job and loaded by each compat
# part (#2621). Every part built it itself before, fetching Terraform,
# OpenTofu and three provider zips of about 100 MB each from
# releases.hashicorp.com and GitHub: main run 49052439799 failed
# sqlreplicas 7/21 and 17/21 on one of those downloads, with the error cut
# from the log by a tail -30. Its tag is the Dockerfile's hash, as
# test/compat's toolsImage computes it, so compat.test finds it built.
#
#   tools-image.sh tag
#   tools-image.sh build [<dir>]   build it (3 tries); with <dir>, save it
#                                  there as tools-image.tar.zst
#   tools-image.sh load <dir>      load <dir>/tools-image.tar.zst, or build
#                                  it here when that fails (a warning)
#
# A failed build prints the build's error lines (ERROR, curl, sha256sum,
# FAILED), wherever they are in its log, then the log's tail.
set -euo pipefail

dockerfile=test/compat/testdata/tools/Dockerfile
tag() { echo "cloudburrow-compat-tools:$(sha256sum "$dockerfile" | cut -c1-12)"; }

# errors <log>: the lines that say why a build failed.
errors() {
  echo "== the tools image's build failed; its error lines:"
  grep -nE 'ERROR|[Ee]rror:|curl: \([0-9]+\)|sha256sum|FAILED|did not match|No such file|returned a non-zero code|exit code' "$1" | tail -40 || true
  echo "== the build log's last lines:"
  tail -15 "$1"
}

build() {
  local image log n=0
  image=$(tag)
  log=$(mktemp)
  # Three tries: a download cut short is the usual failure (the build
  # fetches nothing it does not check against a pinned SHA-256).
  until docker build --progress=plain --platform linux/amd64 -t "$image" -f "$dockerfile" "$(dirname "$dockerfile")" >"$log" 2>&1; do
    n=$((n + 1))
    errors "$log"
    if [ "$n" -ge 3 ]; then
      echo "::error title=Tools image::the tools image ($image) did not build in $n tries; the error lines are above"
      return 1
    fi
    echo "== $(date -u +%T) building the tools image again (try $((n + 1)) of 3)"
    sleep $((n * 15))
  done
  rm -f "$log"
  echo "== $(date -u +%T) built $image"
}

cmd=${1:-}
case "$cmd" in
  tag) tag ;;
  build)
    build
    if [ -n "${2:-}" ]; then
      mkdir -p "$2"
      docker save "$(tag)" | zstd -T0 -3 -q -o "$2/tools-image.tar.zst"
      ls -l "$2/tools-image.tar.zst"
    fi
    ;;
  load)
    [ $# -eq 2 ] || { echo "usage: tools-image.sh load <dir>" >&2; exit 2; }
    f=$2/tools-image.tar.zst
    if [ -s "$f" ] && zstd -dc -q "$f" | docker load -q && docker image inspect "$(tag)" >/dev/null 2>&1; then
      rm -f "$f"
      echo "== $(date -u +%T) loaded $(tag)"
      exit 0
    fi
    echo "::warning title=Tools image::the tools-image job's $(tag) did not load from $f; building it here"
    build
    ;;
  *) echo "usage: tools-image.sh tag|build [<dir>]|load <dir>" >&2; exit 2 ;;
esac
