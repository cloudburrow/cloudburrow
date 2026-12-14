#!/bin/sh
# spanner-emulator-fetch.sh: downloads the prebuilt, pinned patched Spanner
# emulator (#2029) for one architecture and checks it, for release.yml's
# spanner-emulator job (#2332) and ci.yml's build job (#2336). Neither ever
# builds it (hours of Bazel an architecture): spanner-emulator-publish.yml
# builds it once per version and publishes it as this repository's release
# spanner-emulator-<version>, and third_party/spanner-emulator/prebuilt.json
# pins that release and each archive's SHA-256.
#
#   spanner-emulator-fetch.sh -arch amd64|arm64 [-out <dir>] [-repo <owner/name>]
#
# -out defaults to internal/spannerimage/bin, -repo to $GITHUB_REPOSITORY.
# It writes <dir>/spanner-emulator-<version>-linux-<arch>.tar.gz and
# <dir>/SHA256SUMS-<arch>, and fails unless prebuilt.json pins the version
# this checkout's sources.json and patches give
# (scripts/spanner-emulator-binaries.sh -version) and a SHA-256 for <arch>,
# the release holds the archive, the archive has that SHA-256, and it holds
# exactly emulator_main, gateway_main and licenses.txt.gz. Never a fallback to
# a build of its own, a cache, or an unpinned file.
#
# Exit status: 0 fetched and checked; 3 no build is pinned for this checkout
# (an empty sum, or a version other than this checkout's: run
# spanner-emulator-publish.yml and copy its release's prebuilt.json over
# the pin); 2 a usage error; 1 anything else (no such release or archive, a
# sum or contents that do not match). Needs curl, bash, jq, tar and
# sha256sum or shasum.
#
# The archive comes from the release's plain download URL,
# https://github.com/<repo>/releases/download/<tag>/<archive>
# ($SPANNER_RELEASE_BASE in place of https://github.com in the tests), not
# the REST API: no token, and no call that counts against GITHUB_TOKEN's
# 1,000 REST requests an hour for the repository, which gh release
# download's lookups spent with the run's other jobs (the Landing 217 PR
# run's build job; main run 49198198654; docs/ci.md, "Artifacts without
# the REST API"). The pinned SHA-256 is what makes the file the build, as
# before. The download goes through .github/scripts/bounded.sh, bounded at
# SPANNER_FETCH_SECONDS (300) a try and tried again when it runs out of
# time; curl itself retries a transient failure (a 5xx, a 429, a reset),
# and a 404 is the archive missing from the release.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
pin="$root/third_party/spanner-emulator/prebuilt.json"
out="$root/internal/spannerimage/bin"
arch=""
repo="${GITHUB_REPOSITORY:-}"
while [ $# -gt 0 ]; do
  case "$1" in
    -arch) arch="${2:-}"; shift 2 ;;
    -out) out="${2:-}"; shift 2 ;;
    -repo) repo="${2:-}"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
case "$arch" in
  amd64|arm64) ;;
  *) echo "-arch amd64 or -arch arm64 is required" >&2; exit 2 ;;
esac
if [ -z "$repo" ]; then
  echo "-repo <owner/name> is required outside GitHub Actions" >&2
  exit 2
fi

fail() { # fail <status> <title> <message>
  echo "::error title=$2::$3"
  exit "$1"
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

version=$(bash "$root/scripts/spanner-emulator-binaries.sh" -version)
pinned=$(jq -r .version "$pin")
tag=$(jq -r .release "$pin")
sum=$(jq -r --arg a "$arch" '.sha256[$a] // ""' "$pin")
rel=third_party/spanner-emulator/prebuilt.json
if [ "$pinned" != "$version" ] || [ "$tag" != "spanner-emulator-$version" ]; then
  fail 3 "Spanner emulator not pinned" "$rel pins $pinned ($tag), but this checkout's patches are $version: run spanner-emulator-publish.yml on this commit and copy its release's prebuilt.json over $rel"
fi
if ! printf '%s\n' "$sum" | grep -Eqx '[0-9a-f]{64}'; then
  fail 3 "Spanner emulator not pinned" "$rel pins no SHA-256 for linux/$arch (no build of $version is published yet): run spanner-emulator-publish.yml and copy its release's prebuilt.json over $rel"
fi

archive="spanner-emulator-$version-linux-$arch.tar.gz"
mkdir -p "$out"
cd "$out"
rm -f "$archive" "SHA256SUMS-$arch" ".$archive.code"
url="${SPANNER_RELEASE_BASE:-https://github.com}/$repo/releases/download/$tag/$archive"
if ! bash "$root/.github/scripts/bounded.sh" -q -t 3 -m "${SPANNER_FETCH_SECONDS:-300}" "$archive of the release $tag" -- \
  curl -sSL --fail --connect-timeout 20 --retry 4 --retry-delay 5 -o "$archive" -w '%{http_code}' "$url" > ".$archive.code"; then
  code=$(tail -c 3 ".$archive.code" 2>/dev/null || true)
  rm -f "$archive" ".$archive.code"
  if [ "$code" = 404 ]; then
    fail 1 "Spanner emulator missing" "$archive is not in the release $tag of $repo ($url: 404)"
  fi
  fail 1 "Spanner emulator download failed" "$archive of the release $tag of $repo could not be downloaded from $url (HTTP ${code:-no answer}; the lines above say why)"
fi
rm -f ".$archive.code"
echo "$sum  $archive" > "SHA256SUMS-$arch"
if ! sha256 -c "SHA256SUMS-$arch"; then
  rm -f "$archive"
  fail 1 "Spanner emulator sum mismatch" "$archive in $tag is not the build $rel pins ($sum)"
fi
got=$(tar -tzf "$archive" | sort | paste -sd' ' -)
if [ "$got" != "emulator_main gateway_main licenses.txt.gz" ]; then
  rm -f "$archive"
  fail 1 "Spanner emulator contents" "$archive holds $got, want emulator_main gateway_main licenses.txt.gz"
fi
ls -l "$archive" "SHA256SUMS-$arch"
