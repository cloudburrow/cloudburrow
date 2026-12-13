# The official Cloud Storage clients in Go, Python and Java, each as a Cloud
# Run service that reads one object at storage.googleapis.com with no
# endpoint option and no emulator variable (#2689,
# TestRelayServesOfficialClientsByName2689). The Go binary (goreader, from goclient/) is
# compiled by the test into this directory before the build. Only the build
# has a network; the services run on the instance's cluster, whose DNS
# answers googleapis.com with the shared Google API relay. Base images are
# pinned by digest (multi-arch manifest lists).
FROM node:24.11.1-bookworm-slim@sha256:48abc13a19400ca3985071e287bd405a1d99306770eb81d61202fb6b65cf0b57 AS java
RUN apt-get update && apt-get install -y --no-install-recommends openjdk-17-jdk-headless maven ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY pom.xml Reader.java /java/
# Bounded downloads, retried, as test/compat/testdata/sqlpscconnectors does.
RUN cd /java && for i in 1 2 3; do \
      timeout 180 mvn -B -q -Dmaven.wagon.rto=30000 -Daether.connector.connectTimeout=20000 -Daether.connector.requestTimeout=20000 \
        org.apache.maven.plugins:maven-dependency-plugin:3.8.1:copy-dependencies -DoutputDirectory=/java/lib && break; \
      [ "$i" = 3 ] && exit 1; sleep 5; \
    done && rm -rf /root/.m2 \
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
