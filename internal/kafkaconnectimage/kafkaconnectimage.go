// Package kafkaconnectimage builds the image of Managed Kafka Connect's
// workers (#2358): Apache Kafka's own Connect runtime, the brokers' image
// pinned by digest, with the connector plugins Google's Connect clusters
// run, each downloaded by the build from its publisher and checked against
// the SHA-256 dependencies.json pins (components.emulatorBackends.managedKafkaConnectPlugins). The image
// is built on the developer's machine, tagged with the content hash of its
// Dockerfile, loaded into the instance's kind nodes and never published.
// A rebuild is skipped when the image exists.
package kafkaconnectimage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// Repository is the local prefix the image is tagged under, one kubelet
// never tries to pull (see internal/images).
const Repository = "dev.local/cloudburrow-kafka-connect"

// Plugin is one connector plugin the image carries.
type Plugin struct {
	// Name is its directory under components.KafkaConnectPluginDir.
	Name string
	// URL is the publisher's download; SHA256 its pinned digest.
	URL, SHA256 string
	// Tar is whether URL is a tar of the plugin's directory; otherwise it
	// is one (shaded) jar.
	Tar bool
	// License is the plugin's licence.
	License string
}

// Plugins are the connector plugins Google's Connect clusters run
// (connect-cluster/connectors-overview, read 2026-12-01), beside Kafka's
// own MirrorMaker 2, which the base image carries. All Apache-2.0.
var Plugins = []Plugin{
	{Name: "pubsub", Tar: false, License: "Apache-2.0",
		URL:    "https://repo1.maven.org/maven2/com/google/cloud/pubsub-group-kafka-connector/1.3.3/pubsub-group-kafka-connector-1.3.3.jar",
		SHA256: "21aca50fb4c06a1fc379a22f595a2c8e3a522ce47b83324b7444d80309699599"},
	{Name: "gcs", Tar: true, License: "Apache-2.0",
		URL:    "https://github.com/Aiven-Open/cloud-storage-connectors-for-apache-kafka/releases/download/v3.4.4/gcs-sink-connector-for-apache-kafka-3.4.4.tar",
		SHA256: "7af6f88806b98e3dbbfce61f955d601aef81e02733d0ec5ceca27252414a81c2"},
	{Name: "bigquery", Tar: true, License: "Apache-2.0",
		URL:    "https://github.com/Aiven-Open/bigquery-connector-for-apache-kafka/releases/download/v2.15.0/bigquery-connector-for-apache-kafka-2.15.0.tar",
		SHA256: "6ec96f84b4472abaef8c3da9707b7b8e6f06895bec3a12f56e64ab63470147b3"},
}

// Dockerfile is the whole image: the plugins fetched and unpacked in a
// stage of their own, copied onto the brokers' image.
func Dockerfile() string {
	var b strings.Builder
	dir := components.KafkaConnectPluginDir
	fmt.Fprintf(&b, "FROM %s AS plugins\nUSER root\nRUN mkdir -p %s /dl\n", components.ManagedKafkaImage, dir)
	for _, p := range Plugins {
		if p.Tar {
			fmt.Fprintf(&b, "ADD --checksum=sha256:%s %s /dl/%s.tar\n", p.SHA256, p.URL, p.Name)
			fmt.Fprintf(&b, "RUN mkdir -p %[1]s/%[2]s && tar -xf /dl/%[2]s.tar -C %[1]s/%[2]s\n", dir, p.Name)
		} else {
			// A remote ADD is 0600 root (and --chmod would apply to the
			// directories it makes too): the worker (appuser) must read it.
			fmt.Fprintf(&b, "ADD --checksum=sha256:%s %s /dl/%s\n", p.SHA256, p.URL, filepath.Base(p.URL))
			fmt.Fprintf(&b, "RUN install -D -m 0644 /dl/%[3]s %[1]s/%[2]s/%[3]s\n", dir, p.Name, filepath.Base(p.URL))
		}
	}
	// The Cloud Storage and BigQuery sinks bundle Conscrypt, whose glibc
	// native library crashes the JVM (SIGSEGV) on the image's Alpine
	// (musl); Netty, gRPC and gax use Conscrypt only when it loads, and
	// fall back to the JDK's TLS without it.
	fmt.Fprintf(&b, "RUN find %s -name 'conscrypt-openjdk-uber-*.jar' -delete\n", dir)
	// Kafka 4 finds connectors by their ServiceLoader manifests; Google's
	// Pub/Sub jar ships none, so Kafka's own tool writes them.
	fmt.Fprintf(&b, "RUN /opt/kafka/bin/connect-plugin-path.sh sync-manifests --plugin-path %s\n", dir)
	fmt.Fprintf(&b, "FROM %s\nUSER root\nCOPY --from=plugins %s %s\n", components.ManagedKafkaImage, dir, dir)
	// Google mounts a Connect cluster's secrets under /var/secrets.
	b.WriteString("RUN mkdir -p /var/secrets && chown appuser:appuser /var/secrets\nUSER appuser\n")
	return b.String()
}

// Tag is the image reference: the Dockerfile's content hash.
func Tag() string {
	h := sha256.Sum256([]byte(Dockerfile()))
	return Repository + ":" + hex.EncodeToString(h[:])[:16]
}

// Runner runs docker; injected for tests.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// Build makes the image for arch (a node architecture) unless it exists,
// and returns its tag.
func Build(ctx context.Context, r Runner, arch string) (string, error) {
	tag := Tag()
	if _, err := r.Run(ctx, "docker", "image", "inspect", tag); err == nil {
		return tag, nil
	}
	dir, err := os.MkdirTemp("", "cloudburrow-kafka-connect-image-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(Dockerfile()), 0o644); err != nil {
		return "", err
	}
	if out, err := r.Run(ctx, "docker", "build", "--platform", "linux/"+arch, "-t", tag, dir); err != nil {
		return "", fmt.Errorf("build %s: %w\n%s", tag, err, out)
	}
	return tag, nil
}
