package components

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ManagedKafkaImage is the brokers' image of Managed Service for Apache
// Kafka (#2358): Apache Kafka's official image, Apache-2.0, pinned by its
// index digest (linux/amd64 and linux/arm64), run in KRaft mode. Managed
// Kafka Connect's workers are built on it (ManagedKafkaConnectImage).
const ManagedKafkaImage = "apache/kafka:4.1.1@sha256:0bc1bb2478f45b6cea78864df86acdc11e8df2c5172477819a4d12942cbe5d40"

// ManagedKafkaVersion is the Kafka version ManagedKafkaImage runs.
const ManagedKafkaVersion = "4.1.1"

// The brokers' listeners (#2358 round 2), each SASL over plaintext: the
// cluster's network carries nothing a client did not authenticate.
//
//   - CLIENT is the one clients reach, through the SASL_SSL front, which
//     authenticates them as Google does and then signs in to the broker as
//     the same principal, with SCRAM-SHA-512 and a password only the front
//     holds, so the broker's authorizer sees User:EMAIL. It takes PLAIN too,
//     for CloudBurrow's own admin client. It advertises the cluster's
//     broker names at Google's port, 9092.
//   - INTERNAL is the brokers' own, and Managed Kafka Connect's workers':
//     PLAIN for CloudBurrow's admin user, SCRAM-SHA-512 for the project's
//     Managed Kafka service agent, the principal Google's Connect workers
//     sign in as.
//   - MTLS is the one mTLS clients reach (#2358 round 3), through the
//     front's mTLS listener, which checks their certificate and signs in
//     as its mapped principal, with SCRAM-SHA-512. It advertises the
//     broker names at Google's mTLS port, 9192.
//   - CONTROLLER is broker 0's KRaft controller, PLAIN as the admin user.
const (
	KafkaClientPort     = 9092
	KafkaControllerPort = 9093
	KafkaInternalPort   = 9094
	KafkaMTLSPort       = 9095
	// KafkaAdvertisedMTLSPort is the port the MTLS listener's names are
	// advertised at: Google's mTLS port.
	KafkaAdvertisedMTLSPort = 9192
	// KafkaAdvertisedPort is the port every broker name is advertised at:
	// the one Google's bootstrap address names.
	KafkaAdvertisedPort = 9092
	// KafkaAdminUser is CloudBurrow's own super user on every cluster: the
	// API's admin client, inter-broker and controller traffic.
	KafkaAdminUser = "cloudburrow-admin"
)

// KafkaBrokerSettings are one broker's.
type KafkaBrokerSettings struct {
	// Name is the broker's server (Deployment and Service) name; Name0 is
	// broker 0's, the KRaft controller.
	Name, Name0 string
	Namespace   string
	NodeID      int
	// ClusterID is the brokers' cluster.id.
	ClusterID string
	// Advertised is the CLIENT listener's advertised host:port: the
	// broker's name in the cluster's domain, at Google's port; and
	// AdvertisedMTLS the MTLS listener's, at Google's mTLS port.
	Advertised     string
	AdvertisedMTLS string
	// MappingRules are the cluster's ssl_principal_mapping_rules, which
	// the front applies: a change restarts the broker, as Google's static
	// broker configuration does.
	MappingRules string
	// Rack is the broker's zone.
	Rack string
	// AdminSecret is KafkaAdminUser's password.
	AdminSecret string
	// Agent is the project's Managed Kafka service agent's email, a super
	// user as Google's agent is (docs.cloud.google.com/
	// managed-service-for-apache-kafka/docs/access-control-kafka-acls:
	// "permissions similar to super users"); "" none.
	Agent string
	// MemoryMiB and MilliCPU are the broker container's limits
	// (managedkafka.LocalSize); 0 is 768 MiB and no CPU limit.
	MemoryMiB, MilliCPU int
}

// jaasQuote quotes a JAAS option value.
func jaasQuote(v string) string { return strconv.Quote(v) }

// KafkaBroker is a broker's backend. Its log is always on a volume of its
// own, so a broker restarted to change its size (one at a time) keeps its
// data and, broker 0, the cluster's metadata.
func KafkaBroker(s KafkaBrokerSettings) Backend {
	svc := func(n string) string { return n + "." + s.Namespace + ".svc.cluster.local" }
	listeners := fmt.Sprintf("CLIENT://:%d,INTERNAL://:%d,MTLS://:%d", KafkaClientPort, KafkaInternalPort, KafkaMTLSPort)
	roles := "broker"
	extra := []NamedPort{{Name: "internal", Port: KafkaInternalPort}, {Name: "mtls", Port: KafkaMTLSPort}}
	if s.NodeID == 0 {
		listeners += fmt.Sprintf(",CONTROLLER://:%d", KafkaControllerPort)
		roles = "broker,controller"
		extra = append(extra, NamedPort{Name: "controller", Port: KafkaControllerPort})
	}
	// Broker 0 reaches its own controller on localhost: its Service has
	// no endpoint until the broker is ready, which needs the controller.
	voters := fmt.Sprintf("0@%s:%d", svc(s.Name0), KafkaControllerPort)
	if s.NodeID == 0 {
		voters = fmt.Sprintf("0@localhost:%d", KafkaControllerPort)
	}
	advertisedMTLS := s.AdvertisedMTLS
	if advertisedMTLS == "" {
		host, _, _ := strings.Cut(s.Advertised, ":")
		advertisedMTLS = fmt.Sprintf("%s:%d", host, KafkaAdvertisedMTLSPort)
	}
	memory := s.MemoryMiB
	if memory <= 0 {
		memory = 768
	}
	// Half the container to the heap, the rest to the page cache and the
	// JVM's own, as Kafka's operations guide sizes a broker.
	heap := memory / 2
	plainUsers := "user_" + KafkaAdminUser + "=" + jaasQuote(s.AdminSecret)
	plainServer := "org.apache.kafka.common.security.plain.PlainLoginModule required username=" + jaasQuote(KafkaAdminUser) +
		" password=" + jaasQuote(s.AdminSecret) + " " + plainUsers + ";"
	scramServer := "org.apache.kafka.common.security.scram.ScramLoginModule required;"
	supers := []string{"User:" + KafkaAdminUser}
	if s.Agent != "" {
		supers = append(supers, "User:"+s.Agent)
	}
	env := map[string]string{
		"CLUSTER_ID":                           s.ClusterID,
		"KAFKA_NODE_ID":                        strconv.Itoa(s.NodeID),
		"KAFKA_PROCESS_ROLES":                  roles,
		"KAFKA_LISTENERS":                      listeners,
		"KAFKA_ADVERTISED_LISTENERS":           fmt.Sprintf("CLIENT://%s,INTERNAL://%s:%d,MTLS://%s", s.Advertised, svc(s.Name), KafkaInternalPort, advertisedMTLS),
		"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP": "CLIENT:SASL_PLAINTEXT,INTERNAL:SASL_PLAINTEXT,CONTROLLER:SASL_PLAINTEXT,MTLS:SASL_PLAINTEXT",
		"KAFKA_INTER_BROKER_LISTENER_NAME":     "INTERNAL",
		"KAFKA_CONTROLLER_LISTENER_NAMES":      "CONTROLLER",
		"KAFKA_CONTROLLER_QUORUM_VOTERS":       voters,
		"KAFKA_LOG_DIRS":                       "/var/lib/kafka/data/logs",
		"KAFKA_BROKER_RACK":                    s.Rack,
		// SASL on every listener. The image turns KAFKA_A_B___C into a.b-c.
		"KAFKA_SASL_MECHANISM_INTER_BROKER_PROTOCOL":                      "PLAIN",
		"KAFKA_SASL_MECHANISM_CONTROLLER_PROTOCOL":                        "PLAIN",
		"KAFKA_LISTENER_NAME_CLIENT_SASL_ENABLED_MECHANISMS":              "SCRAM-SHA-512,PLAIN",
		"KAFKA_LISTENER_NAME_INTERNAL_SASL_ENABLED_MECHANISMS":            "PLAIN,SCRAM-SHA-512",
		"KAFKA_LISTENER_NAME_CONTROLLER_SASL_ENABLED_MECHANISMS":          "PLAIN",
		"KAFKA_LISTENER_NAME_MTLS_SASL_ENABLED_MECHANISMS":                "SCRAM-SHA-512",
		"KAFKA_LISTENER_NAME_MTLS_SCRAM___SHA___512_SASL_JAAS_CONFIG":     scramServer,
		"KAFKA_LISTENER_NAME_CLIENT_PLAIN_SASL_JAAS_CONFIG":               plainServer,
		"KAFKA_LISTENER_NAME_INTERNAL_PLAIN_SASL_JAAS_CONFIG":             plainServer,
		"KAFKA_LISTENER_NAME_CONTROLLER_PLAIN_SASL_JAAS_CONFIG":           plainServer,
		"KAFKA_LISTENER_NAME_CLIENT_SCRAM___SHA___512_SASL_JAAS_CONFIG":   scramServer,
		"KAFKA_LISTENER_NAME_INTERNAL_SCRAM___SHA___512_SASL_JAAS_CONFIG": scramServer,
		// Kafka ACLs as Google enforces them (access-control-kafka-acls,
		// read 2026-12-02): "the out-of-the-box StandardAuthorizer", with
		// "allow.everyone.if.no.acl.found set to true".
		"KAFKA_AUTHORIZER_CLASS_NAME":          "org.apache.kafka.metadata.authorizer.StandardAuthorizer",
		"KAFKA_ALLOW_EVERYONE_IF_NO_ACL_FOUND": "true",
		"KAFKA_SUPER_USERS":                    strings.Join(supers, ";"),
		// The internal topics are replicated over the three brokers, as
		// a cluster's of three zones are.
		"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":         "3",
		"KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR": "3",
		// Google's cluster defaults, "min.insync.replicas=2 and
		// default.replication.factor=3" (create-topic, read 2026-12-02):
		// a topic of fewer replicas needs min.insync.replicas=1 (#2358
		// round 5).
		"KAFKA_MIN_INSYNC_REPLICAS":           "2",
		"KAFKA_DEFAULT_REPLICATION_FACTOR":    "3",
		"KAFKA_TRANSACTION_STATE_LOG_MIN_ISR": "2",
		"KAFKA_HEAP_OPTS":                     fmt.Sprintf("-Xms%dm -Xmx%dm", heap, heap),
	}
	if s.MappingRules != "" {
		// Not a Kafka setting (no KAFKA_ prefix): the front maps mTLS
		// principals; a change of it restarts the broker.
		env["CB_SSL_PRINCIPAL_MAPPING_RULES"] = s.MappingRules
	}
	b := Backend{
		Name:          s.Name,
		Image:         ManagedKafkaImage,
		Port:          KafkaClientPort,
		ExtraPorts:    extra,
		Env:           env,
		Persistent:    true,
		MountPath:     "/var/lib/kafka/data",
		JVM:           false,
		MemoryRequest: "384Mi",
		MemoryLimit:   fmt.Sprintf("%dMi", memory),
	}
	if s.MilliCPU > 0 {
		b.CPULimit = fmt.Sprintf("%dm", s.MilliCPU)
	}
	return b
}

// KafkaConnectPort is a Connect worker's REST API.
const KafkaConnectPort = 8083

// KafkaConnectPluginDir is where ManagedKafkaConnectImage keeps the
// connector plugins (plugin.path).
const KafkaConnectPluginDir = "/opt/cloudburrow/connect-plugins"

// KafkaConnectSettings are a Managed Kafka Connect cluster's worker's.
type KafkaConnectSettings struct {
	Name      string
	Namespace string
	// Image is the worker image (ManagedKafkaConnectImage's local build).
	Image string
	// Bootstrap is the primary Kafka cluster's INTERNAL listeners.
	Bootstrap string
	// Agent and AgentSecret are the SCRAM-SHA-512 user the worker signs in
	// as: the project's Managed Kafka service agent.
	Agent, AgentSecret string
	// GroupID is the workers' group.id.
	GroupID string
	// TopicSuffix names the internal topics as Google does:
	// connect-configs-, connect-offsets- and connect-status- and it,
	// PROJECT-LOCATION-CONNECT_CLUSTER-UUID (#2358 round 3); "" names them
	// after GroupID, as round 2 did.
	TopicSuffix string
	// WorkerName is this worker's own server name, which its REST API is
	// advertised at; "" is Name.
	WorkerName string
	// Config are the worker configurations the Connect cluster overrides
	// (ConnectCluster.config).
	Config map[string]string
	// CAPEM is the certificate the Google API relay's certificates are
	// signed by, added to the JVM's trust store.
	CAPEM string
	// MetadataHost is GCE_METADATA_HOST: the instance's metadata server,
	// which Google's auth libraries ask for the workers' tokens.
	MetadataHost string
	// Aliases resolve the Google API names to the relay.
	Aliases []HostAlias
	// SecretFiles are mounted under /var/secrets, as Google mounts a
	// Connect cluster's secret_paths: name -> contents.
	SecretFiles map[string]string
	MemoryMiB   int
	MilliCPU    int
}

// connectStart writes the worker's properties and trust store, then runs
// Kafka's connect-distributed.sh. Each mounted secret is a CB_SECRET_<n>
// value with its file name in CB_SECRET_<n>_NAME; the loop takes the values
// only, since printenv of a missing variable fails and set -e would end the
// worker, and writes each value's bytes as they are, with no newline added
// (printenv's would be part of the password a config provider reads; #2358
// round 6). The names are CB_SECRET_ and digits, so the eval expands only
// that variable. The script is a container command, where Kubernetes turns
// "$$" into "$" and expands "$(NAME)": it has neither.
const connectStart = `set -e
mkdir -p /tmp/cb /var/secrets
printf '%s' "$CB_CA_PEM" > /tmp/cb/ca.pem
keytool -importcert -noprompt -alias cloudburrow -file /tmp/cb/ca.pem -keystore "$JAVA_HOME/lib/security/cacerts" -storepass changeit >/dev/null
for v in $(env | sed -n 's/^\(CB_SECRET_[0-9][0-9]*\)=.*/\1/p'); do
  n=$(printenv "${v}_NAME" || true); [ -n "$n" ] || continue
  eval "printf '%s' \"\${$v}\"" > "/var/secrets/$n"
done
printf '%s\n' "$CB_WORKER_PROPERTIES" > /tmp/cb/worker.properties
exec /opt/kafka/bin/connect-distributed.sh /tmp/cb/worker.properties
`

// WorkerProperties are a Connect worker's properties: the cluster's
// overrides, then what CloudBurrow fixes (the bootstrap, the SASL login,
// the internal topics, the REST port and the plugins).
func (s KafkaConnectSettings) WorkerProperties() string {
	props := map[string]string{
		"key.converter":                           "org.apache.kafka.connect.converters.ByteArrayConverter",
		"value.converter":                         "org.apache.kafka.connect.converters.ByteArrayConverter",
		"offset.flush.interval.ms":                "10000",
		"config.storage.replication.factor":       "3",
		"offset.storage.replication.factor":       "3",
		"status.storage.replication.factor":       "3",
		"connector.client.config.override.policy": "All",
	}
	for k, v := range s.Config {
		props[k] = v
	}
	jaas := "org.apache.kafka.common.security.scram.ScramLoginModule required username=" + jaasQuote(s.Agent) + " password=" + jaasQuote(s.AgentSecret) + ";"
	fixed := map[string]string{
		"bootstrap.servers":                s.Bootstrap,
		"group.id":                         s.GroupID,
		"config.storage.topic":             s.Topic("configs"),
		"offset.storage.topic":             s.Topic("offsets"),
		"status.storage.topic":             s.Topic("status"),
		"listeners":                        fmt.Sprintf("http://0.0.0.0:%d", KafkaConnectPort),
		"rest.advertised.host.name":        s.worker() + "." + s.Namespace + ".svc.cluster.local",
		"plugin.path":                      KafkaConnectPluginDir,
		"config.providers":                 "directory",
		"config.providers.directory.class": "org.apache.kafka.common.config.provider.DirectoryConfigProvider",
	}
	// The worker, its producers, consumers and admin clients all sign in
	// as the service agent.
	for _, p := range []string{"", "producer.", "consumer.", "admin."} {
		fixed[p+"security.protocol"] = "SASL_PLAINTEXT"
		fixed[p+"sasl.mechanism"] = "SCRAM-SHA-512"
		fixed[p+"sasl.jaas.config"] = jaas
	}
	for k, v := range fixed {
		props[k] = v
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		// Java properties: escape the backslashes; the values are one line.
		fmt.Fprintf(&sb, "%s=%s\n", k, strings.ReplaceAll(strings.ReplaceAll(props[k], `\`, `\\`), "\n", `\n`))
	}
	return sb.String()
}

// Topic is an internal topic's name: kind is configs, offsets or status.
func (s KafkaConnectSettings) Topic(kind string) string {
	return ConnectTopic(s.TopicSuffix, s.GroupID, kind)
}

// ConnectTopic names a Connect cluster's internal topic: Google's
// connect-KIND-SUFFIX (troubleshoot-kafka-connect, read 2026-12-02), or
// round 2's __managed_kafka_connect_GROUP_KIND without a suffix.
func ConnectTopic(suffix, group, kind string) string {
	if suffix == "" {
		return "__managed_kafka_connect_" + group + "_" + kind
	}
	return "connect-" + kind + "-" + suffix
}

func (s KafkaConnectSettings) worker() string {
	if s.WorkerName != "" {
		return s.WorkerName
	}
	return s.Name
}

// KafkaConnectWorker is a Connect cluster's worker's backend.
// connectNoOpenSSL turns off netty-tcnative in every Netty the workers
// load: gRPC's shaded copy (its relocated property) and plain Netty's.
const connectNoOpenSSL = "-Dio.grpc.netty.shaded.io.netty.handler.ssl.noOpenSsl=true -Dio.netty.handler.ssl.noOpenSsl=true"

func KafkaConnectWorker(s KafkaConnectSettings) Backend {
	memory := s.MemoryMiB
	if memory <= 0 {
		memory = 1024
	}
	heap := memory * 3 / 5
	env := map[string]string{
		"CB_CA_PEM":            s.CAPEM,
		"CB_WORKER_PROPERTIES": s.WorkerProperties(),
		"KAFKA_HEAP_OPTS":      fmt.Sprintf("-Xms%dm -Xmx%dm", heap/2, heap),
		// gRPC's shaded Netty loads netty-tcnative's glibc library, which
		// crashes the JVM (SIGSEGV in init_have_lse_atomics) on the image's
		// Alpine (musl): the BigQuery sink's Storage Write API client did
		// (#2680). Netty then uses the JDK's TLS, as without Conscrypt.
		"KAFKA_OPTS":        connectNoOpenSSL,
		"GCE_METADATA_HOST": s.MetadataHost,
		"GCE_METADATA_ROOT": s.MetadataHost,
	}
	names := make([]string, 0, len(s.SecretFiles))
	for n := range s.SecretFiles {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, n := range names {
		env[fmt.Sprintf("CB_SECRET_%d", i)] = s.SecretFiles[n]
		env[fmt.Sprintf("CB_SECRET_%d_NAME", i)] = n
	}
	b := Backend{
		Name:          s.worker(),
		Image:         s.Image,
		PullPolicy:    "Never",
		Port:          KafkaConnectPort,
		Command:       []string{"sh", "-c", connectStart},
		Env:           env,
		ReadinessPath: "/",
		HostAliases:   s.Aliases,
		MemoryRequest: "256Mi",
		MemoryLimit:   fmt.Sprintf("%dMi", memory),
	}
	if s.MilliCPU > 0 {
		b.CPULimit = fmt.Sprintf("%dm", s.MilliCPU)
	}
	return b
}
