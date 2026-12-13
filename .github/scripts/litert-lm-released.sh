#!/usr/bin/env bash
# litert-lm-released.sh: the litert-lm images released before the distroless
# base whose Debian source litert-lm-released-sources.yml publishes (#2742),
# read from deploy/litert-lm/released-images.tsv.
#
#   litert-lm-released.sh <tags>
#
# <tags> is "all" (every published image the file lists) or release tags
# separated by spaces or commas. Prints one line, matrix=<JSON>, for
# $GITHUB_OUTPUT: a list of {tag, digest, manifest}, one per image. Fails
# naming the tag when a tag is not in the file, or is listed with no image,
# and when a row's manifest does not exist: nothing is published for a tag
# the record does not describe.
set -euo pipefail

[ $# -eq 1 ] || { echo "usage: litert-lm-released.sh <all | tags>" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
record=$root/deploy/litert-lm/released-images.tsv

fail() { echo "::error title=litert-lm released images::$*" >&2; exit 1; }

rows=$(grep -v '^#' "$record" | grep . || true)
[ -n "$rows" ] || fail "$record lists no image"

want=$(printf '%s' "$1" | tr ', ' '\n' | grep . || true)
[ -n "$want" ] || fail "no tag given"
if [ "$want" = all ]; then
  want=$(printf '%s\n' "$rows" | awk -F'\t' '$2 ~ /^sha256:/ {print $1}')
fi

out=()
while read -r tag; do
  row=$(printf '%s\n' "$rows" | awk -F'\t' -v t="$tag" '$1 == t')
  [ -n "$row" ] || fail "$tag is not in $record"
  IFS=$'\t' read -r _ digest manifest _ <<<"$row"
  case $digest in
    sha256:*) ;;
    *) fail "$tag has no published image in $record ($digest)" ;;
  esac
  [ -f "$root/$manifest" ] || fail "$tag's manifest $manifest does not exist"
  out+=("$(jq -cn --arg tag "$tag" --arg digest "$digest" --arg manifest "$manifest" '{tag: $tag, digest: $digest, manifest: $manifest}')")
done <<<"$want"

printf 'matrix=%s\n' "$(printf '%s\n' "${out[@]}" | jq -cs .)"
