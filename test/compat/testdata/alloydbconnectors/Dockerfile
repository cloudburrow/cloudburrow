# The no-egress container of TestAlloyDBConnectorsSendRealSQL
# (test/compat/alloydbconnectors_test.go): Google's AlloyDB Python
# connector, Java connector and Auth Proxy, each pinned, on the base of
# testdata/egress (Node, Python, iptables), plus a JDK and Maven to fetch the
# Java connector's jars. The sink and the probes are mounted at /egress.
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
    openjdk-17-jdk-headless maven curl \
 && rm -rf /var/lib/apt/lists/*
# The Python connector from a lockfile with every distribution's hash
# (#2806), as testdata/sqlpscconnectors installs its own: requirements.txt
# (from requirements.in) under --require-hashes, which refuses any
# distribution not hashed there.
COPY requirements.txt /py-requirements.txt
RUN python3 -m venv /py && /py/bin/pip install --no-cache-dir --require-hashes --no-deps --only-binary=:all: \
      --timeout 60 --retries 5 -r /py-requirements.txt \
 && rm /py-requirements.txt
COPY pom.xml /java/pom.xml
# Maven 3.8 (bookworm's) downloads through Wagon, whose read timeout is the
# maven.wagon.rto system property, 30 minutes by default: Maven 3.8's
# resolver hands Wagon only one timeout, the larger of
# aether.connector.connectTimeout and requestTimeout, as its connect
# timeout, so neither bounds a download stalled on an open connection.
# Main run 47578321699 sat silent here for six minutes (-q hid which
# download). So a connection is given 20 s, a read stalled 30 s fails, an
# attempt is cut at 2 minutes, and the whole resolution is retried (what it
# fetched is kept); the transfers are logged, so a failure names the
# artifact. The dependency plugin is pinned: the super-POM's 2.8 costs some
# 80 more downloads, one at a time.
RUN cd /java && for i in 1 2 3; do \
      timeout 120 mvn -B -Dmaven.wagon.rto=30000 -Daether.connector.connectTimeout=20000 -Daether.connector.requestTimeout=20000 \
        org.apache.maven.plugins:maven-dependency-plugin:3.8.1:copy-dependencies -DoutputDirectory=/java/lib && break; \
      [ "$i" = 3 ] && exit 1; sleep 5; \
    done && rm -rf /root/.m2
# The Auth Proxy, checked against the SHA-256 its release page lists
# (github.com/GoogleCloudPlatform/alloydb-auth-proxy/releases/tag/v1.18.0).
ARG TARGETARCH
RUN case "$TARGETARCH" in \
      amd64) sum=2c6f0e36d41929f28c6fda7a78ae3b2ee98b490598b03c0a0bbf7b0ea03bcf75 ;; \
      arm64) sum=eaec142da7592086c09e4c4e775bef137af878386d03c283fc9bb536c1f01ff6 ;; \
      *) echo "no pinned Auth Proxy for $TARGETARCH" >&2; exit 1 ;; \
    esac \
 && curl --retry 5 --retry-all-errors --connect-timeout 20 --speed-limit 1024 --speed-time 60 -fsSL -o /usr/local/bin/alloydb-auth-proxy \
      "https://storage.googleapis.com/alloydb-auth-proxy/v1.18.0/alloydb-auth-proxy.linux.$TARGETARCH" \
 && echo "$sum  /usr/local/bin/alloydb-auth-proxy" | sha256sum -c - \
 && chmod 755 /usr/local/bin/alloydb-auth-proxy
