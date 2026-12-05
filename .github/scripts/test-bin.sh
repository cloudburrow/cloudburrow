# shellcheck shell=bash
# test-bin.sh: runs a test binary compiled once by ci.yml's test-binaries
# job (go test -c) as `go test` would run its package: in the package's
# source directory, with go test's flags turned into the binary's -test.*
# ones. Sourced by ci.yml's jobs, which each used to compile the compat
# package for 3 to 6 minutes before their first test (docs/ci.md, "No job
# over 15 minutes").
#
#   test_bin <binary> <package dir> [go test flags]
#
# With GOCAGE naming test/tools/gocage (ci.yml's test-binaries job), the
# binary runs behind its network-layer egress block, -mode require: in a
# cgroup whose sockets reach only the loopback and the private ranges, every
# other attempt logged by the sink and refused, and counted against the run
# (#2389). Every workflow that sources this sets GOCAGE (test/repo's
# TestCompatBinariesRunOnlyInTheCage2389).
#
# Accepts -v, -run, -skip, -timeout, -count, -list and -parallel (as
# "-flag value" or "-flag=value"); a -tags or a package path is what the
# binary was compiled from and is ignored; any other flag is refused rather
# than passed on to mean something else.
test_bin() {
  local bin=$1 dir=$2 args=()
  shift 2
  while [ $# -gt 0 ]; do
    case "$1" in
      -v) args+=(-test.v) ;;
      -run | -skip | -timeout | -count | -list | -parallel)
        [ $# -ge 2 ] || { echo "test_bin: $1 needs a value" >&2; return 2; }
        args+=("-test.${1#-}" "$2")
        shift
        ;;
      -run=* | -skip=* | -timeout=* | -count=* | -list=* | -parallel=*) args+=("-test.${1#-}") ;;
      -tags=* | ./*) ;;
      *) echo "test_bin: unsupported go test flag $1" >&2; return 2 ;;
    esac
    shift
  done
  [ -x "$bin" ] || { echo "test_bin: $bin is not an executable test binary" >&2; return 2; }
  if [ -n "${GOCAGE:-}" ]; then
    (cd "$dir" && "$GOCAGE" -mode require -- "$bin" ${args[@]+"${args[@]}"})
  else
    (cd "$dir" && "$bin" ${args[@]+"${args[@]}"})
  fi
}

# start_tools_build: when the part has compat tests ($PART_DIR/c), builds
# the compat tools image (test/compat's toolsImage: its tag is the
# Dockerfile's hash) in the background while the instance's images are
# fetched and it starts, as ci.yml's suite step does; compat.test then
# finds it built. Built by compat.test after `up` it took about a minute
# of the part's tests (nightly run 47539155241, spark 8: 1m03.8s).
# wait_tools_build waits for it, and fails with the build's log if it
# failed.
start_tools_build() {
  TOOLS_BUILD=""
  [ -s "$PART_DIR/c" ] || return 0
  TOOLS_IMAGE=cloudburrow-compat-tools:$(sha256sum test/compat/testdata/tools/Dockerfile | cut -c1-12)
  docker build -q --platform linux/amd64 -t "$TOOLS_IMAGE" -f test/compat/testdata/tools/Dockerfile test/compat/testdata/tools > tools-build.log 2>&1 &
  TOOLS_BUILD=$!
}
wait_tools_build() {
  [ -n "${TOOLS_BUILD:-}" ] || return 0
  if ! wait "$TOOLS_BUILD"; then
    tail -30 tools-build.log
    echo "the tools image ($TOOLS_IMAGE) did not build"
    return 1
  fi
  TOOLS_BUILD=""
}
