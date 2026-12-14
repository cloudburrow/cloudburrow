# The official Cloud Storage clients in Go, Python and Java, each as a Cloud
# Run service that reads one object at storage.googleapis.com with no
# endpoint option and no emulator variable (#2689,
# TestRelayServesOfficialClientsByName2689). The Go binary (goreader, from goclient/) is
# compiled by the test into this directory before the build. Only the build
# has a network; the services run on the instance's cluster, whose DNS
# answers googleapis.com with the shared Google API relay. Base images are
# pinned by digest (multi-arch manifest lists).
# Empty unless the build is given a maven-downloads context (#2916: in CI
# the compat parts that build this image, .github/actions/maven-downloads,
# MAVEN_DOWNLOADS_RELAYCLIENTS, which the test passes on): then Maven and
# the jars the java stage fetches come from there, not from Maven Central.
FROM scratch AS maven-downloads

FROM node:24.11.1-bookworm-slim@sha256:48abc13a19400ca3985071e287bd405a1d99306770eb81d61202fb6b65cf0b57 AS java
RUN apt-get update && apt-get install -y --no-install-recommends openjdk-17-jdk-headless ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*
# Apache Maven 3.9, as test/compat/testdata/sqlpscconnectors installs it
# (#2806, #2907): bookworm's Maven 3.8 cannot check what it downloads
# against a committed list. Its release archive, checked against the
# SHA-512 Apache publishes and the SHA-256 .github/scripts/
# maven-downloads.sh pins: CI's copy from the maven-downloads context,
# otherwise from Maven Central, curl waiting out a 429's Retry-After, and
# then from Apache's archive.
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
COPY pom.xml Reader.java /java/
COPY maven.config /java/.mvn/maven.config
COPY maven-checksums.sha256 /java/trusted/checksums.sha256
# Every jar and POM Maven fetches, the dependency plugin's own included, is
# checked against maven-checksums.sha256 by the resolver's trusted-checksums
# post-processor, which maven.config turns on and makes fail on any
# artifact the list lacks (.github/scripts/test-image.sh maven-lock
# relayclients regenerates it after a change to pom.xml). In CI every file
# of the list is in the maven-downloads context's m2, checked against the
# same list, and goes into the local repository first, so Maven fetches
# none of them (main run 49209574142 lost this build to Maven Central three
# times over, #2916). Bounded downloads, retried, as sqlpscconnectors does;
# the transfers are logged (no -q), so a refusal names its HTTP status.
RUN --mount=type=bind,from=maven-downloads,target=/downloads \
    if [ -d /downloads/m2 ]; then mkdir -p /root/.m2 && cp -R /downloads/m2 /root/.m2/repository; fi \
 && cd /java && for i in 1 2 3; do \
      timeout 180 mvn -B -Daether.connector.connectTimeout=20000 -Daether.connector.requestTimeout=30000 \
        org.apache.maven.plugins:maven-dependency-plugin:3.8.1:copy-dependencies -DoutputDirectory=/java/lib && break; \
      [ "$i" = 3 ] && exit 1; sleep 5; \
    done && rm -rf /root/.m2 /java/.mvn /java/trusted \
 && mkdir classes && javac -cp '/java/lib/*' -d classes Reader.java

FROM node:24.11.1-bookworm-slim@sha256:48abc13a19400ca3985071e287bd405a1d99306770eb81d61202fb6b65cf0b57
RUN apt-get update && apt-get install -y --no-install-recommends openjdk-17-jre-headless python3 python3-venv ca-certificates \
 && rm -rf /var/lib/apt/lists/*
RUN python3 -m venv /py && /py/bin/pip install --no-cache-dir 'google-cloud-storage==3.17.2'
COPY --from=java /java/lib /relay/lib
COPY --from=java /java/classes /relay/classes
COPY strip.sh reader.py goreader /relay/
RUN chmod 0755 /relay/strip.sh /relay/goreader
ENTRYPOINT ["/relay/strip.sh"]
