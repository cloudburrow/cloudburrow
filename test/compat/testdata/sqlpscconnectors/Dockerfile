# The root filesystem TestCloudSQLConnectorsPSCJavaPythonNode* (#2348,
# test/compat/cloudsqlconnectorpsclangs2348_test.go) copies onto a Compute
# Engine VM and runs the connectors in with chroot: Google's Cloud SQL Java
# connector (the JDBC socket factory), Python connector and Node.js
# connector, each pinned, with their drivers and the probes. The VM is on the
# instance's VPC network, where Private Service Connect names resolve, and
# reaches nothing outside the machine, so every package is installed here, at
# build time; nothing runs a connector or a Google client in this build.
#
# The Debian archive at one fixed time through snapshot.debian.org, as
# testdata/alloydbconnectors does (#2258), a stalled connection given up
# after 30 s and retried.
FROM node:24.11.1-bookworm-slim@sha256:48abc13a19400ca3985071e287bd405a1d99306770eb81d61202fb6b65cf0b57 AS base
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

# The Java connector's jars (Maven copies them), the probe, compiled, and a
# Java runtime of the modules they use (jdeps --print-module-deps, plus the
# EC and DNS providers TLS and the connector's TXT lookups load by name),
# small enough to copy onto the VM.
FROM base AS java
RUN apt-get update && apt-get install -y --no-install-recommends openjdk-17-jdk-headless maven ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY pom.xml Probe.java /java/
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
    done && rm -rf /root/.m2 \
 && mkdir classes && javac -cp '/java/lib/*' -d classes Probe.java
RUN jlink --no-header-files --no-man-pages --compress=2 --output /jre \
      --add-modules java.base,java.desktop,java.management,java.naming,java.net.http,java.security.jgss,java.security.sasl,java.sql,jdk.jfr,jdk.unsupported,jdk.crypto.ec,jdk.crypto.cryptoki,jdk.naming.dns,jdk.localedata

FROM base
RUN apt-get update && apt-get install -y --no-install-recommends python3 python3-venv ca-certificates \
 && rm -rf /var/lib/apt/lists/*
# The Python and Node.js packages from lockfiles with every package's hash
# (#2806): requirements.txt (pip-compile style, from requirements.in) under
# --require-hashes, which refuses any distribution not hashed there, and
# package-lock.json under npm ci, which installs exactly the lock and checks
# each package's integrity. The same packages on every build, whatever the
# registries publish meanwhile.
COPY requirements.txt /py-requirements.txt
RUN python3 -m venv /py && /py/bin/pip install --no-cache-dir --require-hashes --no-deps --only-binary=:all: \
      --timeout 60 --retries 5 -r /py-requirements.txt \
 && rm /py-requirements.txt
COPY package.json package-lock.json /node/
RUN cd /node && npm ci --omit=dev --no-audit --no-fund --fetch-timeout=60000 --fetch-retries=5 && npm cache clean --force \
 && rm -rf /usr/local/lib/node_modules /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack /opt/yarn-*
COPY --from=java /java /java
COPY --from=java /jre /jre
# probe.mjs beside node_modules, where Node resolves its imports from.
COPY probe.mjs /node/probe.mjs
COPY probe.py /probe/probe.py
