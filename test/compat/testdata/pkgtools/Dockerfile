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
FROM ${TOOLS_IMAGE}
RUN apt-get update && apt-get install -y --no-install-recommends nodejs npm maven twine \
 && rm -rf /var/lib/apt/lists/*
# Maven 3.8's Wagon waits 30 minutes on a stalled download unless
# maven.wagon.rto says otherwise (testdata/sqlpscconnectors/Dockerfile):
# 30 s, each attempt cut at 2 minutes and retried. -q keeps the help
# goal's output out of the log, and still prints an error.
RUN for i in 1 2 3; do \
      timeout 120 mvn -B -q -Dmaven.repo.local=/opt/m2 -Dmaven.wagon.rto=30000 -Daether.connector.connectTimeout=20000 -Daether.connector.requestTimeout=20000 \
        org.apache.maven.plugins:maven-deploy-plugin:3.1.4:help && break; \
      [ "$i" = 3 ] && exit 1; sleep 5; \
    done \
 && find /opt/m2 \( -name _remote.repositories -o -name '*.lastUpdated' \) -delete \
 && chmod -R a+rwX /opt/m2
ENV NPM_CONFIG_UPDATE_NOTIFIER=false NPM_CONFIG_AUDIT=false NPM_CONFIG_FUND=false \
    PYTHON_KEYRING_BACKEND=keyring.backends.null.Keyring
