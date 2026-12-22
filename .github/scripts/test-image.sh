#!/usr/bin/env bash
# test-image.sh: the compat tests' own Docker images (test/compat/testdata/
# <name>/Dockerfile), built once a CI run by ci.yml's (and
# nightly-sql-ephemeral.yml's) test-images job, one matrix entry an image,
# and loaded by the compat parts that run a test of one
# (compat_part_test_images, #2806):
#
#   sqlpscconnectors   Google's Java, Python and Node.js Cloud SQL
#                      connectors, run on a VM in a chroot of it
#                      (TestCloudSQLConnectorsPSCJavaPythonNode*2348)
#   alloydbconnectors  the AlloyDB connectors and Auth Proxy
#                      (TestAlloyDBConnectorsSendRealSQL)
#   egress             the no-egress container's clients
#                      (TestServedClientsSendNothingOffTheMachine,
#                      TestEnvResolvesNoGoogleName)
#   envdns             gcloud and Java beside egress's clients
#                      (TestEnvResolvesNoGoogleName)
#   dmsmysql           Cloud SQL's MySQL 8.0 server image, unchanged:
#                      Database Migration Service's MySQL sources (#3203)
#   dmspostgres        Cloud SQL's PostgreSQL 15 server image, unchanged:
#                      Database Migration Service's PostgreSQL sources and
#                      SSH containers, the AlloyDB pooler tests' psql (#3203)
#   xtrabackup80       Percona XtraBackup 8.0, components.XtraBackup80Image,
#                      unchanged: the Database Migration Service physical
#                      migrations' backups, compat and browser (#3207)
#   solr               Apache Solr 9.8.1 (slim), unchanged: the AlloyDB
#                      external search check's server (#3207)
#   curl               curlimages/curl, unchanged: the plain env file
#                      test's container (#3207)
#   predictor          the Vertex custom prediction container, Go on a
#                      distroless base: the prediction tests' endpoint
#                      (buildPredictor, the browser's loadPredictor, #3333)
#
# The relayed images are the same kind, a FROM of a registry pin and nothing
# else, for tests that only the nightly Dataflow and Spark jobs and
# functions.yml run (#3207): those jobs do not set
# CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES, so test/compat's
# prebuiltTestImage builds one the runner lacks with docker build, which
# gocage's build relay runs outside the cage, as a step would; no test-images
# job builds them for parts that never run their tests (TestTestImagesAre
# PrebuiltAndLoaded holds their tests to those jobs):
#
#   beampython beamjava17 mavenjdk17   Beam's SDK containers and Maven
#                      (internal/beamrun's pins)
#   cassandra clickhouse elasticsearch activemq kafka apicurio
#                      the Dataflow templates' servers on a VM
#   sparkpython        the custom Spark container's base
#   registry           the Functions builds' local registry
#
# Each part built them inside the test before: Maven, pip and npm installs,
# 34 s to 3 minutes on a runner, and main run 49089741994's sqlreplicas 2/21
# stalled after pip's downloads and was stopped at the build's 6 minutes.
# dmsmysql and dmspostgres build nothing: each is a FROM of a Docker Hub
# image pinned by digest, which the tests ran by that reference, absent from
# the runner's Docker, so each docker run or create of one pulled it from
# Docker Hub inside the test, behind gocage's block (main run 50300018791's
# alloydb 21/24 resolved registry-1.docker.io in
# TestDataMigrationMySQLClientCertReverseSSH).
# The tag is the one test/compat's prebuiltTestImage computes
# (cloudburrow-compat-<name>:<12 hex digits>: the directory's regular files,
# by name, "<name>\0<size>\0<bytes>", SHA-256), so compat.test finds the
# image loaded; test/repo's TestTestImagesArePrebuiltAndLoaded holds the two
# to each other.
#
#   test-image.sh names                 the images, a line each
#   test-image.sh relayed               the relayed images, a line each
#   test-image.sh tag <name>
#   test-image.sh build <name> [<dir>]  build it (3 tries); with <dir>, save
#                                       it there as <name>.tar.zst
#   test-image.sh load <name> <dir>     load <dir>/<name>.tar.zst
#   test-image.sh maven-lock <name>     rewrite <name>'s maven-checksums.sha256
#                                       (<name>: a test image, or a fixture
#                                       maven-downloads.sh src names, #2916)
#
# The images' Maven jars are checked against testdata/<name>/
# maven-checksums.sha256 by Maven itself (#2806): maven.config turns on the
# resolver's trusted-checksums post-processor and makes it fail on an
# artifact the list lacks. maven-lock regenerates the list after a change to
# pom.xml: it resolves the pom from nothing, with the Maven and JDK the
# images build with (sqlpscconnectors' javatools stage), recording each
# artifact's SHA-256 as it downloads it; it prints the tools image's ID, for
# removal. A fixture without a Dockerfile (a pom a compat test resolves in
# a container it runs, #2918) is resolved in that container's image
# instead. Nothing of the jars runs.
#
# Nothing here falls back: a build that fails three times fails the job, and
# a load that fails fails the part, naming the image. In CI the tests do not
# build them either (CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES): a part
# without its image fails at once rather than spend its minutes building.
set -euo pipefail

names="sqlpscconnectors alloydbconnectors egress envdns dmsmysql dmspostgres xtrabackup80 solr curl predictor"
relayed="beampython beamjava17 mavenjdk17 cassandra clickhouse elasticsearch activemq kafka apicurio sparkpython registry"

# check <name>: fails unless name is one of names or relayed.
check() {
  case " $names $relayed " in
    *" $1 "*) ;;
    *) echo "test-image.sh: no test image $1 (one of: $names $relayed)" >&2; exit 2 ;;
  esac
}

tag() {
  local f dir=test/compat/testdata/$1
  # Byte order, as Go's sort.Strings; dot files too, as os.ReadDir lists;
  # regular files only (the Go probes' directories are not in the image).
  (
    export LC_ALL=C
    shopt -s dotglob nullglob
    for f in "$dir"/*; do
      [ -f "$f" ] || continue
      printf '%s\0%d\0' "${f##*/}" "$(wc -c < "$f" | tr -d ' ')"
      cat "$f"
    done
  ) | sha256sum | cut -c1-12 | sed "s/^/cloudburrow-compat-$1:/"
}

# errors <log>: the lines that say why a build failed.
errors() {
  echo "== the image's build failed; its error lines:"
  grep -nE 'ERROR|[Ee]rror:|ERR!|FAILED|BUILD FAILURE|Could not|returned a non-zero code|exit code|THESE PACKAGES DO NOT MATCH' "$1" | tail -40 || true
  echo "== the build log's last lines:"
  tail -25 "$1"
}

build() {
  local image log n=0 ctx=()
  image=$(tag "$1")
  log=$(mktemp)
  # What the image would fetch from Maven Central, fetched once a pin and
  # kept across runs (.github/actions/maven-downloads, #2907): the
  # Dockerfile's maven-downloads stage, empty otherwise.
  if [ -n "${MAVEN_DOWNLOADS:-}" ] && grep -q '^FROM scratch AS maven-downloads$' "test/compat/testdata/$1/Dockerfile"; then
    ctx=(--build-context "maven-downloads=$MAVEN_DOWNLOADS")
    echo "== the maven-downloads context: $MAVEN_DOWNLOADS ($(find "$MAVEN_DOWNLOADS" -type f | wc -l | tr -d ' ') files)"
  fi
  # Three tries of at most 220 s each: a build takes one to three minutes,
  # and a registry stalled past that is the usual failure. BuildKit keeps
  # the layers a try finished, so the next resumes after them. With the
  # sleeps, at most about 12 minutes, inside the job's 15.
  until timeout 220 docker build --progress=plain ${ctx[@]+"${ctx[@]}"} -t "$image" "test/compat/testdata/$1" >"$log" 2>&1; do
    n=$((n + 1))
    errors "$log"
    if [ "$n" -ge 3 ]; then
      echo "::error title=$1 image::the compat test image $image did not build in $n tries; the error lines are above"
      return 1
    fi
    echo "== $(date -u +%T) building $image again (try $((n + 1)) of 3)"
    sleep $((n * 15))
  done
  rm -f "$log"
  echo "== $(date -u +%T) built $image $(docker image inspect --format '{{.Id}}' "$image")"
}

maven_lock() {
  local dir tools
  dir=$(bash .github/scripts/maven-downloads.sh src "$1")
  if [ ! -f "$dir/maven.config" ]; then
    echo "test-image.sh: $1 has no maven.config, so no Maven lock" >&2
    exit 2
  fi
  if [ -f "$dir/Dockerfile" ]; then
    tools=$(docker build -q --target javatools test/compat/testdata/sqlpscconnectors)
    echo "== tools image $tools" >&2
  else
    # A pom a compat test resolves itself, in a container it runs
    # (test/compat's mavenCopyDependencies, #2918): with that container's
    # image, Maven and JDK (beamJavaBuildImage, testdata/mavenjdk17's FROM),
    # so the list is what it resolves.
    tools=$(sed -n 's/^FROM \(maven:[^ ]*@sha256:[0-9a-f]\{64\}\)$/\1/p' test/compat/testdata/mavenjdk17/Dockerfile)
    [ "${#tools}" -gt 64 ] || { echo "test-image.sh: no maven FROM in test/compat/testdata/mavenjdk17/Dockerfile" >&2; exit 2; }
    echo "== image $tools (pulled if not here; docker image rm its ID when done)" >&2
  fi
  # The pom on stdin; Maven's log on stderr; the recorded list on stdout.
  # shellcheck disable=SC2016 # expanded in the container
  docker run --rm -i --entrypoint sh "$tools" -c 'mkdir /java && cd /java && cat > pom.xml \
    && mvn -B -Daether.artifactResolver.postProcessor.trustedChecksums=true \
      -Daether.artifactResolver.postProcessor.trustedChecksums.checksumAlgorithms=SHA-256 \
      -Daether.artifactResolver.postProcessor.trustedChecksums.record=true \
      -Daether.trustedChecksumsSource.summaryFile=true \
      -Daether.trustedChecksumsSource.summaryFile.basedir=/java/trusted \
      -Daether.trustedChecksumsSource.summaryFile.originAware=false \
      org.apache.maven.plugins:maven-dependency-plugin:3.8.1:copy-dependencies -DoutputDirectory=/tmp/lib >&2 \
    && cat trusted/checksums.sha256' <"$dir/pom.xml" >"$dir/maven-checksums.sha256.new"
  mv "$dir/maven-checksums.sha256.new" "$dir/maven-checksums.sha256"
  echo "== $dir/maven-checksums.sha256: $(wc -l <"$dir/maven-checksums.sha256" | tr -d ' ') artifacts" >&2
}

cmd=${1:-}
case "$cmd" in
  names) tr ' ' '\n' <<<"$names" ;;
  relayed) tr ' ' '\n' <<<"$relayed" ;;
  tag)
    [ $# -eq 2 ] || { echo "usage: test-image.sh tag <name>" >&2; exit 2; }
    check "$2"
    tag "$2"
    ;;
  build)
    [ $# -ge 2 ] && [ $# -le 3 ] || { echo "usage: test-image.sh build <name> [<dir>]" >&2; exit 2; }
    check "$2"
    build "$2"
    if [ -n "${3:-}" ]; then
      mkdir -p "$3"
      docker save "$(tag "$2")" | zstd -T0 -3 -q -o "$3/$2.tar.zst"
      ls -l "$3/$2.tar.zst"
    fi
    ;;
  load)
    [ $# -eq 3 ] || { echo "usage: test-image.sh load <name> <dir>" >&2; exit 2; }
    check "$2"
    f=$3/$2.tar.zst
    image=$(tag "$2")
    if [ ! -s "$f" ]; then
      echo "::error title=$2 image::no $f: the test-images job's compat-test-image-$2 artifact did not download; re-run that job (compat test image ($2)) and this part"
      exit 1
    fi
    if ! zstd -dc -q "$f" | docker load -q; then
      echo "::error title=$2 image::$f did not load into Docker"
      exit 1
    fi
    if ! docker image inspect "$image" >/dev/null 2>&1; then
      echo "::error title=$2 image::$f loaded, but not as $image: the test-images job built another revision of test/compat/testdata/$2"
      exit 1
    fi
    rm -f "$f"
    echo "== $(date -u +%T) loaded $image $(docker image inspect --format '{{.Id}}' "$image")"
    ;;
  maven-lock)
    [ $# -eq 2 ] || { echo "usage: test-image.sh maven-lock <name>" >&2; exit 2; }
    # A test image, or a fixture a compat test builds itself (#2916,
    # maven-downloads.sh's fixtures).
    maven_lock "$2"
    ;;
  *) echo "usage: test-image.sh names|relayed|tag <name>|build <name> [<dir>]|load <name> <dir>|maven-lock <name>" >&2; exit 2 ;;
esac
