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
# testdata/alloydbconnectors does (#2258).
FROM node:24.11.1-bookworm-slim@sha256:48abc13a19400ca3985071e287bd405a1d99306770eb81d61202fb6b65cf0b57 AS base
RUN printf '%s\n' 'Acquire::Retries "5";' > /etc/apt/apt.conf.d/80cloudburrow-snapshot \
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
RUN cd /java && mvn -q -B dependency:copy-dependencies -DoutputDirectory=/java/lib && rm -rf /root/.m2 \
 && mkdir classes && javac -cp '/java/lib/*' -d classes Probe.java
RUN jlink --no-header-files --no-man-pages --compress=2 --output /jre \
      --add-modules java.base,java.desktop,java.management,java.naming,java.net.http,java.security.jgss,java.security.sasl,java.sql,jdk.jfr,jdk.unsupported,jdk.crypto.ec,jdk.crypto.cryptoki,jdk.naming.dns,jdk.localedata

FROM base
RUN apt-get update && apt-get install -y --no-install-recommends python3 python3-venv ca-certificates \
 && rm -rf /var/lib/apt/lists/*
RUN python3 -m venv /py && /py/bin/pip install --no-cache-dir \
    cloud-sql-python-connector[pg8000,pymysql]==1.24.1 pg8000==1.31.7 PyMySQL==1.2.4
COPY package.json /node/package.json
RUN cd /node && npm install --omit=dev --no-audit --no-fund && npm cache clean --force \
 && rm -rf /usr/local/lib/node_modules /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack /opt/yarn-*
COPY --from=java /java /java
COPY --from=java /jre /jre
# probe.mjs beside node_modules, where Node resolves its imports from.
COPY probe.mjs /node/probe.mjs
COPY probe.py /probe/probe.py
