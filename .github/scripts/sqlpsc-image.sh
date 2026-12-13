#!/usr/bin/env bash
# sqlpsc-image.sh: the Cloud SQL PSC connectors' test image
# (test/compat/testdata/sqlpscconnectors, #2348: Google's Java, Python and
# Node.js Cloud SQL connectors, which TestCloudSQLConnectorsPSCJavaPython-
# Node{Postgres,MySQL}2348 run on a VM in a chroot of it), built once a run
# by ci.yml's sqlpsc-image job and loaded by the compat parts that run one
# of those tests (compat_part_sqlpsc, #2806). Each such part built it inside
# the test before: Maven, pip and npm installs and a jlink, one to three
# minutes on a runner, and main run 49089741994's sqlreplicas 2/21 stalled
# after pip's downloads and was stopped at the build's 6 minutes. Its tag is
# the one test/compat's sqlPSCConnectorsRootFS computes (the directory's
# files, by name: "<name>\0<size>\0<bytes>", SHA-256, 12 hex digits), so
# compat.test finds it loaded; test/repo's TestSQLPSCImageIsPrebuiltAndLoaded
# holds the two to each other.
#
#   sqlpsc-image.sh tag
#   sqlpsc-image.sh build [<dir>]   build it (3 tries); with <dir>, save it
#                                   there as sqlpsc-image.tar.zst
#   sqlpsc-image.sh load <dir>      load <dir>/sqlpsc-image.tar.zst
#
# Nothing here falls back: a build that fails three times fails the job, and
# a load that fails fails the part, naming the image. In CI the test does
# not build it either (CLOUDBURROW_REQUIRE_PREBUILT_SQLPSC_IMAGE): a part
# without the image fails at once rather than spend its minutes building.
set -euo pipefail

dir=test/compat/testdata/sqlpscconnectors
archive=sqlpsc-image.tar.zst

tag() {
  local f
  # Byte order, as Go's sort.Strings; dot files too, as os.ReadDir lists.
  (
    export LC_ALL=C
    shopt -s dotglob nullglob
    for f in "$dir"/*; do
      printf '%s\0%d\0' "${f##*/}" "$(wc -c < "$f" | tr -d ' ')"
      cat "$f"
    done
  ) | sha256sum | cut -c1-12 | sed 's/^/cloudburrow-compat-sqlpscconnectors:/'
}

# errors <log>: the lines that say why a build failed.
errors() {
  echo "== the PSC connectors image's build failed; its error lines:"
  grep -nE 'ERROR|[Ee]rror:|ERR!|FAILED|BUILD FAILURE|Could not|returned a non-zero code|exit code' "$1" | tail -40 || true
  echo "== the build log's last lines:"
  tail -25 "$1"
}

build() {
  local image log n=0
  image=$(tag)
  log=$(mktemp)
  # Three tries of at most 220 s each: a build takes one to three minutes,
  # and a registry stalled past that is the usual failure. BuildKit keeps
  # the layers a try finished, so the next resumes after them. With the
  # sleeps, at most about 12 minutes, inside the job's 15.
  until timeout 220 docker build --progress=plain -t "$image" "$dir" >"$log" 2>&1; do
    n=$((n + 1))
    errors "$log"
    if [ "$n" -ge 3 ]; then
      echo "::error title=PSC connectors image::the Cloud SQL PSC connectors image ($image) did not build in $n tries; the error lines are above"
      return 1
    fi
    echo "== $(date -u +%T) building the PSC connectors image again (try $((n + 1)) of 3)"
    sleep $((n * 15))
  done
  rm -f "$log"
  echo "== $(date -u +%T) built $image $(docker image inspect --format '{{.Id}}' "$image")"
}

cmd=${1:-}
case "$cmd" in
  tag) tag ;;
  build)
    build
    if [ -n "${2:-}" ]; then
      mkdir -p "$2"
      docker save "$(tag)" | zstd -T0 -3 -q -o "$2/$archive"
      ls -l "$2/$archive"
    fi
    ;;
  load)
    [ $# -eq 2 ] || { echo "usage: sqlpsc-image.sh load <dir>" >&2; exit 2; }
    f=$2/$archive
    image=$(tag)
    if [ ! -s "$f" ]; then
      echo "::error title=PSC connectors image::no $f: the sqlpsc-image job's compat-sqlpsc-image artifact did not download; re-run that job (Cloud SQL PSC connectors image) and this part"
      exit 1
    fi
    if ! zstd -dc -q "$f" | docker load -q; then
      echo "::error title=PSC connectors image::$f did not load into Docker"
      exit 1
    fi
    if ! docker image inspect "$image" >/dev/null 2>&1; then
      echo "::error title=PSC connectors image::$f loaded, but not as $image: the sqlpsc-image job built another revision of test/compat/testdata/sqlpscconnectors"
      exit 1
    fi
    rm -f "$f"
    echo "== $(date -u +%T) loaded $image $(docker image inspect --format '{{.Id}}' "$image")"
    ;;
  *) echo "usage: sqlpsc-image.sh tag|build [<dir>]|load <dir>" >&2; exit 2 ;;
esac
