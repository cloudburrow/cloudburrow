# The package tools (#2366 round 6, test/compat/pkgtools_test.go): the
# tools image (testdata/tools/Dockerfile, passed as TOOLS_IMAGE) with npm,
# Maven and twine from the same Debian snapshot, so a test uploads a package
# through each format's own client in a container sealed as the tools
# container is (init.sh, on the same internal network). Built only by the
# tests that use it, so the other shards' tools image is unchanged.
#
# Maven resolves its deploy plugin here, at build time, into /opt/m2: when
# a test runs it, the plugin is local and the test's settings mirror every
# repository to the instance's own Artifact Registry, so nothing is fetched
# from the network. Its _remote.repositories records go, so Maven 3.9 takes
# the plugin as installed here rather than re-checking it against the
# test's mirror. TOOLS_IMAGE's default is the tools image's own base
# (testdata/tools/Dockerfile's pinned google/cloud-sdk), which a build
# without --build-arg takes; the tests always pass the tools image.
ARG TOOLS_IMAGE=google/cloud-sdk:593.0.0-slim@sha256:e8394c66f4f66336af311343ff9a84c84521f8c1113ebc8abfe98bab9a155099
# Empty unless the build is given a maven-downloads context (#2916: in CI
# the compat parts that build this image, .github/actions/maven-downloads,
# MAVEN_DOWNLOADS_PKGTOOLS, which startPackageTools passes on): then the
# deploy plugin's jars and POMs come from there, not from Maven Central.
FROM scratch AS maven-downloads

FROM ${TOOLS_IMAGE}
RUN apt-get update && apt-get install -y --no-install-recommends nodejs npm maven twine \
 && rm -rf /var/lib/apt/lists/*
# The deploy plugin and everything Maven resolves for it are checked
# against maven-checksums.sha256 (SHA-256s by repository path) by the
# resolver's trusted-checksums post-processor (Debian's Maven is 3.9), which
# the flags below turn on for this step alone and make fail on any artifact
# the list lacks; the tests' own mvn runs are unchanged. In CI every file of
# the list is in the maven-downloads context's m2, checked against the same
# list, and goes into /opt/m2 first, so Maven fetches none of them (#2916).
# Otherwise a connection is given 20 s, a read stalled 30 s fails, an
# attempt is cut at 2 minutes and retried; the transfers are logged (no -q),
# so a refusal names its HTTP status. After a change to the plugin's
# version, record the list again: run this step's mvn in the tools image
# with -Daether.artifactResolver.postProcessor.trustedChecksums.record=true
# and a fresh -Dmaven.repo.local (docs/ci.md, "Maven Central, once a pin").
COPY maven-checksums.sha256 /opt/trusted/checksums.sha256
RUN --mount=type=bind,from=maven-downloads,target=/downloads \
    if [ -d /downloads/m2 ]; then cp -R /downloads/m2 /opt/m2; fi \
 && for i in 1 2 3; do \
      timeout 120 mvn -B -Dmaven.repo.local=/opt/m2 -Daether.connector.connectTimeout=20000 -Daether.connector.requestTimeout=30000 \
        -Daether.artifactResolver.postProcessor.trustedChecksums=true \
        -Daether.artifactResolver.postProcessor.trustedChecksums.checksumAlgorithms=SHA-256 \
        -Daether.artifactResolver.postProcessor.trustedChecksums.failIfMissing=true \
        -Daether.trustedChecksumsSource.summaryFile=true \
        -Daether.trustedChecksumsSource.summaryFile.basedir=/opt/trusted \
        -Daether.trustedChecksumsSource.summaryFile.originAware=false \
        org.apache.maven.plugins:maven-deploy-plugin:3.1.4:help && break; \
      [ "$i" = 3 ] && exit 1; sleep 5; \
    done \
 && rm -rf /opt/trusted \
 && find /opt/m2 \( -name _remote.repositories -o -name '*.lastUpdated' \) -delete \
 && chmod -R a+rwX /opt/m2
ENV NPM_CONFIG_UPDATE_NOTIFIER=false NPM_CONFIG_AUDIT=false NPM_CONFIG_FUND=false \
    PYTHON_KEYRING_BACKEND=keyring.backends.null.Keyring
