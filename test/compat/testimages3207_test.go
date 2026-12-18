//go:build compat

package compat

import (
	"context"
	"testing"
)

// The registry images the tests run on this machine's Docker, each a
// prebuilt test image: test/compat/testdata/<name>/Dockerfile is a FROM of
// the image's pin, by digest, and nothing else (#3207, following #3203).
// The tests ran them by their registry references, which the runner's
// Docker lacked, so each docker run, create or pull of one fetched it from
// its registry inside the test, behind gocage's block (main run
// 50300018791's alloydb 21/24 resolved registry-1.docker.io). Now each is
// a local tag that prebuiltTestImage loads or builds, and every docker run
// or create of one passes --pull=never, so a missing image fails there,
// naming it, and is never fetched (test/repo's
// TestTestImagesAreNeverPulled3207).
//
// The compat parts load the images of the tests they run (test-image.sh's
// names, COMPAT_TEST_IMAGE_TESTS_<name>); the images only the nightly
// Dataflow and Spark jobs and functions.yml use (test-image.sh's relayed)
// are built by prebuiltTestImage there, through gocage's build relay,
// outside the cage, as a CI step would.

// xtraBackup80Image is Percona XtraBackup 8.0, components.XtraBackup80Image
// (the Cloud SQL physical backups' and Database Migration Service's).
func xtraBackup80Image(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "xtrabackup80")
	return image
}

// solrImage is Apache Solr 9.8.1 (slim), the official image, Apache-2.0:
// the AlloyDB external search check's server (#2317).
func solrImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "solr")
	return image
}

// curlImage is curlimages/curl, with linux/amd64 and linux/arm64.
func curlImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "curl")
	return image
}

// beamPythonImage is the Apache Beam 2.78.0 Python 3.12 SDK container,
// pinned as internal/beamrun pins it (PythonImages["3.12"]): the SDK the
// tests submit with is the harness the instance runs their pipelines on.
func beamPythonImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "beampython")
	return image
}

// beamJava17Image is Beam 2.78.0's Java 17 SDK container, pinned as
// internal/beamrun pins it (JavaImages["17"]).
func beamJava17Image(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "beamjava17")
	return image
}

// beamJavaBuildImage builds and runs the Java test pipelines:
// maven:3.9.9-eclipse-temurin-17, as internal/beamrun's MavenImage.
func beamJavaBuildImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "mavenjdk17")
	return image
}

// cassandraImage is the Docker official image of Apache Cassandra 4.1.12.
func cassandraImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "cassandra")
	return image
}

// clickhouseImage is ClickHouse's own server image, 25.8.33.6.
func clickhouseImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "clickhouse")
	return image
}

// elasticsearchImage is Elasticsearch OSS 7.10.2, the last Apache-2.0 build.
func elasticsearchImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "elasticsearch")
	return image
}

// activeMQImage is Apache ActiveMQ Classic 6.1.8's image.
func activeMQImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "activemq")
	return image
}

// kafkaImage is Apache Kafka 4.1.1's image, the instance's Managed Service
// for Apache Kafka broker (components.ManagedKafkaImage).
func kafkaImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "kafka")
	return image
}

// apicurioImage is Apicurio Registry 3.1.2's image.
func apicurioImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "apicurio")
	return image
}

// sparkPythonImage is python:3.12-slim (Debian), the custom Spark
// container's base (#2104).
func sparkPythonImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "sparkpython")
	return image
}

// registryImage is the Distribution registry 2.8.3, the local registry the
// Functions builds publish to.
func registryImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "registry")
	return image
}
