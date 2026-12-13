# The container of TestEnvResolvesNoGoogleName (test/compat/envdns_test.go):
# the no-egress image of testdata/egress (Python's google-auth, Node's
# google-auth-library and gcp-metadata, iptables), plus the gcloud CLI at
# the version unserved.GcloudVersion pins and Java's
# google-auth-library-oauth2-http with its probe compiled. The Go probe,
# the sink and the scripts are mounted at /egress when it runs.
#
# The steps up to npm ci repeat testdata/egress/Dockerfile word for word, on
# the same base (dependencies.json's testOracles.egressProbeBase), with the
# same requirements.txt, package.json and package-lock.json, so the two
# images share those layers in Docker's cache; keep them in step.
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
 && rm -rf /var/lib/apt/lists/*
# The Python and Node.js packages from lockfiles with every package's hash
# (#2806), as testdata/sqlpscconnectors installs its own: requirements.txt
# (from requirements.in) under --require-hashes, which refuses any
# distribution not hashed there, and package-lock.json under npm ci, which
# installs exactly the lock and checks each package's integrity.
COPY requirements.txt /py-requirements.txt
RUN python3 -m venv /py && /py/bin/pip install --no-cache-dir --require-hashes --no-deps --only-binary=:all: \
      --timeout 60 --retries 5 -r /py-requirements.txt \
 && rm /py-requirements.txt
COPY package.json package-lock.json /node/
RUN cd /node && npm ci --omit=dev --no-audit --no-fund --fetch-timeout=60000 --fetch-retries=5 && npm cache clean --force
RUN apt-get update && apt-get install -y --no-install-recommends curl openjdk-17-jdk-headless maven \
 && rm -rf /var/lib/apt/lists/*
# The archive for this architecture, checked against dependencies.json's
# realTools.googleCloudCli checksums.
RUN case "$(uname -m)" in \
      aarch64) a=arm sum=f40acaca49c9774bca035c96dcf7350a13c09007e906cb4832e91dc36ce11497 ;; \
      x86_64) a=x86_64 sum=42c32b7553c712f71fcf6f124546c0519437f53755f47f9bd0c957998cd6b826 ;; \
      *) echo "no pinned gcloud archive for $(uname -m)" >&2; exit 1 ;; \
    esac \
 && curl --retry 5 --retry-all-errors --connect-timeout 20 --speed-limit 1024 --speed-time 60 -fsSLo /tmp/gcloud.tar.gz "https://dl.google.com/dl/cloudsdk/channels/rapid/downloads/google-cloud-cli-593.0.0-linux-$a.tar.gz" \
 && echo "$sum  /tmp/gcloud.tar.gz" | sha256sum -c - \
 && tar -xzf /tmp/gcloud.tar.gz -C /opt && rm /tmp/gcloud.tar.gz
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
    done \
 && javac -cp '/java/lib/*' -d /java Probe.java && rm -rf /root/.m2
