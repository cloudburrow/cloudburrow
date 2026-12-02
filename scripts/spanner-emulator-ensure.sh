#!/bin/sh
# spanner-emulator-ensure.sh: make build's step for the patched Spanner
# emulator the CLI embeds (#2029, #2392). Without the archive in
# internal/spannerimage/bin, `up` runs Google's stock emulator image, and
# everything CloudBurrow's emulator patches fix fails with the emulator's
# own errors; so make build no longer builds without it unless asked to.
#
#   spanner-emulator-ensure.sh -arch amd64|arm64|"" -mode fetch|optional [-out <dir>] [-repo <owner/name>]
#
# -arch is the node architecture (make's SPANNER_ARCH, the Docker server's);
# empty means this machine's. -out defaults to internal/spannerimage/bin,
# -repo to cloudburrow/cloudburrow.
#
# With the archive for this checkout's version (scripts/spanner-emulator-binaries.sh
# -version) and -arch already in place (fetched, built by make
# spanner-binaries, or put there by a CI job), it says so and exits 0.
# Otherwise:
#   -mode fetch     runs scripts/spanner-emulator-fetch.sh, which downloads
#                   the build third_party/spanner-emulator/prebuilt.json pins
#                   and checks its SHA-256; when that fails, it exits 1 with
#                   the exact fetch command and how to build without it.
#   -mode optional  warns, naming the archive and the fetch command, and
#                   exits 0: the CLI embeds none and `up` runs Google's image,
#                   saying so. make build's default in GitHub Actions, whose
#                   jobs place the archive themselves (ci.yml's build job,
#                   release.yml) or deliberately run without it.
# Exit status: 0 in place, fetched, or optional; 1 not in place and not
# fetched; 2 a usage error.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
out="$root/internal/spannerimage/bin"
arch=""
mode=""
repo="cloudburrow/cloudburrow"
while [ $# -gt 0 ]; do
  case "$1" in
    -arch) arch="${2:-}"; shift 2 ;;
    -mode) mode="${2:-}"; shift 2 ;;
    -out) out="${2:-}"; shift 2 ;;
    -repo) repo="${2:-}"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
case "$mode" in
  fetch|optional) ;;
  *) echo "-mode fetch or -mode optional is required (make build SPANNER_EMULATOR=fetch|optional)" >&2; exit 2 ;;
esac
if [ -z "$arch" ]; then
  case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64|amd64) arch=amd64 ;;
    *) arch=$(uname -m) ;;
  esac
fi
case "$arch" in
  amd64|arm64) ;;
  *) echo "spanner: no patched Spanner emulator is built for linux/$arch; up runs Google's stock emulator" >&2; exit 0 ;;
esac

version=$(bash "$root/scripts/spanner-emulator-binaries.sh" -version)
name="spanner-emulator-$version-linux-$arch.tar.gz"
rel="internal/spannerimage/bin/$name"
fetch="sh scripts/spanner-emulator-fetch.sh -arch $arch -repo $repo"
if [ -s "$out/$name" ]; then
  echo "spanner: embedding the patched Spanner emulator $version (linux/$arch, $rel)"
  exit 0
fi

if [ "$mode" = optional ]; then
  cat >&2 <<EOF
warning: spanner: $rel is not in place, so this CLI embeds no patched Spanner
  emulator and \`up\` will run Google's stock emulator image (it says so, and
  \`cloudburrow status\` shows "STOCK"). To embed it, run
    $fetch
  and build again.
EOF
  exit 0
fi

echo "spanner: fetching the pinned patched Spanner emulator $version (linux/$arch) into $rel"
status=0
sh "$root/scripts/spanner-emulator-fetch.sh" -arch "$arch" -out "$out" -repo "$repo" || status=$?
if [ "$status" = 0 ] && [ -s "$out/$name" ]; then
  exit 0
fi
cat >&2 <<EOF

error: make build: the patched Spanner emulator $rel
  is not in place, and fetching it failed (scripts/spanner-emulator-fetch.sh exit status $status).
  Without it, \`up\` runs Google's stock Spanner emulator, and every CloudBurrow emulator
  patch (GQL ORDER BY, PROPERTY_EXISTS, ANY CHEAPEST, PostgreSQL placements and roles,
  placement routing, graphs in named schemas) fails with the emulator's own errors.
  Fetch it (needs gh signed in to GitHub, jq, tar):
    $fetch
  then run make build again. Or build it from source (hours): make spanner-binaries
  Or build without it, deliberately (up then warns and runs the stock emulator):
    make build SPANNER_EMULATOR=optional
EOF
exit 1
