#!/usr/bin/env bash
# maven-downloads.sh: what a compat test image's Docker build would fetch
# from Maven Central (#2907), fetched once a pin and kept across CI runs as
# an artifact (.github/actions/maven-downloads), then handed to the
# build as its maven-downloads context (test-image.sh build, MAVEN_DOWNLOADS),
# so the build reads none of it from the network. The same for the fixture
# images compat tests build themselves (#2916: testdata/relayclients,
# test/compat/testdata/pkgtools), which a test hands its
# MAVEN_DOWNLOADS_<NAME> (test/compat's mavenDownloadsArgs). And for the
# poms compat tests resolve with Maven in a container they docker run
# (#2918: testdata/dataflowjava, dataflowexpansion and dataflowjdbc, the
# nightly's Dataflow tests), which mount MAVEN_DOWNLOADS_<NAME> read-only
# and seed their local repository from it (test/compat's
# mavenCopyDependencies):
#
#   <dir>/apache-maven-3.9.16-bin.tar.gz   the Maven the image installs,
#                                          checked against Apache's SHA-512
#                                          and the SHA-256 the Dockerfile pins
#   <dir>/m2/<path>                        every jar and POM of the image's
#                                          maven-checksums.sha256, by its
#                                          repository path, each checked
#                                          against its SHA-256 there
#
# Main run 49198198654 lost the alloydbconnectors image when Maven Central
# answered its Maven download with 429 three times over, and curl's
# backoff gave up after 31 s. Here each file is tried until FETCH_BUDGET
# (default 300 s) runs out: a 429 or 503's Retry-After is waited out, other
# failures back off 2, 4, 8 ... 60 s, a request gets 20 s to connect and
# 120 s in all, and a body stalled 30 s is cut. The tarball also comes from
# Apache's archive (archive.apache.org, the same file and checksums) when
# Maven Central refuses it. A file already in <dir> with its checksum is
# kept and not fetched again.
#
#   maven-downloads.sh fetch <name> <dir>   fetch <name>'s files into <dir>;
#                                           exit 0 when all are there, 1 when
#                                           some are not (the build fetches
#                                           those itself)
#   maven-downloads.sh pins                 the tarball's pins, for test/repo
#   maven-downloads.sh src <name>           <name>'s directory:
#                                           test/compat/testdata/<name>, or
#                                           testdata/<name> for a fixture
#                                           there (relayclients), with a
#                                           Dockerfile, or a pom.xml a test
#                                           resolves (dataflowjava)
set -euo pipefail

# src <name>: the image's or fixture's directory, relative to the
# repository's root: one with a Dockerfile, or a pom.xml and its
# maven.config that a test resolves itself (#2918).
src() {
  local d
  for d in test/compat/testdata/$1 testdata/$1; do
    if [ -f "$d/Dockerfile" ] || { [ -f "$d/pom.xml" ] && [ -f "$d/maven.config" ]; }; then
      echo "$d"
      return 0
    fi
  done
  echo "maven-downloads.sh: no test/compat/testdata/$1 or testdata/$1 with a Dockerfile, or a pom.xml and a maven.config" >&2
  exit 2
}

maven_version=3.9.16
maven_tar=apache-maven-$maven_version-bin.tar.gz
maven_sha512=831a8591fe20c8243b1dbe7d71e3244f31d1665b0804b2e825e38cbbe5ce0cafb8338851f90780735568773e0a6cd07bbec107cda0b896b008b861075358b6f6
maven_sha256=80ffca22aed9e8b9713a232f3394fd81d7f20322df75efdb2b047dbd3e3a23bb
maven_urls=(
  "https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/$maven_version/$maven_tar"
  "https://archive.apache.org/dist/maven/maven-3/$maven_version/binaries/$maven_tar"
)
central=https://repo.maven.apache.org/maven2

# get <sha256> <file> <url>...: <file> with that SHA-256, from the first URL
# that gives it, retried until DEADLINE (seconds since the epoch).
get() {
  local sum=$1 file=$2 url hdr code ra wait try=0
  shift 2
  if [ -f "$file" ] && echo "$sum  $file" | sha256sum -c - >/dev/null 2>&1; then return 0; fi
  mkdir -p "$(dirname "$file")"
  hdr=$(mktemp)
  while :; do
    ra=""
    for url in "$@"; do
      code=$(curl -sSL --connect-timeout 20 --max-time 120 --speed-limit 1024 --speed-time 30 \
        -D "$hdr" -o "$file.part" -w '%{http_code}' "$url" 2>/dev/null) || true
      if [ "$code" = 200 ] && echo "$sum  $file.part" | sha256sum -c - >/dev/null 2>&1; then
        mv -f "$file.part" "$file"
        rm -f "$hdr"
        return 0
      fi
      if [ "$code" = 200 ]; then
        echo "maven-downloads.sh: ${file##*/} from $url: not the pinned SHA-256 $sum" >&2
      else
        echo "maven-downloads.sh: ${file##*/} from $url: HTTP ${code:-000}" >&2
      fi
      rm -f "$file.part"
      # The last Retry-After of the response (-L can follow redirects):
      # delay-seconds, or an HTTP date.
      case $code in
        429 | 503)
          ra=$(tr -d '\r' <"$hdr" | awk -F': *' 'tolower($1) == "retry-after" { v = $2 } END { print v }')
          if [ -n "$ra" ] && ! [[ $ra =~ ^[0-9]+$ ]]; then
            ra=$(( $(date -d "$ra" +%s 2>/dev/null || date +%s) - $(date +%s) ))
            [ "$ra" -ge 0 ] || ra=0
          fi
          ;;
      esac
    done
    try=$((try + 1))
    wait=$((2 ** (try < 6 ? try : 6)))
    [ "$wait" -le 60 ] || wait=60
    if [ -n "$ra" ]; then wait=$ra; fi
    if [ $(( $(date +%s) + wait )) -ge "$DEADLINE" ]; then
      echo "maven-downloads.sh: ${file##*/}: gave up after $try round(s); the next would wait ${wait} s, past the budget" >&2
      rm -f "$hdr"
      return 1
    fi
    sleep "$wait"
  done
}

fetch() {
  local dir=$2 src ok=0 n
  src=$(src "$1")
  mkdir -p "$dir"
  DEADLINE=$(( $(date +%s) + ${FETCH_BUDGET:-300} ))
  export DEADLINE DIR=$dir CENTRAL=$central
  if [ -f "$src/Dockerfile" ] && grep -q "$maven_tar" "$src/Dockerfile"; then
    if get "$maven_sha256" "$dir/$maven_tar" "${maven_urls[@]}" &&
      echo "$maven_sha512  $dir/$maven_tar" | sha512sum -c - >/dev/null 2>&1; then
      echo "== $maven_tar"
    else
      rm -f "$dir/$maven_tar"
      ok=1
    fi
  fi
  if [ -f "$src/maven-checksums.sha256" ]; then
    # Four at a time: a cold cache is several hundred small files.
    export -f get
    # A file that does not come is counted below, not here.
    # shellcheck disable=SC2016 # expanded by the bash -c
    awk 'NF == 2 { print $1, $2 }' "$src/maven-checksums.sha256" |
      xargs -P 4 -n 2 bash -c 'get "$0" "$DIR/m2/$1" "$CENTRAL/$1"' || true
    n=0
    while read -r sum path; do
      [ -n "$path" ] || continue
      if ! echo "$sum  $dir/m2/$path" | sha256sum -c - >/dev/null 2>&1; then
        rm -f "$dir/m2/$path"
        n=$((n + 1))
      fi
    done <"$src/maven-checksums.sha256"
    echo "== m2: $(wc -l <"$src/maven-checksums.sha256" | tr -d ' ') pinned files, $n missing"
    [ "$n" = 0 ] || ok=1
  fi
  return $ok
}

case "${1:-}" in
  fetch)
    [ $# -eq 3 ] || { echo "usage: maven-downloads.sh fetch <name> <dir>" >&2; exit 2; }
    fetch "$2" "$3"
    ;;
  pins) printf '%s %s %s\n' "$maven_tar" "$maven_sha512" "$maven_sha256" ;;
  src)
    [ $# -eq 2 ] || { echo "usage: maven-downloads.sh src <name>" >&2; exit 2; }
    src "$2"
    ;;
  *) echo "usage: maven-downloads.sh fetch <name> <dir> | pins | src <name>" >&2; exit 2 ;;
esac
