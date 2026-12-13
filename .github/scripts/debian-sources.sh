#!/usr/bin/env bash
# debian-sources.sh: fetches the Debian source package of every Debian
# package installed in a container image, at exactly the installed version,
# from snapshot.debian.org, and checks each file (#2718). The release
# publishes the result beside each ghcr.io/cloudburrow/litert-lm image as
# that image's corresponding source: the image ships Debian's GNU C Library,
# GCC runtime and other GPL and LGPL binaries, and distributing them carries
# the duty to offer their source (NOTICE).
#
#   debian-sources.sh [--list-only] [--expect <manifest>] <out-dir> <dpkg-dir>...
#
# Each <dpkg-dir> is a copy of one platform's /var/lib/dpkg from the image:
# its status file (a Debian base) or its status.d/ (distroless), whichever
# the image has. Every package installed on any platform is counted once per
# source package and version; a binNMU's source version is its Source
# field's. Each source package's files (the .dsc and the tarballs it names)
# are listed by snapshot.debian.org's machine-readable API, downloaded by
# their SHA-1, checked against it, and then checked against the .dsc's own
# Checksums-Sha256, which must name every other file but one the archive
# keeps beside the source package: a tag2upload source's <source>_<version>
# .git.tar.xz (dgit's git history of it, which the .dsc does not name) is
# kept, checked against its SHA-1, and said so (#2742). <out-dir>
# receives <source>_<version>/ for each source package, PACKAGES.tsv (binary
# package, architecture, version, source, source version) and SHA256SUMS
# over every file. Any package whose source cannot be fetched and checked
# fails the script with an ::error naming it: nothing is published with a
# source missing. Downloads go through fetch-url.sh (docs/ci.md, "Bounded
# network calls").
#
# With --expect, the installed packages must be exactly the manifest's
# (deploy/litert-lm/runtime-packages.tsv: its first five columns, as
# PACKAGES.tsv's), or the script fails before fetching anything: the
# manifest records which packages are GPL or LGPL, and NOTICE describes it,
# so an image holding anything it does not list must not publish.
# --list-only stops after PACKAGES.tsv and that check, fetching nothing
# (litert-lm-image.yml checks each image it builds against the manifest).
set -euo pipefail

usage="usage: debian-sources.sh [--list-only] [--expect <manifest>] <out-dir> <dpkg-dir>..."
listonly=
if [ "${1:-}" = --list-only ]; then
  listonly=1
  shift
fi
expect=
if [ "${1:-}" = --expect ]; then
  [ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }
  expect=$2
  shift 2
  [ -f "$expect" ] || { echo "debian-sources.sh: no manifest $expect" >&2; exit 2; }
fi
[ $# -ge 2 ] || { echo "$usage" >&2; exit 2; }
out=$1
shift
here=$(cd "$(dirname "$0")" && pwd)
snapshot=${DEBIAN_SNAPSHOT_URL:-https://snapshot.debian.org}

fail() { echo "::error title=Debian source::$*" >&2; exit 1; }
sha() { shasum -a "$1" "$2" | cut -d' ' -f1; }

mkdir -p "$out"
[ -z "$(ls -A "$out")" ] || fail "$out is not empty"

# Every installed package, as package<TAB>arch<TAB>version<TAB>source<TAB>source version.
list=$(mktemp "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/debian-sources.XXXXXX")
trap 'rm -f "$list"' EXIT
for d in "$@"; do
  files=()
  [ -f "$d/status" ] && files+=("$d/status")
  if [ -d "$d/status.d" ]; then
    for f in "$d"/status.d/*; do
      case $f in *.md5sums) ;; *) files+=("$f") ;; esac
    done
  fi
  [ "${#files[@]}" -gt 0 ] || fail "$d has neither a status file nor status.d/: not a copy of /var/lib/dpkg"
  awk '
    function flush() {
      # A status file also lists removed packages whose configuration
      # remains; status.d/ stanzas have no Status and are all installed.
      if (pkg != "" && (status == "" || status ~ / installed$/)) {
        if (src == "") src = pkg
        if (srcver == "") srcver = ver
        printf "%s\t%s\t%s\t%s\t%s\n", pkg, arch, ver, src, srcver
      }
      pkg = arch = ver = src = srcver = status = ""
    }
    # Each status.d/ file is one stanza, with no blank line after it.
    FNR == 1 { flush() }
    /^$/ { flush(); next }
    /^Package:/ { pkg = $2 }
    /^Architecture:/ { arch = $2 }
    /^Version:/ { ver = $2 }
    /^Status:/ { status = $0 }
    /^Source:/ {
      src = $2
      if (match($0, /\(.*\)/)) srcver = substr($0, RSTART + 1, RLENGTH - 2)
    }
    END { flush() }
  ' "${files[@]}" >>"$list"
done
[ -s "$list" ] || fail "no installed package found in $*"
sort -u "$list" >"$out/PACKAGES.tsv"
if [ -n "$expect" ]; then
  want=$(grep -v '^#' "$expect" | grep . | cut -f1-5 | sort -u)
  if [ "$want" != "$(cat "$out/PACKAGES.tsv")" ]; then
    diff <(printf '%s\n' "$want") "$out/PACKAGES.tsv" >&2 || true
    fail "the image's Debian packages are not $expect's (< manifest, > image): regenerate the manifest and check NOTICE"
  fi
  echo "== the installed packages are exactly $expect's"
fi
[ -z "$listonly" ] || exit 0
echo "== $(wc -l <"$out/PACKAGES.tsv" | tr -d ' ') installed packages (all platforms), $(cut -f4,5 "$out/PACKAGES.tsv" | sort -u | wc -l | tr -d ' ') source packages"

# snapshot.debian.org's API takes the version URL-encoded (an epoch's ':',
# '+' and '~').
enc() { printf '%s' "$1" | jq -sRr @uri; }

cut -f4,5 "$out/PACKAGES.tsv" | sort -u | while IFS=$'\t' read -r src ver; do
  dir="$out/${src}_${ver#*:}"
  mkdir -p "$dir"
  info="$dir.srcfiles.json"
  "$here/fetch-url.sh" -m 120 "the file list of Debian source $src $ver" \
    "$snapshot/mr/package/$(enc "$src")/$(enc "$ver")/srcfiles?fileinfo=1" "$info" ||
    fail "snapshot.debian.org lists no source for $src $ver"
  n=0
  while read -r hash name; do
    case $name in */* | .* | "") fail "$src $ver: unexpected file name '$name'" ;; esac
    "$here/fetch-url.sh" -m 600 "Debian source $src $ver: $name" "$snapshot/file/$hash" "$dir/$name" ||
      fail "could not download $name of $src $ver"
    [ "$(sha 1 "$dir/$name")" = "$hash" ] || fail "$name of $src $ver does not match its SHA-1 $hash"
    n=$((n + 1))
  done < <(jq -r '.fileinfo | to_entries[] | "\(.key) \(.value[0].name)"' "$info")
  rm -f "$info"
  dsc=$(ls "$dir"/*.dsc 2>/dev/null || true)
  [ "$(printf '%s\n' "$dsc" | grep -c .)" -eq 1 ] || fail "$src $ver has $(printf '%s\n' "$dsc" | grep -c .) .dsc files, want 1"
  # The .dsc's Checksums-Sha256 names every other file, each with its sum.
  listed=$(awk '/^Checksums-Sha256:/ {on = 1; next} /^[^ ]/ {on = 0} on && NF == 3 {print $1, $3}' "$dsc")
  [ -n "$listed" ] || fail "$(basename "$dsc") has no Checksums-Sha256"
  while read -r sum name; do
    [ -f "$dir/$name" ] || fail "$src $ver: $(basename "$dsc") names $name, which snapshot.debian.org did not list"
    [ "$(sha 256 "$dir/$name")" = "$sum" ] || fail "$src $ver: $name does not match $(basename "$dsc")'s SHA-256"
  done <<<"$listed"
  # Any other file snapshot.debian.org lists must be a tag2upload git
  # tarball; anything else means the listing is not this source package's.
  for f in "$dir"/*; do
    name=$(basename "$f")
    [ "$f" != "$dsc" ] || continue
    if ! printf '%s\n' "$listed" | cut -d' ' -f2 | grep -qxF "$name"; then
      case $name in
        "${src}_${ver#*:}.git.tar.xz") echo "== $src $ver: keeping $name, the tag2upload git history the archive holds beside the source, checked by its SHA-1" ;;
        *) fail "$src $ver: snapshot.debian.org lists $name, which $(basename "$dsc") does not name" ;;
      esac
    fi
  done
  echo "== $src $ver: $n files, $(du -sk "$dir" | cut -f1) KB"
done

# Hash first, then write: the list must not include SHA256SUMS itself.
sums=$(cd "$out" && find . -type f ! -name SHA256SUMS | sed 's|^\./||' | LC_ALL=C sort | while read -r f; do shasum -a 256 "$f"; done)
printf '%s\n' "$sums" >"$out/SHA256SUMS"
echo "== $(du -sh "$out" | cut -f1) of Debian source in $out"
