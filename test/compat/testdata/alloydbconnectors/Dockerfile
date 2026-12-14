# The no-egress container of TestAlloyDBConnectorsSendRealSQL
# (test/compat/alloydbconnectors_test.go): Google's AlloyDB Python
# connector, Java connector and Auth Proxy, each pinned, on the base of
# testdata/egress (Node, Python, iptables), plus a JDK and Maven to fetch the
# Java connector's jars. The sink and the probes are mounted at /egress.
#
# The Auth Proxy is built from a pinned commit of its main branch,
# b6febc47bb98 (2026-12-12; the Go module pseudo-version v1.18.1-0.20261212232307-b6febc47bb98),
# fetched through the Go module proxy and checked against the Go checksum
# database and the h1: sum below, with its own go.mod and go.sum. The v1.18.0
# release binary is built with cloud.google.com/go/alloydbconn v1.20.0, whose
# NewDialer opens a Cloud Monitoring gRPC client even with
# --disable-built-in-telemetry, and that client dials monitoring.googleapis.com
# at once (main run 49135698956: a DNS query and a TCP connection from the
# no-egress container). Main requires alloydbconn v1.21.0, which creates the
# client only when built-in telemetry is on (alloydb-go-connector#873), and
# passes WithDNSAllowedTargets only with --allowed-dns-targets (#1047), which
# v1.21.0 needs once its DNS resolver is on: v1.18.0's source with only
# alloydbconn raised refuses to start ("DNS resolution requires at least one
# target in WithDNSAllowedTargets"). Go back to a release binary once a proxy
# release (v1.19.0 or later) ships alloydbconn v1.21.0 (#2855).
FROM golang:1.27-alpine@sha256:8a5910f31396cd4d89662f56c68b3ae31d374308270a1c3bd96672ee5ed43414 AS authproxy
ENV GOTOOLCHAIN=auto CGO_ENABLED=0
RUN go mod download -json github.com/GoogleCloudPlatform/alloydb-auth-proxy@v1.18.1-0.20261212232307-b6febc47bb98 > /tmp/mod.json \
 && grep -q '"Sum": "h1:stDQeEMiNSjFBJTm9yxFw38HkJBAXbIMc9tNtfQRN9k="' /tmp/mod.json \
 && cp -R "$(go env GOMODCACHE)/github.com/!google!cloud!platform/alloydb-auth-proxy@v1.18.1-0.20261212232307-b6febc47bb98" /src \
 && chmod -R u+w /src && cd /src \
 && grep -q 'cloud.google.com/go/alloydbconn v1.21.0' go.mod \
 && go build -trimpath -o /alloydb-auth-proxy . \
 && /alloydb-auth-proxy --version

# Empty unless the build is given a maven-downloads context (CI's
# test-image.sh build, #2907): then Maven and the jars the steps below
# fetch come from there, not from Maven Central.
FROM scratch AS maven-downloads

FROM node:24.11.1-bookworm-slim@sha256:48abc13a19400ca3985071e287bd405a1d99306770eb81d61202fb6b65cf0b57
# The Debian archive at one fixed time through snapshot.debian.org (#2258), so
# a rebuild installs the same package versions and no build depends on a live
# mirror's health; the snapshot's Release files are past their Valid-Until,
# their signatures still checked against the base's keyring. Retried, and a
# stalled connection given up after 30 s (apt's default is 120 s).
RUN printf '%s\n' 'Acquire::Retries "5";' 'Acquire::http::Timeout "30";' > /etc/apt/apt.conf.d/80cloudburrow-snapshot \
 && printf '%s\n' \
      'Types: deb' 'URIs: http://snapshot.debian.org/archive/debian/20261120T000000Z' \
      'Suites: bookworm bookworm-updates' 'Components: main' \
      'Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg' 'Check-Valid-Until: no' '' \
      'Types: deb' 'URIs: http://snapshot.debian.org/archive/debian-security/20261120T000000Z' \
      'Suites: bookworm-security' 'Components: main' \
      'Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg' 'Check-Valid-Until: no' \
      > /etc/apt/sources.list.d/debian.sources \
 && rm -f /etc/apt/sources.list
RUN apt-get update && apt-get install -y --no-install-recommends python3 python3-venv iptables iproute2 ca-certificates \
    openjdk-17-jdk-headless curl \
 && rm -rf /var/lib/apt/lists/*
# The Python connector from a lockfile with every distribution's hash
# (#2806), as testdata/sqlpscconnectors installs its own: requirements.txt
# (from requirements.in) under --require-hashes, which refuses any
# distribution not hashed there.
COPY requirements.txt /py-requirements.txt
RUN python3 -m venv /py && /py/bin/pip install --no-cache-dir --require-hashes --no-deps --only-binary=:all: \
      --timeout 60 --retries 5 -r /py-requirements.txt \
 && rm /py-requirements.txt
# Apache Maven 3.9 (#2806): bookworm's Maven 3.8 cannot check what it
# downloads against a committed list, and 3.9's resolver can. Its release
# archive, checked against the SHA-512 Apache publishes and the SHA-256
# every pinned download carries (testOracles.apacheMaven): CI's copy from
# the maven-downloads context (#2907, .github/scripts/maven-downloads.sh,
# kept across runs), otherwise from Maven Central, curl waiting out a
# 429's Retry-After, and then from Apache's archive.
RUN --mount=type=bind,from=maven-downloads,target=/downloads \
    if [ -f /downloads/apache-maven-3.9.16-bin.tar.gz ]; then cp /downloads/apache-maven-3.9.16-bin.tar.gz /tmp/maven.tar.gz; \
    else for u in https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.9.16 \
        https://archive.apache.org/dist/maven/maven-3/3.9.16/binaries; do \
      curl --retry 6 --retry-all-errors --retry-max-time 90 --connect-timeout 20 --speed-limit 1024 --speed-time 60 \
        -fsSLo /tmp/maven.tar.gz "$u/apache-maven-3.9.16-bin.tar.gz" && break; \
    done; fi \
 && echo "831a8591fe20c8243b1dbe7d71e3244f31d1665b0804b2e825e38cbbe5ce0cafb8338851f90780735568773e0a6cd07bbec107cda0b896b008b861075358b6f6  /tmp/maven.tar.gz" | sha512sum -c - \
 && echo "80ffca22aed9e8b9713a232f3394fd81d7f20322df75efdb2b047dbd3e3a23bb  /tmp/maven.tar.gz" | sha256sum -c - \
 && tar -xzf /tmp/maven.tar.gz -C /opt && rm /tmp/maven.tar.gz \
 && ln -s /opt/apache-maven-3.9.16/bin/mvn /usr/local/bin/mvn
COPY pom.xml /java/pom.xml
COPY maven.config /java/.mvn/maven.config
COPY maven-checksums.sha256 /java/trusted/checksums.sha256
# Every jar and POM Maven fetches, the dependency plugin's own included, is
# checked against maven-checksums.sha256 (SHA-256s by repository path) by
# the resolver's trusted-checksums post-processor, which maven.config turns
# on and makes fail on any artifact the list lacks (#2806); docs/ci.md says
# how to regenerate the list after a change to pom.xml. Maven 3.9's native
# HTTP transport bounds a read stalled on an open connection with
# aether.connector.requestTimeout (Maven 3.8's Wagon did not: main run
# 47578321699 sat silent here for six minutes). So a connection is given
# 20 s, a read stalled 30 s fails, an attempt is cut at 2 minutes, and the
# whole resolution is retried (what it fetched is kept, and checked again);
# the transfers are logged, so a failure names the artifact. The dependency
# plugin is pinned: the super-POM's costs many more downloads. In CI every
# file of the list is in the maven-downloads context's m2 (#2907), checked
# against the same list, and goes into the local repository first, so
# Maven fetches none of them.
RUN --mount=type=bind,from=maven-downloads,target=/downloads \
    if [ -d /downloads/m2 ]; then mkdir -p /root/.m2 && cp -R /downloads/m2 /root/.m2/repository; fi \
 && cd /java && for i in 1 2 3; do \
      timeout 120 mvn -B -Daether.connector.connectTimeout=20000 -Daether.connector.requestTimeout=30000 \
        org.apache.maven.plugins:maven-dependency-plugin:3.8.1:copy-dependencies -DoutputDirectory=/java/lib && break; \
      [ "$i" = 3 ] && exit 1; sleep 5; \
    done && rm -rf /root/.m2 /java/.mvn /java/trusted
# The Auth Proxy, built above.
COPY --from=authproxy /alloydb-auth-proxy /usr/local/bin/alloydb-auth-proxy
