#!/usr/bin/env bash
# host-tools.sh: the host tools and files the compat parts and the
# instance-images jobs need from outside the run, fetched once a run, each
# checked against its pin, and handed to every part as the run's host-tools
# artifact (#3204; docs/ci.md, "Host tools, fetched once a run").
#
#   host-tools.sh fetch <dir>     the test-binaries job: download from
#                                 upstream, check, write <dir>
#   host-tools.sh install <dir>   a part, after fetch-artifact.sh host-tools:
#                                 check again, put kind and kubectl on PATH;
#                                 downloads nothing
#   host-tools.sh media <dir>     a part: check <dir>/media against
#                                 test/compat/testdata/media.tsv; prints
#                                 CLOUDBURROW_TEST_MEDIA=<dir>/media
#   host-tools.sh cloud-sql-proxy <dir>
#                                 a part: check <dir>/cloud-sql-proxy against
#                                 the Makefile's pin; prints
#                                 CLOUDBURROW_TEST_CLOUD_SQL_PROXY=<path>
#
# Why: every compat part (about 400 a main run) installed kind with
# helm/kind-action, which downloads kind from GitHub's release page and its
# own kubectl from dl.k8s.io, and kubectl again from dl.k8s.io, the tests'
# media from Hugging Face, the iam parts' registry clients from GitHub and
# the sql parts' Cloud SQL Auth Proxy from Google's bucket. Main run
# 50300018791's crossservice 17/38 failed in setup when github.com answered
# kind's download with 403 six times. Here each is fetched once, in one job,
# and every part gets it from the run's artifacts (fetch-artifact.sh).
#
# <dir> holds:
#   bin/kind, bin/kubectl          the pinned linux/amd64 binaries below
#   cloud-sql-proxy                make cloud-sql-proxy's pinned binary
#   oci-tools/dl/                  scripts/oci-tools.sh --fetch-only's downloads
#   media/                         test/compat/testdata/media.tsv's files; one
#                                  that could not be fetched is missing, and
#                                  only the tests that read it fail
set -euo pipefail

# kind, as dependencies.json's components.cluster.kind, and kubectl, as the
# kind node image (components.cluster.kubernetesNodeImage). Each SHA-256 is
# the one the release publishes: kind's from
# https://github.com/kubernetes-sigs/kind/releases/download/v0.33.0/kind-linux-amd64.sha256sum,
# kubectl's from
# https://dl.k8s.io/release/v1.36.4/bin/linux/amd64/kubectl.sha256 (both
# read 2026-12-18, and matched by the binaries downloaded then).
# TestHostToolsPins (test/repo) holds the versions to dependencies.json.
KIND_VERSION=v0.33.0
KIND_SHA256=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d
KUBECTL_VERSION=v1.36.4
KUBECTL_SHA256=8b8f088da2dab964f853b38464033b1be15ede2839eca751482357c45abdd05a

usage="usage: host-tools.sh fetch|install|media|cloud-sql-proxy <dir>"
[ $# -eq 2 ] || { echo "$usage" >&2; exit 2; }
cmd=$1
mkdir -p "$2"
dir=$(cd "$2" && pwd)
root=$(cd "$(dirname "$0")/../.." && pwd)

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# check <file> <sha256>: fails, naming the file, unless it matches.
check() {
  local got
  if [ ! -f "$1" ]; then
    echo "::error title=host tools::$1 is missing (host-tools.sh $cmd; the run's host-tools artifact, from the test-binaries job's \"Fetch the host tools once\")" >&2
    exit 1
  fi
  got=$(sha256 "$1")
  if [ "$got" != "$2" ]; then
    echo "::error title=host tools::$1 has SHA-256 $got, not its pin $2" >&2
    exit 1
  fi
}

# fetch_pinned <what> <url> <file> <sha256>: downloads, then checks.
fetch_pinned() {
  "$root/.github/scripts/fetch-url.sh" -m 180 -t 5 "$1" "$2" "$3"
  check "$3" "$4"
  echo "host-tools: $1 matches its pin"
}

proxy_pin() {
  sed -n 's/^CLOUD_SQL_PROXY_SHA256_linux\.amd64 := *//p' "$root/Makefile"
}

case $cmd in
fetch)
  mkdir -p "$dir/bin" "$dir/media"
  fetch_pinned "kind $KIND_VERSION" "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-amd64" "$dir/bin/kind" "$KIND_SHA256"
  fetch_pinned "kubectl $KUBECTL_VERSION" "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/amd64/kubectl" "$dir/bin/kubectl" "$KUBECTL_SHA256"
  # The Makefile's rule downloads and checks it against its own pin.
  proxy=$(make -s -C "$root" cloud-sql-proxy)
  cp "$proxy" "$dir/cloud-sql-proxy"
  check "$dir/cloud-sql-proxy" "$(proxy_pin)"
  # oras, cosign and crane's release downloads, each checked by oci-tools.sh.
  "$root/scripts/oci-tools.sh" --fetch-only "$dir/oci-tools"
  # The tests' media: one that cannot be fetched fails only the tests that
  # read it, as before (FETCH_URL_ANNOTATION=warning).
  while IFS="$(printf '\t')" read -r name url sum; do
    case "$name" in '' | '#'*) continue ;; esac
    if FETCH_URL_ANNOTATION=warning "$root/.github/scripts/fetch-url.sh" -m 120 -t 5 "test media $name" "$url" "$dir/media/$name" &&
      [ "$(sha256 "$dir/media/$name")" = "$sum" ]; then
      continue
    fi
    rm -f "$dir/media/$name"
    echo "::warning title=test media::$name ($url) could not be fetched or did not match its SHA-256; the tests that read it fail, naming it"
  done < "$root/test/compat/testdata/media.tsv"
  find "$dir" -type f -exec ls -l {} +
  ;;
install)
  check "$dir/bin/kind" "$KIND_SHA256"
  check "$dir/bin/kubectl" "$KUBECTL_SHA256"
  sudo install -m 0755 "$dir/bin/kind" /usr/local/bin/kind
  sudo install -m 0755 "$dir/bin/kubectl" /usr/local/bin/kubectl
  for t in kind kubectl; do
    if [ "$(command -v "$t")" != "/usr/local/bin/$t" ]; then
      echo "::error title=host tools::$t on PATH is $(command -v "$t"), not the pinned /usr/local/bin/$t" >&2
      exit 1
    fi
  done
  kind version
  kubectl version --client=true
  ;;
media)
  mkdir -p "$dir/media"
  while IFS="$(printf '\t')" read -r name url sum; do
    case "$name" in '' | '#'*) continue ;; esac
    if [ -f "$dir/media/$name" ] && [ "$(sha256 "$dir/media/$name")" = "$sum" ]; then
      continue
    fi
    rm -f "$dir/media/$name"
    echo "::warning title=test media::$name ($url) is not in the run's host-tools artifact or did not match its SHA-256; the tests that read it fail, naming it" >&2
  done < "$root/test/compat/testdata/media.tsv"
  ls -l "$dir/media" >&2
  echo "CLOUDBURROW_TEST_MEDIA=$dir/media"
  ;;
cloud-sql-proxy)
  check "$dir/cloud-sql-proxy" "$(proxy_pin)"
  chmod 0755 "$dir/cloud-sql-proxy"
  echo "CLOUDBURROW_TEST_CLOUD_SQL_PROXY=$dir/cloud-sql-proxy"
  ;;
*)
  echo "$usage" >&2
  exit 2
  ;;
esac
