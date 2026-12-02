package components

import (
	"fmt"
	"strconv"
)

// ManagedKafkaImage is the brokers' image of Managed Service for Apache
// Kafka (#2358): Apache Kafka's official image, Apache-2.0, pinned by its
// index digest (linux/amd64 and linux/arm64), run in KRaft mode.
const ManagedKafkaImage = "apache/kafka:4.1.1@sha256:0bc1bb2478f45b6cea78864df86acdc11e8df2c5172477819a4d12942cbe5d40"

// ManagedKafkaVersion is the Kafka version ManagedKafkaImage runs.
const ManagedKafkaVersion = "4.1.1"

// The brokers' listeners. CLIENT is the one clients reach, through the
// SASL_SSL front, which authenticates them first; it advertises the
// cluster's broker names at the front's port. INTERNAL is the brokers'
// own, and CONTROLLER broker 0's KRaft controller.
const (
	KafkaClientPort     = 9092
	KafkaControllerPort = 9093
	KafkaInternalPort   = 9094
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
	// broker's name in the cluster's domain, at the front's port.
	Advertised string
	// Rack is the broker's zone.
	Rack string
	// Persistent keeps the broker's log on a volume of its own.
	Persistent bool
}

// KafkaBroker is a broker's backend.
func KafkaBroker(s KafkaBrokerSettings) Backend {
	svc := func(n string) string { return n + "." + s.Namespace + ".svc.cluster.local" }
	listeners := fmt.Sprintf("CLIENT://:%d,INTERNAL://:%d", KafkaClientPort, KafkaInternalPort)
	roles := "broker"
	extra := []NamedPort{{Name: "internal", Port: KafkaInternalPort}}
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
	logDir := "/tmp/kafka-logs"
	if s.Persistent {
		logDir = "/var/lib/kafka/data/logs"
	}
	env := map[string]string{
		"CLUSTER_ID":                           s.ClusterID,
		"KAFKA_NODE_ID":                        strconv.Itoa(s.NodeID),
		"KAFKA_PROCESS_ROLES":                  roles,
		"KAFKA_LISTENERS":                      listeners,
		"KAFKA_ADVERTISED_LISTENERS":           fmt.Sprintf("CLIENT://%s,INTERNAL://%s:%d", s.Advertised, svc(s.Name), KafkaInternalPort),
		"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP": "CLIENT:PLAINTEXT,INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT",
		"KAFKA_INTER_BROKER_LISTENER_NAME":     "INTERNAL",
		"KAFKA_CONTROLLER_LISTENER_NAMES":      "CONTROLLER",
		"KAFKA_CONTROLLER_QUORUM_VOTERS":       voters,
		"KAFKA_LOG_DIRS":                       logDir,
		"KAFKA_BROKER_RACK":                    s.Rack,
		// The internal topics are replicated over the three brokers, as
		// a cluster's of three zones are.
		"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":         "3",
		"KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR": "3",
		"KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":            "2",
		// The image's default heap is 1 GiB; three brokers a cluster
		// must fit a developer's machine.
		"KAFKA_HEAP_OPTS": "-Xms256m -Xmx256m",
	}
	return Backend{
		Name:          s.Name,
		Image:         ManagedKafkaImage,
		Port:          KafkaClientPort,
		ExtraPorts:    extra,
		Env:           env,
		Persistent:    s.Persistent,
		MountPath:     "/var/lib/kafka/data",
		JVM:           false,
		MemoryRequest: "384Mi",
		MemoryLimit:   "768Mi",
	}
}
