// Package kafkaconnectimage builds the image of Managed Kafka Connect's
// workers (#2358): Apache Kafka's own Connect runtime, the brokers' image
// pinned by digest, with the connector plugins Google's Connect clusters
// run, each downloaded from its publisher (Fetch, with retries, into the
// state directory's cache) and checked against the SHA-256
// dependencies.json pins
// (components.emulatorBackends.managedKafkaConnectPlugins). The image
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
	// Tar is whether URL is a tar of the plugin's directory (gzipped when
	// Gzip); otherwise it is one (shaded) jar.
	Tar, Gzip bool
	// License is the plugin's licence.
	License string
}

// Plugins are the connector plugins Google's Connect clusters run
// (connect-cluster/connectors-overview, read 2026-12-01), beside Kafka's
// own MirrorMaker 2, which the base image carries. All Apache-2.0.
// Round 4 adds Debezium's PostgreSQL connector, Google's Cloud SQL for
// PostgreSQL Source and Generic PostgreSQL Source: 3.4.3.Final, the
// release built against Kafka 4.1.1, the workers' runtime.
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
	{Name: DebeziumPostgres, Tar: true, Gzip: true, License: "Apache-2.0",
		URL:    "https://repo1.maven.org/maven2/io/debezium/debezium-connector-postgres/3.4.3.Final/debezium-connector-postgres-3.4.3.Final-plugin.tar.gz",
		SHA256: "7a4f5899fd31977ff1f1b7166619ed81c3df243cc3fbc29ebc7a89b5f0d61ebd"},
}

// DebeziumPostgres is the Debezium PostgreSQL plugin's directory name.
const DebeziumPostgres = "debezium-postgres"

// debeziumDir is where the plugin's tar unpacks its jars.
const debeziumDir = DebeziumPostgres + "/debezium-connector-postgres"

// debeziumProtobuf is the protobuf-java the Debezium plugin bundles (for
// its decoderbufs decoder, which Google's connectors do not use: they
// set plugin.name=pgoutput); the socket factory's newer one replaces it,
// as one class loader cannot hold both.
const debeziumProtobuf = "protobuf-java-3.25.5.jar"

// MavenCentral is where SocketFactoryJars are downloaded from.
const MavenCentral = "https://repo1.maven.org/maven2/"

// SocketFactoryJars are Google's Cloud SQL JDBC Socket Factory for
// PostgreSQL (com.google.cloud.sql:postgres-socket-factory 1.31.1,
// Apache-2.0, GoogleCloudPlatform/cloud-sql-jdbc-socket-factory) and its
// runtime dependencies as Maven resolves them, each a path under
// MavenCentral and its SHA-256, added to the Debezium plugin's directory
// so the PostgreSQL driver there loads it (driver.socketFactory). Google
// publishes no jar with the dependencies for 1.31.1. Left out: the
// PostgreSQL driver (the plugin's own) and Conscrypt (its glibc library
// crashes the JVM on the image's musl, as the sinks' does). jnr stays:
// the socket factory's classes link against jnr-unixsocket even when no
// Unix socket is used (NoClassDefFoundError without it). Every jar is
// Apache-2.0, BSD, MIT or, for jnr-posix, EPL-2.0 (offered as EPL-2.0,
// GPL-2.0 or LGPL-2.1; EPL-2.0 is taken), and jffi is taken under
// Apache-2.0 (offered with LGPL-3.0).
var SocketFactoryJars = []MavenJar{
	{"com/github/jnr/jffi/1.4.3/jffi-1.4.3-native.jar", "278915be4feba64d6050aab4bbfb255d5daad494ac442e4826da55d2ac81cfe5"},
	{"com/github/jnr/jffi/1.4.3/jffi-1.4.3.jar", "402f3c4652ff33ef3c9deb81ee3e9487bd62a91605fe1f2bdf2e2d6f2f4bb4ff"},
	{"com/github/jnr/jnr-a64asm/1.0.0/jnr-a64asm-1.0.0.jar", "53ae5ea7fa5c284e8279aa348e7b9de4548b0cae10bfd058fa217c791875e4cf"},
	{"com/github/jnr/jnr-constants/0.11.2/jnr-constants-0.11.2.jar", "1abad8ddc450d415ee6fc62bfd3c87b9db58e71b8b2e3b04c87570f78f66e526"},
	{"com/github/jnr/jnr-enxio/0.33.4/jnr-enxio-0.33.4.jar", "820b5fa596de96215b1be53e4bae1f30cb9918279d1c15bd701c76e9a86089e6"},
	{"com/github/jnr/jnr-ffi/2.3.4/jnr-ffi-2.3.4.jar", "f10a28b95357f5f69d5d6c1d55949a1615eca58ed13aa6cace9ec3cc3408e66b"},
	{"com/github/jnr/jnr-posix/3.2.5/jnr-posix-3.2.5.jar", "5eaed1ec22b9039af31b0b5dfa7a2a835e34ee0f07dbfc081c3deb66218c75bc"},
	{"com/github/jnr/jnr-unixsocket/0.39.6/jnr-unixsocket-0.39.6.jar", "6bcbb65828e43d44e7581882e13a031c9941e09e57a62d58e6bb2c73d2dd3eb6"},
	{"com/github/jnr/jnr-x86asm/1.0.2/jnr-x86asm-1.0.2.jar", "39f3675b910e6e9b93825f8284bec9f4ad3044cd20a6f7c8ff9e2f8695ebf21e"},
	{"com/google/android/annotations/4.1.1.4/annotations-4.1.1.4.jar", "ba734e1e84c09d615af6a09d33034b4f0442f8772dec120efb376d86a565ae15"},
	{"com/google/api-client/google-api-client/2.9.2/google-api-client-2.9.2.jar", "04b6b433367e770541c1912a5a9820d00e0697b71490e56beccbd120e5949e07"},
	{"com/google/api/api-common/2.73.0/api-common-2.73.0.jar", "23783188616b1c7fbf824ef3d35e93259b502add3525f6cd6ac76976153ef4a5"},
	{"com/google/api/gax-grpc/2.90.0/gax-grpc-2.90.0.jar", "b06677e089f180e92dd6d4f71f085e0ce77d0f88a3851a29f3aec042fb965f19"},
	{"com/google/api/gax-httpjson/2.90.0/gax-httpjson-2.90.0.jar", "8cbb30d590e6e0803ecd262609259753e28c586d490e7e12aa6a36aa1167ba79"},
	{"com/google/api/gax/2.90.0/gax-2.90.0.jar", "ee01817f9eebd092467157a1573453cac0181ba20d547bbe5e61d04c014897dd"},
	{"com/google/api/grpc/proto-google-cloud-sql-v1/0.8.0/proto-google-cloud-sql-v1-0.8.0.jar", "d797312d952c3f228b5d468c05e012a59f7cfc6abe9b55a20925ca0d841c2f69"},
	{"com/google/api/grpc/proto-google-cloud-sql-v1beta4/0.8.0/proto-google-cloud-sql-v1beta4-0.8.0.jar", "d5031dd204441ee2f28ae75a2806fe760f8ada811dc90ebecd11af01453beab8"},
	{"com/google/api/grpc/proto-google-common-protos/2.81.0/proto-google-common-protos-2.81.0.jar", "b5137e9a6371c2211e12b8d712ebe7aff0b470d7576900e8311bbe80a1fa34a4"},
	{"com/google/api/grpc/proto-google-iam-v1/1.76.0/proto-google-iam-v1-1.76.0.jar", "d4176ac1ba1bc4a38ad9a4ba2e62cbf5138ddba54984f8e7fc1d6d517278e8cb"},
	{"com/google/apis/google-api-services-sqladmin/v1beta4-rev20261018-2.9.2/google-api-services-sqladmin-v1beta4-rev20261018-2.9.2.jar", "bb46ebcc556550d6c788596b610e495d1dd71b145f9f262312bc9cd6dfc3338b"},
	{"com/google/auth/google-auth-library-credentials/1.57.0/google-auth-library-credentials-1.57.0.jar", "fef8ff77d1744ba602ab03f4f433b028cf5d5ca94ec16d40995108a8ff9a0b3a"},
	{"com/google/auth/google-auth-library-oauth2-http/1.57.0/google-auth-library-oauth2-http-1.57.0.jar", "963923912941b4f75750820879d601794ca378812ec3d124e9da85e502d0993d"},
	{"com/google/auto/value/auto-value-annotations/1.11.0/auto-value-annotations-1.11.0.jar", "5a055ce4255333b3346e1a8703da5bf8ff049532286fdcd31712d624abe111dd"},
	{"com/google/cloud/google-cloud-sql/0.8.0/google-cloud-sql-0.8.0.jar", "7edda3612dd48b0e5410d42fc4aa2fb2128e82b56a1d3bec0da2fbc54ac4b7db"},
	{"com/google/cloud/sql/jdbc-socket-factory-core/1.31.1/jdbc-socket-factory-core-1.31.1.jar", "86850902113db63fcb6684c6ba184c17aa303728157f61898d59e2fd595862bf"},
	{"com/google/cloud/sql/postgres-socket-factory/1.31.1/postgres-socket-factory-1.31.1.jar", "b66b778cf0796b2f17b6ea4e3a17342e62e27df2eec5c43c76a5047a4f6d4f63"},
	{"com/google/cloud/sql/schemas/1.31.1/schemas-1.31.1.jar", "137679299783a4ad2711ef3e82269ac9396bb4fa037b2b783cbbe76d23678de0"},
	{"com/google/code/findbugs/jsr305/3.0.2/jsr305-3.0.2.jar", "766ad2a0783f2687962c8ad74ceecc38a28b9f72a2d085ee438b7813e928d0c7"},
	{"com/google/code/gson/gson/2.11.0/gson-2.11.0.jar", "57928d6e5a6edeb2abd3770a8f95ba44dce45f3b23b7a9dc2b309c581552a78b"},
	{"com/google/errorprone/error_prone_annotations/2.52.0/error_prone_annotations-2.52.0.jar", "24822b246a2da324006fc5a1c940b1d2cf9cd716e530155c39fea695d5ab01c4"},
	{"com/google/guava/failureaccess/1.0.3/failureaccess-1.0.3.jar", "cbfc3906b19b8f55dd7cfd6dfe0aa4532e834250d7f080bd8d211a3e246b59cb"},
	{"com/google/guava/guava/33.8.0-jre/guava-33.8.0-jre.jar", "97b79ec3f2c0a6313a0c2df51ce1abdf8907e6531803467b81efcaaf99b35161"},
	{"com/google/guava/listenablefuture/9999.0-empty-to-avoid-conflict-with-guava/listenablefuture-9999.0-empty-to-avoid-conflict-with-guava.jar", "b372a037d4230aa57fbeffdef30fd6123f9c0c2db85d0aced00c91b974f33f99"},
	{"com/google/http-client/google-http-client-apache-v2/2.0.0/google-http-client-apache-v2-2.0.0.jar", "9dfeedb952d2f0351dabc3327c42d87431acba63ad15eee272282af56ec033ab"},
	{"com/google/http-client/google-http-client-gson/2.2.0/google-http-client-gson-2.2.0.jar", "3242dc7e91d355d118a355c5d586271bedfeb84c3f2f6fa2f3b9b42503a4dc59"},
	{"com/google/http-client/google-http-client/2.2.0/google-http-client-2.2.0.jar", "36cea7079c550aeb12fa7366a1ae65d503eaf15bcfc4f50124fde2a8f784e568"},
	{"com/google/j2objc/j2objc-annotations/3.0.0/j2objc-annotations-3.0.0.jar", "88241573467ddca44ffd4d74aa04c2bbfd11bf7c17e0c342c94c9de7a70a7c64"},
	{"com/google/oauth-client/google-oauth-client/1.39.0/google-oauth-client-1.39.0.jar", "27fc61ee2d526e33d31350b5ea383091c0879345e261f9b2e6fcc97a20c86f88"},
	{"com/google/protobuf/protobuf-java-util/4.33.6/protobuf-java-util-4.33.6.jar", "8e40de8e522770e83eb445bfad0fb55ede64648faf70367f27e62c4a578b90b4"},
	{"com/google/protobuf/protobuf-java/4.36.2/protobuf-java-4.36.2.jar", "0773e72eaf375e1285df330575bfec5bda5da674d544d0e142a17f89c8f754da"},
	{"com/google/re2j/re2j/1.8/re2j-1.8.jar", "7b52c72156dd7f98b3237a5b35c1d34fba381b21048c89208913ad80a45dfbd7"},
	{"commons-codec/commons-codec/1.17.1/commons-codec-1.17.1.jar", "f9f6cb103f2ddc3c99a9d80ada2ae7bf0685111fd6bffccb72033d1da4e6ff23"},
	{"dev/cel/common/0.13.0/common-0.13.0.jar", "d4ccdb74ce41ddf06c53d13750eafda6a0ce500c36df15280b3d0e4cd9bf7a21"},
	{"dev/cel/protobuf/0.13.0/protobuf-0.13.0.jar", "d343b22e4d1507c636fca5d61c8272f2394a3fd0c1e1729568a8f575a9002143"},
	{"dev/cel/runtime/0.13.0/runtime-0.13.0.jar", "3deaba45e430e26370953c6982d0c4f6421a1fac575f9be06f5687e0f982d005"},
	{"dnsjava/dnsjava/3.7.1/dnsjava-3.7.1.jar", "aaa254e46bc92161296ac52678e617e028c62947fface075508df2210875558c"},
	{"io/grpc/grpc-alts/1.83.0/grpc-alts-1.83.0.jar", "423d2932b6dbdf5022b3edabd6784e36135282196c337d04ecb6fd078a6e318e"},
	{"io/grpc/grpc-api/1.85.1/grpc-api-1.85.1.jar", "159371ce7ecb1de72f910571436f7866baa595c820271fcb930961212b7c6363"},
	{"io/grpc/grpc-auth/1.83.0/grpc-auth-1.83.0.jar", "1111a6f70ba238c80649dbc25bcf6bbf72798198020a817975f059faa0072e2c"},
	{"io/grpc/grpc-context/1.70.0/grpc-context-1.70.0.jar", "eb2824831c0ac03e741efda86b141aa863a481ebc4aaf5a5c1f13a481dbb40ff"},
	{"io/grpc/grpc-core/1.83.0/grpc-core-1.83.0.jar", "d69fee3874ba1af9cb55dc06bd678567b3d90dff2ba2d0fd65f5224085246f59"},
	{"io/grpc/grpc-googleapis/1.83.0/grpc-googleapis-1.83.0.jar", "bb08c1e456cf9829a42451405f36be0c97a77249470bccacf06283132811556d"},
	{"io/grpc/grpc-inprocess/1.83.0/grpc-inprocess-1.83.0.jar", "2be7fd8a079f6e04bae3b8ce4ae874d1846f0ea253b001fce149f7e5130f1985"},
	{"io/grpc/grpc-netty-shaded/1.83.0/grpc-netty-shaded-1.83.0.jar", "c84635f7ab38d7efc57dbd5274349f776f5ac88d69e2ec2405b20d420f77ae6c"},
	{"io/grpc/grpc-protobuf-lite/1.83.0/grpc-protobuf-lite-1.83.0.jar", "af588bc8046963b6d56770a7804303a6815b0e6cf1efb3f4a2f4f951209e7a3b"},
	{"io/grpc/grpc-protobuf/1.83.0/grpc-protobuf-1.83.0.jar", "a471cee26a10c46e9ce186854bfc7c300db0b8aef4e35a5a2ff30d93faf34f67"},
	{"io/grpc/grpc-services/1.83.0/grpc-services-1.83.0.jar", "d52fee092b21842a0387222cf9dead2bcd314347deb134982c910889fa9557be"},
	{"io/grpc/grpc-stub/1.83.0/grpc-stub-1.83.0.jar", "b51b11f4cf48e413a676cb39345b1a9db88943fc64db081bf8e711e16e25680b"},
	{"io/grpc/grpc-util/1.83.0/grpc-util-1.83.0.jar", "a69e1545047b350627b314dd74e989b7035e0db8e67fb7c519b57d664711a92d"},
	{"io/grpc/grpc-xds/1.83.0/grpc-xds-1.83.0.jar", "bf9621a87ccdb45dd42c3770dcdb42635a5b0a011b3302f67d17e8d1e82b6ede"},
	{"io/opencensus/opencensus-api/0.31.1/opencensus-api-0.31.1.jar", "f1474d47f4b6b001558ad27b952e35eda5cc7146788877fc52938c6eba24b382"},
	{"io/opencensus/opencensus-contrib-http-util/0.31.1/opencensus-contrib-http-util-0.31.1.jar", "3ea995b55a4068be22989b70cc29a4d788c2d328d1d50613a7a9afd13fdd2d0a"},
	{"io/perfmark/perfmark-api/0.27.0/perfmark-api-0.27.0.jar", "c7b478503ec524e55df19b424d46d27c8a68aeb801664fadd4f069b71f52d0f6"},
	{"org/apache/httpcomponents/httpclient/4.5.14/httpclient-4.5.14.jar", "c8bc7e1c51a6d4ce72f40d2ebbabf1c4b68bfe76e732104b04381b493478e9d6"},
	{"org/apache/httpcomponents/httpcore/4.4.16/httpcore-4.4.16.jar", "6c9b3dd142a09dc468e23ad39aad6f75a0f2b85125104469f026e52a474e464f"},
	{"org/codehaus/mojo/animal-sniffer-annotations/1.27/animal-sniffer-annotations-1.27.jar", "cfd7e51a828fe6b98bc0dbb99e34900c9e9012322cb9ddd57fd8dd0b02da5e27"},
	{"org/jspecify/jspecify/1.0.1/jspecify-1.0.1.jar", "070d75f261fe4c5b8202508366715f7f2d4660f88c8ef7e6d3575e48c9683b66"},
	{"org/ow2/asm/asm-analysis/9.11.1/asm-analysis-9.11.1.jar", "3a91769287d0a186333d6e384e5d4eec37e4b8f705dcf920ff4aea4cc452fac2"},
	{"org/ow2/asm/asm-commons/9.11.1/asm-commons-9.11.1.jar", "6a5095ec53726156a78b2cd2efd45bc4e877754eca7c234f61224a53d6bfa661"},
	{"org/ow2/asm/asm-tree/9.11.1/asm-tree-9.11.1.jar", "2b15c3c1b288a9fad3bb2cd6d988ba9521554914ed1f2a2029141fa3f483154a"},
	{"org/ow2/asm/asm-util/9.11.1/asm-util-9.11.1.jar", "23fdffacdfc38f447cbd8b80e058f462451fa5d4709e437067d530fa6513579d"},
	{"org/ow2/asm/asm/9.11.1/asm-9.11.1.jar", "ae4e6e10d59d0a1500317764b21881ad883f8550e33c66e6142f7032c6fb566c"},
	{"org/slf4j/slf4j-api/2.0.20/slf4j-api-2.0.20.jar", "7e1446499b359675d8aabe6af2de86b85e72ae8a2a932c0b40d0e5ba57097439"},
	{"org/threeten/threeten-extra/1.8.0/threeten-extra-1.8.0.jar", "51e4d21edc4e9447f7760c050e0baee75d7d973f387ba605a17abdc4d24fd6d8"},
	{"org/threeten/threetenbp/1.7.0/threetenbp-1.7.0.jar", "857917d2319a4e92dc1c5e3aeb75a0dac84445ed315e7ac3d82bb8d2b298977f"},
}

// MavenJar is one jar on Maven Central: its path there and its SHA-256.
type MavenJar struct{ Path, SHA256 string }

// Dockerfile is the whole image: the plugins, fetched and checked by
// Fetch into the build context's dl/ (Build), checked again against the
// pins written here (which the Tag hashes) and unpacked in a stage of
// their own, copied onto the brokers' image.
func Dockerfile() string {
	var b strings.Builder
	dir := components.KafkaConnectPluginDir
	fmt.Fprintf(&b, "FROM %s AS plugins\nUSER root\nRUN mkdir -p %s\nCOPY dl/ /dl/\n", components.ManagedKafkaImage, dir)
	b.WriteString("COPY <<EOF /dl/SHA256SUMS\n")
	for _, d := range Downloads() {
		fmt.Fprintf(&b, "%s  %s\n", d.SHA256, d.File)
	}
	b.WriteString("EOF\nRUN cd /dl && sha256sum -c SHA256SUMS\n")
	for _, p := range Plugins {
		if p.Tar {
			z := ""
			if p.Gzip {
				z = "z"
			}
			fmt.Fprintf(&b, "RUN mkdir -p %[1]s/%[2]s && tar -x%[3]sf /dl/%[2]s.tar -C %[1]s/%[2]s\n", dir, p.Name, z)
		} else {
			fmt.Fprintf(&b, "RUN install -D -m 0644 /dl/%[3]s %[1]s/%[2]s/%[3]s\n", dir, p.Name, filepath.Base(p.URL))
		}
	}
	// Google's Cloud SQL socket factory beside Debezium's PostgreSQL
	// driver, in the plugin's class loader.
	fmt.Fprintf(&b, "RUN install -m 0644 /dl/sf/*.jar %[1]s/%[2]s/ && rm %[1]s/%[2]s/%[3]s\n", dir, debeziumDir, debeziumProtobuf)
	// The Cloud Storage and BigQuery sinks bundle Conscrypt, whose glibc
	// native library crashes the JVM (SIGSEGV) on the image's Alpine
	// (musl); Netty, gRPC and gax use Conscrypt only when it loads, and
	// fall back to the JDK's TLS without it.
	fmt.Fprintf(&b, "RUN find %s -name 'conscrypt-openjdk-uber-*.jar' -delete\n", dir)
	// Kafka 4 finds connectors by their ServiceLoader manifests; Google's
	// Pub/Sub jar ships none, so Kafka's own tool writes them.
	fmt.Fprintf(&b, "RUN /opt/kafka/bin/connect-plugin-path.sh sync-manifests --plugin-path %s\n", dir)
	fmt.Fprintf(&b, "FROM %s\nUSER root\nCOPY --from=plugins %s %s\n", components.ManagedKafkaImage, dir, dir)
	// Google mounts a Connect cluster's secrets under /var/secrets. The
	// workers add the instance's CA to the JDK's own trust store at start:
	// google-api-client (the Cloud SQL socket factory's Admin API client)
	// reads $JAVA_HOME/lib/security/cacerts, not javax.net.ssl.trustStore.
	b.WriteString("RUN mkdir -p /var/secrets && chown appuser:appuser /var/secrets \"$JAVA_HOME/lib/security/cacerts\"\nUSER appuser\n")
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

// BuildOptions tunes Build.
type BuildOptions struct {
	// Cache is the directory the downloads are kept in (CacheDir of the
	// state directory's prefetch cache); empty is a temporary one.
	Cache string
	// Fetch tunes the downloads.
	Fetch FetchOptions
	// BaseArchive is the offline cache's archive of the brokers' image
	// (components.ManagedKafkaImage), which `cloudburrow prefetch` stores
	// (#2695); "" none. When Docker lacks the image, Build loads it from
	// there before building, so the build pulls nothing: offline, or
	// behind an egress block, Docker could not pull it.
	BaseArchive string
}

// loadBase loads the brokers' image into Docker from archive when Docker
// lacks it and archive exists; otherwise the build pulls it, as before.
func loadBase(ctx context.Context, r Runner, archive string) error {
	base := components.ManagedKafkaImage
	if archive == "" {
		return nil
	}
	if _, err := r.Run(ctx, "docker", "image", "inspect", base); err == nil {
		return nil
	}
	if info, err := os.Stat(archive); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil
	}
	if out, err := r.Run(ctx, "docker", "load", "--quiet", "--input", archive); err != nil {
		return fmt.Errorf("load %s from the offline cache (%s): %w\n%s", base, archive, err, out)
	}
	if _, err := r.Run(ctx, "docker", "image", "inspect", base); err != nil {
		return fmt.Errorf("loaded %s, but Docker does not find %s: %w", archive, base, err)
	}
	return nil
}

// Build makes the image for arch (a node architecture) unless it exists,
// and returns its tag.
func Build(ctx context.Context, r Runner, arch string, o BuildOptions) (string, error) {
	tag := Tag()
	if _, err := r.Run(ctx, "docker", "image", "inspect", tag); err == nil {
		return tag, nil
	}
	dir, err := os.MkdirTemp("", "cloudburrow-kafka-connect-image-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := loadBase(ctx, r, o.BaseArchive); err != nil {
		return "", err
	}
	cache := o.Cache
	if cache == "" {
		cache = filepath.Join(dir, "cache")
	}
	paths, err := Fetch(ctx, cache, o.Fetch)
	if err != nil {
		return "", err
	}
	bctx := filepath.Join(dir, "context")
	if err := stage(bctx, paths); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(bctx, "Dockerfile"), []byte(Dockerfile()), 0o644); err != nil {
		return "", err
	}
	if out, err := r.Run(ctx, "docker", "build", "--platform", "linux/"+arch, "-t", tag, bctx); err != nil {
		return "", fmt.Errorf("build %s: %w\n%s", tag, err, out)
	}
	return tag, nil
}
