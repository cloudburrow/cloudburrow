#!/bin/sh
# A Dataflow job's Java worker pool (internal/beamrun, #2215), in the
# Apache Beam Java SDK's container: Beam's ExternalWorkerService (through
# CbWorkerService, which gives each worker pipeline options of its own), on the
# SDK harness's jars and the job's staged jars (which the launcher copied
# to /cb/java/jars), with the job's pipeline options (PIPELINE_OPTIONS)
# and the instance's credentials (CbCredentialFactory). It trusts the
# job's CA (/cb/tls/ca.pem), whose certificate the relay answers TLS with
# on BigQuery's port, for BigQueryIO's Storage Read and Write API clients.
set -e
CP="/opt/apache/beam/jars/*:/cb/java/jars/*"
mkdir -p /tmp/cbcred
javac -nowarn -d /tmp/cbcred -cp "$CP" /cb/java/CbCredentialFactory.java /cb/java/CbWorkerService.java
TRUST=""
if [ -f /cb/tls/ca.pem ]; then
  JH="${JAVA_HOME:-$(dirname "$(dirname "$(readlink -f "$(command -v java)")")")}"
  cp "$JH/lib/security/cacerts" /tmp/cb-trust.jks
  chmod 600 /tmp/cb-trust.jks
  keytool -importcert -noprompt -alias cloudburrow-dataflow -file /cb/tls/ca.pem \
    -keystore /tmp/cb-trust.jks -storepass changeit >/dev/null 2>&1
  # And the job's public CAs (beamrun's writePublicCAs): a server whose
  # certificate is publicly trusted on Google (a Managed Service for
  # Apache Kafka broker's) is of the instance's own CA here.
  for f in /cb/tls/public-ca-*.pem; do
    if [ -f "$f" ]; then
      keytool -importcert -noprompt -alias "cloudburrow-$(basename "$f" .pem)" -file "$f" \
        -keystore /tmp/cb-trust.jks -storepass changeit >/dev/null 2>&1 || true
    fi
  done
  TRUST="-Djavax.net.ssl.trustStore=/tmp/cb-trust.jks -Djavax.net.ssl.trustStorePassword=changeit"
  # google-api-client's GoogleUtils trusts only its own google.p12, a
  # classpath resource, whatever the JVM's trust store: Cloud Storage's
  # Hadoop connector (an Iceberg Hadoop catalog's gs:// warehouse, #2256)
  # dials storage.googleapis.com with it. The one first on the classpath
  # holds the JDK's roots and the job's CA (its password GoogleUtils').
  mkdir -p /tmp/cbtrust/com/google/api/client/googleapis
  keytool -importkeystore -noprompt -srckeystore /tmp/cb-trust.jks -srcstorepass changeit \
    -destkeystore /tmp/cbtrust/com/google/api/client/googleapis/google.p12 -deststoretype PKCS12 \
    -deststorepass notasecret >/dev/null 2>&1
fi
PIPELINE_OPTIONS="$(cat /cb/java/options.json)"
export PIPELINE_OPTIONS
# shellcheck disable=SC2086
exec java -Xmx2g -XX:+UseParallelGC $TRUST -javaagent:/opt/apache/beam/jars/open-module-agent.jar \
  -cp "/tmp/cbtrust:/opt/apache/beam/jars/*:/tmp/cbcred:/cb/java/jars/*" CbWorkerService
