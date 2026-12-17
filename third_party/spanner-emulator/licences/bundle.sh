#!/usr/bin/env bash
# CloudBurrow (#2719): writes the patched Spanner emulator's licence bundle
# (licenses.txt) to standard output: the licence and notice files of the
# code the given Bazel targets link, not of everything the build fetched.
#
# Dockerfile.tail's compile stage runs it in the emulator's source tree,
# after `bazel build` of the same targets, with the same Bazel flags:
#
#   bundle.sh <dir of this script> <bazel flags...> -- <target>...
#
# Google's emulator Dockerfile collects every LICENSE and COPYING file under
# bazel-src/external, so its bundle also held the GPL texts of build-only
# tools (GNU m4, Make, Bison, pkg-config's GLib, the JDKs of Bazel's Java
# toolchain, LZ4's programs/). Here the code a binary links is the source
# files of `bazel cquery --notool_deps 'deps(<targets>)'`: the dependency
# graph in the target configuration, without the tools the build runs. A
# repository's licence files are those in the directories that hold those
# source files or any of their ancestors up to the repository's root (so
# LZ4's lib/LICENSE and its root LICENSE, never programs/COPYING); the
# emulator's own tree is read the same way.
#
# Three corrections to the graph, each named below:
# - the Go standard library, which gateway_main links, comes from the Go
#   SDK through the Go toolchain, which --notool_deps leaves out: its
#   root LICENSE, and those of the packages it vendors, are added;
# - repositories reached only through a genrule's tool or Bazel's
#   build-info templates link none of their code (notlinked);
# - repositories whose archive's strip_prefix drops the upstream licence
#   get the upstream file from this directory, <repository's name>/LICENSE;
# - the emulator's own LICENSE, which its .dockerignore leaves out of the
#   build context, is the clone's, copied here by the build script.
#
# It fails, writing nothing usable, when a linked repository has no licence
# file and no copy here. scripts/spanner-emulator-binaries.sh then checks the
# bundle for GPL-family texts (tools/spannerlicences -check).
set -euo pipefail

here=$1
shift
flags=()
while [ $# -gt 0 ] && [ "$1" != "--" ]; do
  flags+=("$1")
  shift
done
[ "${1:-}" = "--" ] || { echo "bundle.sh: usage: bundle.sh <dir> <bazel flags...> -- <target>..." >&2; exit 2; }
shift
[ $# -gt 0 ] || { echo "bundle.sh: no targets" >&2; exit 2; }
expr=$(printf ' + %s' "$@")
expr=${expr# + }

src=$(pwd)

# A licence or notice file's name: LICENSE, LICENCE, COPYING, NOTICE or
# COPYRIGHT, alone or with a text suffix (LICENSE.txt, LICENSE.MIT,
# NOTICE.txt), never a source file such as protobuf's notices.h or ICU's
# license.html (the same text as its LICENSE).
licence_name='^(licen[cs]e|copying|notice|copyright)([.-](txt|md|rst|mit|bsd|apache|apache2|apache-2\.0))?$'

# notlinked: repositories in the target-configuration graph none of whose
# code is in the binaries, with why.
notlinked() {
  case "$1" in
    bazel_tools) echo "Bazel's build-info header templates and genrule-setup.sh" ;;
    *local_jdk) echo "the system JDK's java and jar, a genrule's tools" ;;
    aspect_bazel_lib~~toolchains~coreutils_*) echo "coreutils, a genrule's tool" ;;
    *) return 1 ;;
  esac
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The linked source files: external/<repository>/<path>, or a path in the
# emulator's own tree.
bazel cquery "${flags[@]}" --notool_deps "kind('source file', deps($expr))" \
  --output=starlark --starlark:expr='"\n".join([f.path for f in target.files.to_list()])' \
  2>"$work/cquery.log" > "$work/paths" || { cat "$work/cquery.log" >&2; exit 1; }
[ -s "$work/paths" ] || { echo "bundle.sh: cquery found no source files" >&2; exit 1; }
# The repositories, which the cquery has fetched if the build had not.
ext="$(bazel info "${flags[@]}" output_base 2>/dev/null)/external"
[ -d "$ext" ] || { echo "bundle.sh: no external repositories at $ext" >&2; exit 1; }

# The Go standard library: the Go SDK's root (rules_go's go_sdk repository).
sdk=$(cd "$ext" && ls -d *go_sdk 2>/dev/null | grep -E '(^|~)go_sdk$' || true)
[ "$(printf '%s\n' "$sdk" | grep -c .)" = 1 ] || { echo "bundle.sh: want one Go SDK repository in $ext, found: ${sdk:-none}" >&2; exit 1; }
echo "external/$sdk/src" >> "$work/paths"
# and the packages it vendors (src/vendor: golang.org/x/crypto, net, sys,
# text), which net/http and crypto/tls link; not src/cmd/vendor, the go
# command's own.
(cd "$ext" && find -L "$sdk/src/vendor" -type f -name LICENSE) | sed 's|^|external/|; s|/LICENSE$|/x|' >> "$work/paths"

# Every directory holding a linked source file, and its ancestors within
# its repository, as <repository>\t<directory relative to it>; the
# emulator's own tree is repository ".".
awk -F/ '
  {
    if ($1 == "external") { repo = $2; start = 3 } else { repo = "."; start = 1 }
    dir = ""
    print repo "\t."
    for (i = start; i < NF; i++) {
      dir = (dir == "" ? $i : dir "/" $i)
      print repo "\t" dir
    }
  }' "$work/paths" | sort -u > "$work/dirs"

: > "$work/files"
while IFS=$'\t' read -r repo dir; do
  if [ "$repo" = . ]; then base="$src"; else base="$ext/$repo"; fi
  [ -d "$base/$dir" ] || continue
  for f in "$base/$dir"/* "$base/$dir"/.[!.]*; do
    [ -f "$f" ] || continue
    name=$(basename "$f")
    printf '%s\n' "$name" | grep -qiE "$licence_name" || continue
    rel="$dir/$name"
    rel=${rel#./}
    printf '%s\t%s\t%s\n' "$repo" "$rel" "$f" >> "$work/files"
  done
done < "$work/dirs"

# The emulator's own LICENSE, which its .dockerignore keeps out of the
# build context: scripts/spanner-emulator-binaries.sh copies the clone's
# into this directory as cloud-spanner-emulator/LICENSE.
missing=0
: > "$work/supplements"
if ! grep -qE "^\.	[^/]+	" "$work/files"; then
  if [ -f "$here/cloud-spanner-emulator/LICENSE" ]; then
    printf '%s\t%s\t%s\n' . LICENSE "$here/cloud-spanner-emulator/LICENSE" >> "$work/files"
  else
    echo "bundle.sh: no LICENSE for the emulator's own code ($here/cloud-spanner-emulator/LICENSE)" >&2
    missing=1
  fi
fi

# Each external repository: its files, a copy from here, or a reason it
# links nothing.
for repo in $(cut -f1 "$work/dirs" | sort -u | grep -v '^\.$'); do
  if why=$(notlinked "$repo"); then
    grep -v "^$repo	" "$work/files" > "$work/files.new" || true
    mv "$work/files.new" "$work/files"
    echo "bundle.sh: $repo links no code ($why); not bundled" >&2
    continue
  fi
  grep -q "^$repo	" "$work/files" && continue
  # its apparent name: icu for googlesql~~googlesql_http_archive_deps~icu,
  # lz4 for lz4~
  name=${repo%%~}
  name=${name##*~}
  if [ -f "$here/$name/LICENSE" ]; then
    printf '%s\t%s\t%s\n' "$repo" "$name/LICENSE" "$here/$name/LICENSE" >> "$work/supplements"
    continue
  fi
  echo "bundle.sh: the binaries link $repo, which has no licence file; add its upstream licence as third_party/spanner-emulator/licences/$name/LICENSE" >&2
  missing=1
done
[ "$missing" = 0 ] || exit 1

# section <header> <file>: the bundle's format, as Google's Dockerfile
# writes it; a file without a final newline gets one.
section() {
  echo "----"
  echo "$1"
  echo "----"
  cat "$2"
  [ -z "$(tail -c1 "$2")" ] || echo
}
{
  sort -t$'\t' -k1,1 -k2,2 "$work/files" | while IFS=$'\t' read -r repo rel f; do
    if [ "$repo" = . ]; then section "cloud-spanner-emulator/$rel" "$f"; else section "external/$repo/$rel" "$f"; fi
  done
  sort "$work/supplements" | while IFS=$'\t' read -r repo rel f; do
    section "external/$repo/LICENSE (upstream's, which the archive's strip_prefix drops: third_party/spanner-emulator/licences/$rel)" "$f"
  done
}
