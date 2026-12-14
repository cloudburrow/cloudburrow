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
RUN apt-get update && apt-get install -y --no-install-recommends curl openjdk-17-jdk-headless \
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
COPY pom.xml Probe.java /java/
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
    done \
 && javac -cp '/java/lib/*' -d /java Probe.java && rm -rf /root/.m2 /java/.mvn /java/trusted
