// Package config defines the configuration model, its documented precedence
// (flags over environment over file over defaults), and validation. Invalid
// configuration must fail here, before a cluster is created or any listener is
// opened.
//
// This package is pure Go and must stay testable without a Kubernetes cluster.
// See docs/architecture.md §3.
package config

import (
	"encoding/json"
	"fmt"
	"github.com/cloudburrow/cloudburrow/internal/remotecompute"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Mode selects whether CloudBurrow provisions durable storage for backends that
// support it. It is not a promise that every service persists: see
// Service.Persistence.
type Mode string

const (
	// ModeEphemeral provisions no durable volumes. Nothing survives a delete.
	ModeEphemeral Mode = "ephemeral"
	// ModePersistent provisions PersistentVolumeClaims for backends that can
	// use them.
	ModePersistent Mode = "persistent"
)

// Service identifies an emulated Google Cloud service.
type Service string

const (
	ServiceStorage Service = "storage"
	ServicePubSub  Service = "pubsub"
	ServiceTasks   Service = "tasks"
	ServiceRun     Service = "run"
	// ServiceSecrets is Secret Manager. Like Cloud Tasks it has no upstream
	// emulator, so CloudBurrow implements it and it runs in the CLI process.
	ServiceSecrets Service = "secretmanager"

	// Optional services. Each wraps a Google-published emulator and is opt-in:
	// they are not part of the MVP, and starting them by default would spend a
	// developer's memory on databases they did not ask for.
	ServiceFirestore Service = "firestore"
	ServiceDatastore Service = "datastore"
	ServiceBigtable  Service = "bigtable"
	ServiceSpanner   Service = "spanner"
	// ServiceCloudSQL runs a real PostgreSQL in the cluster.
	//
	// It is unlike every other opt-in backend here: Google publishes no Cloud
	// SQL emulator, so there is nothing of theirs to reuse. What runs is the
	// database Cloud SQL runs underneath, which gives an application a real
	// SQL server at a stable local address — and none of the Cloud SQL Admin
	// API, which is stated everywhere it could be mistaken. See #121.
	ServiceCloudSQL Service = "cloudsql"
	// ServiceBigQuery runs goccy/bigquery-emulator, a community emulator.
	//
	// Google publishes no BigQuery emulator, so this is the one opt-in
	// service whose backend is neither Google's nor the real engine. It
	// serves a single project — the instance's own — and keeps nothing across
	// a restart; both were measured (#277), and both are stated wherever its
	// endpoint is shown.
	ServiceBigQuery Service = "bigquery"
	// ServiceLogging is the Cloud Logging write and read API (#304), served
	// in the CLI process: Google publishes no Logging emulator.
	ServiceLogging Service = "logging"
	// ServiceKMS is the Cloud KMS resource API (#309), served in the CLI
	// process. It is built to Google's spec: the emulators that exist depart from
	// Google's behaviour (docs/upstream-evaluation.md, Cloud KMS amendment).
	ServiceKMS Service = "kms"
	// ServiceMemorystore runs Valkey, a Redis-compatible server, in the
	// cluster (#296).
	//
	// Like Cloud SQL it is a real data plane and not an emulator: Google
	// publishes no Memorystore emulator, and what runs is an open-source
	// server of the kind Memorystore for Valkey and for Redis runs. The
	// Memorystore admin API (redis.googleapis.com) describes this server, and
	// runs a server of its own for each instance it creates (#1302), Redis
	// 6.2 or 7.0, or Valkey, by the instance's redis_version (#1386).
	ServiceMemorystore Service = "memorystore"
	// ServiceCloudSQLMySQL runs a real MySQL in the cluster (#297), the
	// second Cloud SQL engine beside PostgreSQL, on the same terms: a real
	// database at a local address, none of the Cloud SQL Admin API.
	ServiceCloudSQLMySQL Service = "cloudsql-mysql"
	// ServiceScheduler is Cloud Scheduler (#302). Google publishes no
	// emulator, so it is implemented here and runs in the CLI process, as
	// Cloud Tasks does. Opt-in: it fires jobs on a clock, which nobody
	// should find happening without having asked for it.
	ServiceScheduler Service = "scheduler"
	// ServiceBackupDR is the Backup and DR Service (backupdr.googleapis.com,
	// #1433) for Cloud SQL, served in the CLI process over the Cloud SQL
	// Admin API's backups: opt-in, beside cloudsql or cloudsql-mysql.
	ServiceBackupDR Service = "backupdr"
	// ServicePrivateCA is Certificate Authority Service
	// (privateca.googleapis.com, #1834), served in the CLI process: CA
	// pools, CAs whose keys are generated locally, and the certificates
	// they sign. Google publishes no emulator.
	ServicePrivateCA Service = "privateca"
	// ServiceGKE is the Kubernetes Engine API (container.googleapis.com,
	// #1913), served in the CLI process: each cluster it makes is a local
	// kind cluster of its own. Opt-in, since every cluster costs disk.
	ServiceGKE Service = "gke"
	// ServiceMonitoring is the Cloud Monitoring API v3
	// (monitoring.googleapis.com, #1939), served in the CLI process:
	// metric descriptors, user-defined time series, and the built-in
	// metrics of the instance's log-based metrics and API requests.
	ServiceMonitoring Service = "monitoring"
	// ServiceCompute is the Compute Engine API's VPC networking
	// (compute.googleapis.com, #1936): networks, subnetworks, firewall
	// rules, routes, addresses and their operations, served in the CLI
	// process. Opt-in: with it, Memorystore, Kubernetes Engine and Cloud
	// SQL check their network fields against its networks and subnets, as
	// Google does; without it they keep accepting any network.
	ServiceCompute Service = "compute"
	// ServiceWorkflows is Workflows and Workflow Executions
	// (workflows.googleapis.com and workflowexecutions.googleapis.com,
	// #1986), served in the CLI process on one port, with an interpreter of
	// Google's workflow syntax whose http.* calls and connectors reach this
	// instance's own endpoints only.
	ServiceWorkflows Service = "workflows"
	// ServiceParameterManager is Parameter Manager
	// (parametermanager.googleapis.com, #2054), served in the CLI process
	// on its own port; its versions' secret references are read through
	// this instance's Secret Manager.
	ServiceParameterManager Service = "parametermanager"
	// ServiceDataform is Dataform (dataform.googleapis.com, #2105), served
	// in the CLI process on its own port; its invocations run on this
	// instance's BigQuery and its git remotes are its Secure Source
	// Manager repositories.
	ServiceDataform Service = "dataform"
	// ServiceDataproc is the Dataproc API's serverless surface
	// (dataproc.googleapis.com, #2156), Serverless for Apache Spark's
	// batches, sessions and session templates, served in the CLI process
	// on its own port; its workloads run on the CLI's Apache Spark runner
	// beside BigQuery, which it needs.
	ServiceDataproc Service = "dataproc"
	// ServiceAppHub is App Hub (apphub.googleapis.com, #2110), served in
	// the CLI process on its own port; it discovers the instance's Cloud Run
	// services and jobs and Kubernetes Engine clusters.
	ServiceAppHub Service = "apphub"
	// ServiceFilestore is Filestore (file.googleapis.com, #2192), served in
	// the CLI process on its own port; each instance is an NFS server in
	// Docker on the network the instance's clusters share.
	ServiceFilestore Service = "filestore"
	// ServiceManagedKafka is Managed Service for Apache Kafka
	// (managedkafka.googleapis.com, #2358), served in the CLI process on
	// its own port; each cluster is Apache Kafka brokers in the cluster,
	// reached through the SASL_SSL front on ManagedKafkaBroker.
	ServiceManagedKafka Service = "managedkafka"
	// ServiceDataflow is Dataflow (dataflow.googleapis.com v1b3, #2215),
	// served in the CLI process on its own port; its jobs' Apache Beam
	// pipelines run on Apache Flink's Beam job server in the host's Docker,
	// reaching the instance's Cloud Storage, Pub/Sub and BigQuery only.
	ServiceDataflow Service = "dataflow"
	// ServiceTrace is Cloud Trace (cloudtrace.googleapis.com v1 and v2,
	// #2118), with the Telemetry API's OTLP trace ingestion
	// (telemetry.googleapis.com), served in the CLI process on one port.
	ServiceTrace Service = "trace"
	// ServiceAlloyDB is AlloyDB for PostgreSQL (alloydb.googleapis.com,
	// #2191): its API served in the CLI process on its own port, its
	// instances PostgreSQL servers in the cluster, and the connectors'
	// server-side proxy on port 5433.
	ServiceAlloyDB Service = "alloydb"
	// ServiceDataMigration is Database Migration Service
	// (datamigration.googleapis.com v1, #2252), served in the CLI process
	// on its own port; its migration jobs copy a MySQL or PostgreSQL
	// source into the instance's Cloud SQL or AlloyDB and replicate it.
	ServiceDataMigration Service = "datamigration"
	// ServiceDatastream is Datastream (datastream.googleapis.com v1,
	// #3040), served in the CLI process on its own port; its streams read
	// MySQL's binary log and PostgreSQL's logical replication from Cloud
	// SQL, AlloyDB or any server the host reaches, and write Cloud Storage
	// files and BigQuery tables.
	ServiceDatastream Service = "datastream"
	// ServiceWorkstations is Cloud Workstations
	// (workstations.googleapis.com v1, #3374), served in the CLI process
	// on its own port; each running workstation is a pod of its
	// configuration's container image in the instance's cluster, given its
	// machine type's vCPUs and memory, and its hosts are served by the
	// gateway on WorkstationsGateway.
	ServiceWorkstations Service = "workstations"
)

// AllServices lists the default services in a stable order, so startup
// sequence and error messages do not vary between runs.
//
// Optional services are deliberately excluded; see OptionalServices.
func AllServices() []Service {
	return []Service{ServiceStorage, ServicePubSub, ServiceTasks, ServiceRun, ServiceSecrets}
}

// OptionalServices lists the opt-in services, in a stable order.
func OptionalServices() []Service {
	return []Service{ServiceFirestore, ServiceDatastore, ServiceBigtable, ServiceSpanner, ServiceCloudSQL, ServiceBigQuery, ServiceMemorystore, ServiceCloudSQLMySQL, ServiceScheduler, ServiceLogging, ServiceKMS, ServiceBackupDR, ServicePrivateCA, ServiceGKE, ServiceMonitoring, ServiceCompute, ServiceWorkflows, ServiceParameterManager, ServiceDataform, ServiceAppHub, ServiceTrace, ServiceDataproc, ServiceAlloyDB, ServiceFilestore, ServiceDataflow, ServiceDataMigration, ServiceManagedKafka, ServiceDatastream, ServiceWorkstations}
}

// KnownServices lists every selectable service.
func KnownServices() []Service {
	return append(AllServices(), OptionalServices()...)
}

// IsOptional reports whether a service must be requested explicitly.
func (s Service) IsOptional() bool {
	for _, o := range OptionalServices() {
		if s == o {
			return true
		}
	}
	return false
}

// Persistence describes whether a service's state can survive a restart.
type Persistence string

const (
	// PersistenceNone means state never survives, whatever the mode.
	PersistenceNone Persistence = "none"
	// PersistenceVolume means state survives in ModePersistent, via a PVC.
	PersistenceVolume Persistence = "volume"
)

// Persistence reports the honest durability of a service's backing component.
//
// Pub/Sub is deliberately PersistenceNone: the upstream audit (#24) measured
// Google's emulator losing a topic across a restart *even when given
// --data-dir*. CloudBurrow cannot inherit a guarantee its backend does not
// have, so the model refuses to express one.
func (s Service) Persistence() Persistence {
	switch s {
	case ServicePubSub:
		return PersistenceNone
	case ServiceDatastore:
		// Its on-disk store is on a volume in persistent mode, and a pod
		// restart and a stop/up were measured to keep an entity (#307).
		return PersistenceVolume
	case ServiceFirestore:
		// The emulator is in-memory, but its front exports the documents
		// to a volume in persistent mode and imports them when the
		// emulator starts (#1615).
		return PersistenceVolume
	case ServiceBigtable, ServiceSpanner, ServiceBigQuery:
		// Every one of these emulators is in-memory. Google documents them as
		// such, so provisioning a volume would imply durability they do not
		// have.
		return PersistenceNone
	case ServiceCloudSQL, ServiceCloudSQLMySQL, ServiceMemorystore:
		// The opt-in backends that are real servers rather than emulators, so
		// they can genuinely keep their data across a restart and are given a
		// volume to do it with.
		return PersistenceVolume
	case ServiceKMS:
		// Key material is in Kubernetes Secrets, like Secret Manager's
		// payloads, which the cluster keeps.
		return PersistenceVolume
	case ServiceStorage, ServiceTasks, ServiceSecrets, ServiceScheduler, ServiceBackupDR, ServicePrivateCA, ServiceGKE, ServiceMonitoring, ServiceCompute, ServiceWorkflows, ServiceParameterManager, ServiceDataform, ServiceAppHub, ServiceTrace, ServiceDataproc, ServiceAlloyDB, ServiceFilestore, ServiceDataflow, ServiceDataMigration, ServiceManagedKafka, ServiceDatastream, ServiceWorkstations:
		return PersistenceVolume
	case ServiceRun:
		// Workload definitions live in the Kubernetes API, which the cluster
		// persists; CloudBurrow provisions no volume of its own for them.
		return PersistenceVolume
	default:
		return PersistenceNone
	}
}

// Duration is a time.Duration that marshals as a human-readable string such as
// "15s". encoding/json renders time.Duration as an integer count of
// nanoseconds, which is unreadable in a hand-edited configuration file.
type Duration time.Duration

// UnmarshalJSON accepts either a duration string ("15s") or a number of
// nanoseconds, so that files written by a machine are still readable.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch value := v.(type) {
	case string:
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("parse duration %q: %w", value, err)
		}
		*d = Duration(parsed)
		return nil
	case float64:
		*d = Duration(time.Duration(value))
		return nil
	default:
		return fmt.Errorf("duration must be a string such as \"15s\", got %T", v)
	}
}

// MarshalJSON renders the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d Duration) String() string { return time.Duration(d).String() }

// Endpoints holds the host-side port for each API surface plus the control
// port. A port of 0 requests an OS-assigned port, which is what allows two
// independently named instances to run at once.
type Endpoints struct {
	Control int `json:"control"`
	Storage int `json:"storage"`
	PubSub  int `json:"pubsub"`
	Tasks   int `json:"tasks"`
	Run     int `json:"run"`
	// Ingress is the host port the cluster's Knative gateway is published on.
	//
	// It is unlike the others: they are SDK endpoints reached through a
	// port-forward, while this is a real published port on the cluster node,
	// because a browser opening a Cloud Run URL cannot be asked to set a Host
	// header. It is fixed at cluster creation and cannot be changed without
	// recreating the cluster.
	Ingress int `json:"ingress"`
	// Secrets is the host port Secret Manager binds. It serves gRPC and JSON
	// on the same port, as Google's own endpoint does.
	Secrets int `json:"secrets"`
	// KMS is the host port of the Cloud KMS API.
	KMS int `json:"kms"`
	// ResourceManager is the host port of the Resource Manager v3 Projects
	// API (#298), served from the project registry the console uses.
	ResourceManager int `json:"resourceManager"`
	// Scheduler is the host port of the Cloud Scheduler API.
	Scheduler int `json:"scheduler"`
	// Logging is the host port of the Cloud Logging API.
	Logging int `json:"logging"`
	// Console is the host port the web console binds. Like the ingress, it
	// is a port a human types into a browser rather than one an SDK is
	// pointed at.
	Console int `json:"console"`
	// Metadata is the host port the local GCE metadata server binds.
	//
	// It exists so that tooling which insists on credentials — gcloud,
	// Terraform, the Google SDKs — can be run offline. It authenticates
	// nothing; see docs/credentials.md.
	Metadata int `json:"metadata"`
	// LocalAI is the host port the local generation endpoint binds.
	//
	// Unlike the others it is only bound when a model is configured, or when
	// Cloud Run is, for PredictionService on custom prediction containers
	// (#1193). The
	// runtime is a multi-gigabyte download and a from-source build, so
	// starting it by default would impose that on every user of every other
	// service. See docs/generation.md.
	LocalAI int `json:"localAI"`

	// Firestore, Datastore, Bigtable and Spanner are the host ports of the
	// opt-in emulators.
	//
	// They used to be OS-assigned on every start, so only the running `up`
	// knew them and `cloudburrow env` could not export their *_EMULATOR_HOST
	// variables at all — leaving an application that ran `eval "$(cloudburrow
	// env)"` pointed at real Google for exactly the services it had asked to
	// emulate. Fixed defaults, like the core services have, let a separate
	// process give the same answer `up` does, before and across restarts. 0
	// still means OS-assigned, and then `env` says it cannot know the port.
	Firestore int `json:"firestore"`
	Datastore int `json:"datastore"`
	Bigtable  int `json:"bigtable"`
	Spanner   int `json:"spanner"`
	// SpannerREST is the Spanner emulator's REST API, instance and database
	// admin among it, which the Terraform provider uses (#1331); the official
	// client libraries use Spanner's gRPC port.
	SpannerREST int `json:"spannerREST"`
	// FirestoreMongoDB is Firestore with MongoDB compatibility's wire
	// protocol (#1703), a second port of the Firestore pod's front.
	FirestoreMongoDB int `json:"firestoreMongoDB"`
	// BigQuery is the REST API; BigQueryStorage the gRPC Storage Read API,
	// which the Go client's result iterator uses for large reads.
	BigQuery        int `json:"bigquery"`
	BigQueryStorage int `json:"bigqueryStorage"`
	// Memorystore is the host port of the Valkey (RESP) endpoint.
	Memorystore int `json:"memorystore"`
	// MemorystoreAdmin is the Memorystore for Redis admin API
	// (redis.googleapis.com, #1302): gRPC and JSON on one port.
	MemorystoreAdmin int `json:"memorystoreAdmin"`
	// CloudSQLMySQL is the host port of the MySQL endpoint. Fixed so
	// `cloudburrow env` can export MYSQL_PORT without a running instance.
	CloudSQLMySQL int `json:"cloudsqlMySQL"`
	// CloudSQL is the host port of the PostgreSQL endpoint. It was the one
	// backend left OS-assigned, so `env` exported nothing for it and
	// docs/cloudsql.md had the reader copy a new port from `up` after every
	// restart (#584). Fixed for the same reason MySQL's is: `env` can then
	// export PGHOST/PGPORT without a running instance.
	CloudSQL int `json:"cloudsql"`
	// SQLAdmin is the host port of the Cloud SQL Admin API (#1301), served
	// in process over the PostgreSQL and MySQL servers above. Bound only
	// when one of them is enabled.
	SQLAdmin int `json:"sqladmin"`
	// ServiceUsage is the host port of the Service Usage API v1
	// (serviceusage.googleapis.com, #1352), served in process: which APIs
	// each project has enabled. Always bound, as Resource Manager is.
	ServiceUsage int `json:"serviceUsage"`
	// APIKeys is the host port of the API Keys API v2
	// (apikeys.googleapis.com, #1915), served in process: each project's
	// API keys. Always bound, as Service Usage is.
	APIKeys int `json:"apiKeys"`
	// BackupDR is the host port of the Backup and DR Service API
	// (backupdr.googleapis.com, #1433), served in process.
	BackupDR int `json:"backupdr"`
	// PrivateCA is the host port of Certificate Authority Service
	// (privateca.googleapis.com, #1834): gRPC and JSON on one port.
	PrivateCA int `json:"privateca"`
	// GKE is the host port of the Kubernetes Engine API
	// (container.googleapis.com, #1913): gRPC and JSON on one port.
	GKE int `json:"gke"`
	// Monitoring is the host port of the Cloud Monitoring API v3
	// (monitoring.googleapis.com, #1939): gRPC and JSON on one port.
	Monitoring int `json:"monitoring"`
	// Compute is the host port of the Compute Engine API's VPC networking
	// (compute.googleapis.com, #1936), JSON under /compute/v1/. With it
	// enabled it also answers the Kubernetes Engine node pools' instance
	// group managers, which the GKE port answers without it.
	Compute int `json:"compute"`
	// StorageBatchOperations, StorageInsights and StorageTransfer are the
	// host ports of the Cloud Storage companion APIs (#1957), served in
	// process over the instance's buckets whenever Cloud Storage is:
	// storagebatchoperations.googleapis.com, storageinsights.googleapis.com
	// (inventory reports) and storagetransfer.googleapis.com, JSON each.
	StorageBatchOperations int `json:"storageBatchOperations"`
	StorageInsights        int `json:"storageInsights"`
	StorageTransfer        int `json:"storageTransfer"`
	// DataTransfer is the host port of the BigQuery Data Transfer Service
	// (bigquerydatatransfer.googleapis.com, #1948): gRPC and JSON on one
	// port, served when BigQuery is.
	DataTransfer int `json:"dataTransfer"`
	// FirebaseRules is the host port of the Firebase Rules API
	// (firebaserules.googleapis.com, #2048): REST, served when Firestore
	// is, over the Firestore emulator's own rules evaluation.
	FirebaseRules int `json:"firebaseRules"`
	// AnalyticsHub is the host port of BigQuery sharing, formerly
	// Analytics Hub (analyticshub.googleapis.com, #1960): gRPC and JSON on
	// one port, served when BigQuery is.
	AnalyticsHub int `json:"analyticsHub"`
	// DataLineage is the host port of the Data Lineage API
	// (datalineage.googleapis.com, #2783): gRPC and JSON on one port,
	// served when BigQuery is.
	DataLineage int `json:"dataLineage"`
	// Workflows is the host port of Workflows and Workflow Executions
	// (workflows.googleapis.com and workflowexecutions.googleapis.com,
	// #1986): gRPC and JSON on one port, with the executions' callback
	// endpoints.
	Workflows int `json:"workflows"`
	// ParameterManager is the host port of Parameter Manager
	// (parametermanager.googleapis.com, #2054): gRPC and JSON on one port,
	// global and regional parameters alike.
	ParameterManager int `json:"parameterManager"`
	// CloudDNS is the host port of Cloud DNS's own DNS server (#2350), UDP
	// and TCP: its public zones answered authoritatively (dig @127.0.0.1
	// -p PORT), and its private zones to the clusters' CoreDNS. The API
	// itself, dns.googleapis.com, is on the Compute Engine port, beside
	// the other networking APIs. Bound only with Compute Engine served.
	CloudDNS int `json:"cloudDNS"`
	// ServiceDirectory is the host port of Service Directory
	// (servicedirectory.googleapis.com, #2357 round 4): gRPC and JSON on
	// one port, v1 and v1beta1, as Google serves it at a host of its own.
	// Served with Compute Engine, whose port also answers it (JSON under
	// /servicedirectory/, gRPC by its servicedirectory.googleapis.com
	// authority).
	ServiceDirectory int `json:"serviceDirectory"`
	// Dataform is the host port of Dataform (dataform.googleapis.com,
	// #2105): gRPC and JSON on one port.
	Dataform int `json:"dataform"`
	// Dataproc is the host port of the Dataproc API's serverless surface
	// (dataproc.googleapis.com, #2156): gRPC and JSON on one port, with
	// the Spark Connect bridge to its sessions.
	Dataproc int `json:"dataproc"`
	// AppHub is the host port of App Hub (apphub.googleapis.com, #2110):
	// gRPC and JSON on one port.
	AppHub int `json:"appHub"`
	// Filestore is the host port of Filestore (file.googleapis.com,
	// #2192): gRPC and JSON on one port.
	Filestore int `json:"filestore"`
	// Dataflow is the host port of Dataflow (dataflow.googleapis.com
	// v1b3, #2215): gRPC and JSON on one port.
	Dataflow int `json:"dataflow"`
	// Trace is the host port of Cloud Trace (cloudtrace.googleapis.com,
	// #2118), gRPC and JSON on one port, and of OTLP's trace ingestion
	// (telemetry.googleapis.com): OTLP/gRPC and POST /v1/traces.
	Trace int `json:"trace"`
	// AlloyDB is the host port of AlloyDB for PostgreSQL
	// (alloydb.googleapis.com, #2191): gRPC and JSON on one port, v1,
	// v1beta and v1alpha.
	AlloyDB int `json:"alloydb"`
	// DataMigration is the host port of Database Migration Service
	// (datamigration.googleapis.com v1, #2252): gRPC and JSON on one port.
	DataMigration int `json:"dataMigration"`
	// Datastream is the host port of Datastream (datastream.googleapis.com
	// v1, #3040): gRPC and JSON on one port.
	Datastream int `json:"datastream"`
	// Workstations is the host port of Cloud Workstations
	// (workstations.googleapis.com v1, #3374): gRPC and JSON, and its
	// workstations' hosts (WORKSTATION.cluster-HASH.cloudworkstations.localhost),
	// TLS or plain HTTP, on one port.
	Workstations int `json:"workstations"`
	// ManagedKafka is the host port of Managed Service for Apache Kafka's
	// API (managedkafka.googleapis.com v1, #2358): gRPC and JSON on one
	// port.
	ManagedKafka int `json:"managedKafka"`
	// ManagedKafkaBroker is the host port of its clusters' SASL_SSL
	// listener (#2358): every cluster's bootstrap and broker names, told
	// apart by TLS server name. 9092 is the port Google's bootstrap
	// addresses name.
	ManagedKafkaBroker int `json:"managedKafkaBroker"`
	// ManagedKafkaMTLS is the host port of its clusters' mTLS listener
	// (#2358 round 3): the same names, for clients that authenticate with
	// a certificate. 9093 by default: Google's mTLS clients dial 9192,
	// which pods are given, but on the host it would leave the port
	// base's block (#2376).
	ManagedKafkaMTLS int `json:"managedKafkaMTLS"`
	// ONNX is the host port of the ONNX runner (#1711), which runs BigQuery
	// ML's imported ONNX models for the BigQuery front, published to the
	// cluster through cloudburrow-host. CloudBurrow's own API, not a
	// Google one: bound only by the onnx build's CLI (make build-onnx),
	// with BigQuery enabled.
	ONNX int `json:"onnx"`
	// TFConvert is the host port of the TensorFlow SavedModel converter
	// (#1775), which turns BigQuery ML's imported TENSORFLOW models into
	// TensorFlow Lite for the BigQuery front in a local container,
	// published to the cluster through cloudburrow-host. CloudBurrow's
	// own API, not a Google one: bound with BigQuery enabled.
	TFConvert int `json:"tfconvert"`
	// Spark is the host port of the runner of BigQuery's stored
	// procedures for Apache Spark (#2104, internal/sparkproc), which runs
	// them in a local Apache Spark container for the BigQuery front,
	// published to the cluster through cloudburrow-host. CloudBurrow's own
	// API, not a Google one: bound with BigQuery enabled.
	Spark int `json:"spark"`
}

// NamedPort is one host endpoint and the name its --port-<name> flag uses.
type NamedPort struct {
	Name string
	Port int
}

// Named lists every host endpoint, named as its --port flag is, whether or
// not the services that bind it are enabled.
func (e Endpoints) Named() []NamedPort {
	fields := e.fields()
	out := make([]NamedPort, len(fields))
	for i, f := range fields {
		out[i] = NamedPort{Name: f.name, Port: *f.port}
	}
	return out
}

// endpointField is one Endpoints port, by the name its setting uses.
type endpointField struct {
	name string
	port *int
}

// fields lists every port in e, so validation and the port base walk one
// list and a new port cannot be added to one and forgotten by the other.
func (e *Endpoints) fields() []endpointField {
	return []endpointField{
		{"control", &e.Control},
		{"storage", &e.Storage},
		{"pubsub", &e.PubSub},
		{"tasks", &e.Tasks},
		{"run", &e.Run},
		{"secrets", &e.Secrets},
		{"kms", &e.KMS},
		{"resourcemanager", &e.ResourceManager},
		{"scheduler", &e.Scheduler},
		{"logging", &e.Logging},
		{"ingress", &e.Ingress},
		{"metadata", &e.Metadata},
		{"console", &e.Console},
		{"localai", &e.LocalAI},
		{"firestore", &e.Firestore},
		{"datastore", &e.Datastore},
		{"bigtable", &e.Bigtable},
		{"spanner", &e.Spanner},
		{"spanner-rest", &e.SpannerREST},
		{"firestore-mongodb", &e.FirestoreMongoDB},
		{"bigquery", &e.BigQuery},
		{"bigquery-storage", &e.BigQueryStorage},
		{"memorystore", &e.Memorystore},
		{"memorystore-admin", &e.MemorystoreAdmin},
		{"cloudsql-mysql", &e.CloudSQLMySQL},
		{"cloudsql", &e.CloudSQL},
		{"sqladmin", &e.SQLAdmin},
		{"serviceusage", &e.ServiceUsage},
		{"apikeys", &e.APIKeys},
		{"backupdr", &e.BackupDR},
		{"privateca", &e.PrivateCA},
		{"gke", &e.GKE},
		{"monitoring", &e.Monitoring},
		{"compute", &e.Compute},
		{"storagebatchoperations", &e.StorageBatchOperations},
		{"storageinsights", &e.StorageInsights},
		{"storagetransfer", &e.StorageTransfer},
		{"datatransfer", &e.DataTransfer},
		{"firebaserules", &e.FirebaseRules},
		{"analyticshub", &e.AnalyticsHub},
		{"datalineage", &e.DataLineage},
		{"workflows", &e.Workflows},
		{"parametermanager", &e.ParameterManager},
		{"clouddns", &e.CloudDNS},
		{"servicedirectory", &e.ServiceDirectory},
		{"dataform", &e.Dataform},
		{"dataproc", &e.Dataproc},
		{"apphub", &e.AppHub},
		{"filestore", &e.Filestore},
		{"dataflow", &e.Dataflow},
		{"trace", &e.Trace},
		{"alloydb", &e.AlloyDB},
		{"datamigration", &e.DataMigration},
		{"datastream", &e.Datastream},
		{"workstations", &e.Workstations},
		{"managedkafka", &e.ManagedKafka},
		{"managedkafka-broker", &e.ManagedKafkaBroker},
		{"managedkafka-mtls", &e.ManagedKafkaMTLS},
		{"onnx", &e.ONNX},
		{"tfconvert", &e.TFConvert},
		{"spark", &e.Spark},
	}
}

// DefaultPortBase is the port the fixed defaults are laid out from: the
// control port, with every other default a fixed distance above it.
const DefaultPortBase = 9000

// MinPortBase is the lowest port base accepted. Below it the layout would
// need privileged ports.
const MinPortBase = 1024

// MaxPortBase is the highest port base whose layout still fits below 65536:
// the console, the highest default, sits DefaultPortBase+90.
func MaxPortBase() int {
	top := 0
	d := Default().Endpoints
	for _, f := range d.fields() {
		top = max(top, *f.port)
	}
	return 65535 - (top - DefaultPortBase)
}

// PortBlock is the number of ports a port base's layout block spans: the
// layout's fixed ports (base to base+93) and the spare ports between and
// above them, up to base+99. Instances side by side take blocks this far
// apart (suggestPortBase).
const PortBlock = 100

// DefaultRangeSpan is how many ports, from the base, an instance started
// with --port-base and no --port-range chooses its own ports from (#2376):
// base to base+999, ten layout blocks. The first block alone has 45 spare
// ports, which an instance with every service enabled uses up at start
// (each tunnel's kubectl takes one) before it creates anything; each
// Cloud SQL or Memorystore instance then takes two more. In the nine
// blocks above, the ports where an instance 100, 200, ... 900 ports
// higher would put its fixed ports are left out (LayoutPortsAbove), so
// instances side by side keep working: 450 ports in all.
const DefaultRangeSpan = 10 * PortBlock

// ListenerRange is the range the instance's own port choices come from
// (#2376): PortRange when set, else base to base+DefaultRangeSpan-1; ok
// is false when neither is set, and the OS chooses, as it always did. An
// invalid PortRange is Validate's to report; here it counts as unset.
func (c Config) ListenerRange() (portrange.Range, bool) {
	if c.PortRange != "" {
		r, err := portrange.Parse(c.PortRange)
		return r, err == nil
	}
	if c.PortBase != 0 {
		return portrange.Range{Lo: c.PortBase, Hi: min(c.PortBase+DefaultRangeSpan-1, 65535)}, true
	}
	return portrange.Range{}, false
}

// LayoutPortsAbove are the fixed ports of the default layout moved to
// each base a multiple of PortBlock above c's, inside c's default range
// (base+100 to base+DefaultRangeSpan-1): the ports instances side by side
// at --port-base base+100, base+200, ... bind, which this instance's own
// choices leave out. Nil with an explicit PortRange (its owner chose it)
// or without a PortBase.
func (c Config) LayoutPortsAbove() []int {
	if c.PortRange != "" || c.PortBase == 0 {
		return nil
	}
	var out []int
	d := Default().Endpoints
	for _, f := range d.fields() {
		off := *f.port - DefaultPortBase
		if *f.port <= 0 || off < 0 {
			continue
		}
		for k := 1; k < DefaultRangeSpan/PortBlock; k++ {
			if p := c.PortBase + k*PortBlock + off; p <= 65535 {
				out = append(out, p)
			}
		}
	}
	return out
}

// withPortBase moves every fixed port by base-DefaultPortBase. A port of 0
// (OS-assigned) and a negative one (disabled) stay as they are: the base
// moves where fixed ports go, it does not fix a port that was not.
//
// Load applies it to the defaults only, before any file, environment or flag
// port, so a port set explicitly anywhere is never moved.
func (e Endpoints) withPortBase(base int) Endpoints {
	if base == 0 {
		return e
	}
	offset := base - DefaultPortBase
	for _, f := range e.fields() {
		if *f.port > 0 {
			*f.port += offset
		}
	}
	return e
}

// OptionalPort returns the configured host port for an opt-in emulator, or 0
// for a service that has none.
func (e Endpoints) OptionalPort(s Service) int {
	switch s {
	case ServiceFirestore:
		return e.Firestore
	case ServiceDatastore:
		return e.Datastore
	case ServiceBigtable:
		return e.Bigtable
	case ServiceSpanner:
		return e.Spanner
	case ServiceBigQuery:
		return e.BigQuery
	case ServiceMemorystore:
		return e.Memorystore
	case ServiceCloudSQLMySQL:
		return e.CloudSQLMySQL
	case ServiceCloudSQL:
		return e.CloudSQL
	case ServiceKMS:
		return e.KMS
	case ServiceBackupDR:
		return e.BackupDR
	case ServicePrivateCA:
		return e.PrivateCA
	case ServiceGKE:
		return e.GKE
	case ServiceMonitoring:
		return e.Monitoring
	case ServiceCompute:
		return e.Compute
	case ServiceWorkflows:
		return e.Workflows
	case ServiceParameterManager:
		return e.ParameterManager
	case ServiceDataform:
		return e.Dataform
	case ServiceDataproc:
		return e.Dataproc
	case ServiceAppHub:
		return e.AppHub
	case ServiceFilestore:
		return e.Filestore
	case ServiceDataflow:
		return e.Dataflow
	case ServiceTrace:
		return e.Trace
	case ServiceAlloyDB:
		return e.AlloyDB
	case ServiceDataMigration:
		return e.DataMigration
	case ServiceDatastream:
		return e.Datastream
	case ServiceWorkstations:
		return e.Workstations
	case ServiceManagedKafka:
		return e.ManagedKafka
	default:
		return 0
	}
}

// Storage configures Cloud Storage.
type Storage struct {
	// Backend is refused (#519): CloudBurrow's own server is the only Cloud
	// Storage backend. It is kept only to name the removed setting in the
	// error, rather than fail on an unknown field.
	Backend string `json:"backend,omitempty"`
	// SigningCerts are the public certificates (PEM file paths, by service
	// account email) the builtin server verifies RSA signed URLs against
	// (#509). A signed URL for any other account is refused.
	SigningCerts map[string]string `json:"signingCerts,omitempty"`
	// CORSAllowOrigins are the web origins, beyond loopback ones, whose
	// browser requests the builtin server answers (#677, ADR-0004). The
	// server checks no credentials, so a page on any other origin is refused
	// with 403, however the bucket's cors is set.
	CORSAllowOrigins []string `json:"corsAllowOrigins,omitempty"`
}

// LocalAI configures the optional local generation endpoint.
//
// Everything here is off by default. The runtime is a from-source Bazel build
// and the model a multi-gigabyte download, so it is opted into rather than
// provided — see docs/generation.md.
type LocalAI struct {
	// ModelPath is the host path to a .litertlm artifact. Empty disables the
	// endpoint entirely; no port is bound and nothing is advertised.
	ModelPath string `json:"modelPath"`
	// ModelID is the identifier clients must request, and the one reported
	// back as the model that ran. It defaults to the catalogue entry for the
	// artifact's filename when that is recognised.
	ModelID string `json:"modelId"`
	// Image is the runtime image. Empty means LocalAIImage(): the image
	// published with this release, or `make litert-lm`'s for a dev build.
	Image string `json:"image"`
	// Aliases are additional model IDs that resolve to ModelID.
	//
	// An alias is the only way a request for one model is answered by
	// another, and it must be configured by hand. Nothing here is populated
	// by default, because a substitution nobody asked for is the failure
	// this whole surface is built to avoid.
	Aliases []string `json:"aliases"`
	// Embeddings enables text-embedding :predict for the community ONNX
	// int8 conversion of EmbeddingGemma (#41), which is NOT an official
	// Google artifact. Its pinned files are fetched into the state
	// directory's models/ cache on first `up`. The runtime needs a build
	// made with -tags onnx; without it every :predict is a 501.
	Embeddings bool `json:"embeddings"`
	// Accelerator is where a Model Garden deployment with no machine_spec
	// runs (#2155): "metal", the Apple GPU, through host processes on a Mac
	// with Apple silicon, or "cpu", the instance's cluster. Empty is metal
	// where the Apple GPU is available (darwin/arm64), cpu elsewhere.
	// Gemini generation (ModelPath) follows it (#2159): metal runs the macOS
	// cloudburrow_generate on LiteRT-LM's GPU backend as a host process,
	// cpu the runtime image's in a container.
	Accelerator string `json:"accelerator,omitempty"`
	// ModelGardenProxy is an HTTPS proxy (http://HOST:PORT) that the pods of
	// Model Garden deployments on the instance's cluster reach the internet
	// through: they download their runtime (PyPI, PyTorch's index) and the
	// model's weights (Hugging Face) inside the pod. It is set as
	// HTTPS_PROXY in those pods alone, with the cluster's own names and the
	// private ranges in NO_PROXY; no other pod gets it. Empty, the pods
	// connect directly, as before. A network that reaches the internet only
	// through a proxy needs it; so does the test harness's egress block
	// (test/tools/kindblock), whose relay takes only those hosts.
	ModelGardenProxy string `json:"modelGardenProxy,omitempty"`
}

// MetalAvailable reports whether this machine has the Apple GPU that
// LocalAI.Accelerator "metal" uses: macOS on Apple silicon.
func MetalAvailable() bool { return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" }

// DefaultLocalAIImage is the tag `make litert-lm` produces. It is published
// nowhere, so it is never pulled; it is the default for a build that was not
// made by the release workflow.
const DefaultLocalAIImage = "cloudburrow/litert-lm:local"

// PublishedLocalAIRepository is where the release workflow pushes the
// multi-arch runtime image, tagged with the release tag (#602).
const PublishedLocalAIRepository = "ghcr.io/cloudburrow/litert-lm"

// releaseLocalAIImage is stamped by the release workflow with
// -X, as PublishedLocalAIRepository@sha256:<index digest> of the image
// pushed by the same run. The digest exists only once that run has pushed
// it, which is why it is stamped rather than written here: a release CLI
// runs the exact bytes its own release published, and a tag that moved
// later would not change what it runs.
var releaseLocalAIImage = ""

// LocalAIImage returns the runtime image used when -local-ai-image is not
// given: the image published with this release, pinned by digest, or
// DefaultLocalAIImage for a dev build.
func LocalAIImage() string {
	if releaseLocalAIImage != "" {
		return releaseLocalAIImage
	}
	return DefaultLocalAIImage
}

// Cluster describes the local Kubernetes environment CloudBurrow owns.
type Cluster struct {
	// Provider is the cluster provider. Only "kind" is supported; a second
	// provider is not added until one is demonstrably needed (ADR-0005).
	Provider string `json:"provider"`
	// NodeImage is the pinned kind node image, which fixes the Kubernetes
	// version. Must satisfy Knative's enforced minimum.
	NodeImage string `json:"nodeImage"`
	// Namespace holds CloudBurrow-managed workloads.
	Namespace string `json:"namespace"`
	// Kubeconfig is the explicit kubeconfig path CloudBurrow writes and uses.
	// It is never the developer's default file, and the global current context
	// is never changed.
	Kubeconfig string `json:"kubeconfig"`
}

// Config is the complete runtime configuration.
type Config struct {
	// Name identifies this instance. It scopes the cluster name, the namespace
	// and every owned resource, so two instances cannot collide.
	Name string `json:"name"`

	// Project is the instance's default Google project, when it should not be
	// derived from Name. Empty means derive it; see DefaultProject.
	Project string `json:"project,omitempty"`

	// BindAddress is the host address endpoints are published on.
	BindAddress string `json:"bindAddress"`
	// AllowRemote permits binding a non-loopback address. This exposes an
	// unauthenticated emulator, so it is opt-in, and only by --allow-remote
	// or CLOUDBURROW_ALLOW_REMOTE: a config file that sets it true is
	// refused (#598). The key stays so that false still parses.
	AllowRemote bool `json:"allowRemote"`

	// PortBase, when not 0, moves every fixed default port so the layout
	// starts here instead of at DefaultPortBase: control at PortBase, the
	// ingress at PortBase+80, the console at PortBase+90. It is how a second
	// instance runs beside the first (#584). A port set explicitly — in the
	// file's endpoints, by environment or by flag — is not moved.
	PortBase int `json:"portBase,omitempty"`

	// PortRange, "LO-HI", is the range every port the instance chooses for
	// itself comes from (#2376): each endpoint set to 0, and its internal
	// listeners — the local mail sink, the tunnels' kubectl ports, the
	// helpers' published container ports, the kind node's API server, the
	// AlloyDB connectors' listener. Every fixed endpoint must lie in it.
	// Empty means, with a PortBase, base to base+999 (DefaultRangeSpan)
	// and, without one, the OS's choice, as before. See ListenerRange.
	PortRange string `json:"portRange,omitempty"`

	// CloudSQLConnector is the host:port the Cloud SQL connectors' TLS
	// listener binds (#1364), and whose host connect.get reports as the
	// instance's address. Empty means bindAddress:3307. The connectors dial
	// that address at port 3307, a constant in each, so --port-base does not
	// move it: a second instance on Linux takes another loopback address
	// (127.0.0.2:3307), and on macOS, where only 127.0.0.1 exists without
	// root, another port that the application's dialer must redirect to
	// (docs/cloudsql.md).
	CloudSQLConnector string `json:"cloudsqlConnector,omitempty"`

	// AlloyDBConnector is the host:port the AlloyDB connectors' TLS
	// listener (the server-side proxy, #2191) binds, and whose host
	// GetConnectionInfo reports as the instances' address. Empty means
	// bindAddress:5433, the port the connectors dial, or, when the
	// instance has a port range (ListenerRange), a port from it (#2376):
	// with a PortBase and no PortRange, PortBase+85 when the range has it
	// free (AlloyDBConnectorAddr, #2386). Any other port only a dialer
	// that redirects reaches (CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT).
	AlloyDBConnector string `json:"alloydbConnector,omitempty"`

	// Compute is where the instance's Docker runs (#2209): empty for this
	// machine's, or ssh://[user@]host[:port] for a remote Linux host, whose
	// Docker CloudBurrow reaches over one supervised SSH connection while
	// the CLI, the console and every endpoint stay here. `up` records it in
	// the instance directory, so the other commands reach the same host.
	Compute string `json:"compute,omitempty"`

	Endpoints Endpoints `json:"endpoints"`
	Cluster   Cluster   `json:"cluster"`
	LocalAI   LocalAI   `json:"localAI"`

	Mode Mode `json:"mode"`
	// Storage selects the Cloud Storage implementation (#488).
	Storage Storage `json:"storage"`
	// StateDir holds host-side artifacts such as the generated kubeconfig.
	// Application state lives in the cluster, not here.
	StateDir string `json:"stateDir"`

	// Services selects which services to start. Nil means all of them.
	Services []Service `json:"services"`

	ShutdownTimeout Duration `json:"shutdownTimeout"`
	// ReadyTimeout bounds how long to wait for cluster components to become
	// ready. External components cannot have their clocks advanced, so waiting
	// on them is bounded polling rather than an injected clock.
	ReadyTimeout Duration `json:"readyTimeout"`
	LogLevel     string   `json:"logLevel"`
	// IAMEnforcement is "on" when served APIs check the caller's IAM
	// permissions against the stored allow policies (#1879), "off" (the
	// default) when policies are stored and never enforced (ADR-0006).
	IAMEnforcement string `json:"iamEnforcement,omitempty"`

	// AcceptMSSQLEULA is the user's acceptance of Microsoft's SQL Server
	// licence for the Cloud SQL for SQL Server instances this instance
	// creates (#1916): set only by `up --accept-mssql-eula` or
	// CLOUDBURROW_ACCEPT_MSSQL_EULA=Y, never by a configuration file, which
	// a repository can ship and the developer has not necessarily read, so
	// nobody accepts it on the user's behalf. Source.MSSQLEULA says which.
	AcceptMSSQLEULA bool `json:"-"`

	// AlloyDB holds AlloyDB for PostgreSQL's settings (#2207).
	AlloyDB AlloyDBSettings `json:"alloydb,omitempty"`

	// AcceptTimesFMTerms and AcceptTabFMTerms are the user's acceptance of
	// the TimesFM Non-Commercial License v1.0 (TimesFMTermsURL) and the
	// TabFM Non-Commercial License v1.0 (TabFMTermsURL), under which
	// Google publishes the checkpoints of BigQuery's TimesFM 3.0 and TabFM
	// forms (#2295): only then does the instance download them, at their
	// pinned revision and hashes, and serve AI.FORECAST and
	// AI.DETECT_ANOMALIES with model => 'TimesFM 3.0', multivariate
	// AI.FORECAST and AI.EVALUATE's TabFM form. Set only by `up
	// --accept-timesfm-noncommercial-terms` /
	// --accept-tabfm-noncommercial-terms or
	// CLOUDBURROW_ACCEPT_TIMESFM_NONCOMMERCIAL_TERMS=Y /
	// CLOUDBURROW_ACCEPT_TABFM_NONCOMMERCIAL_TERMS=Y, never by a
	// configuration file, which a repository can ship and the developer
	// has not necessarily read; the console's Query settings checkbox
	// accepts too, in the running instance. Source.TimesFMTerms and
	// Source.TabFMTerms say which.
	AcceptTimesFMTerms bool `json:"-"`
	AcceptTabFMTerms   bool `json:"-"`
	// TabFMVersion is the TabFM checkpoint the instance serves, 1.0.0 or
	// 1.1.0 (CLOUDBURROW_TABFM_VERSION); "" is 1.1.0.
	TabFMVersion string `json:"-"`

	// HooksDir holds ready.d and shutdown.d, scripts run on the host when
	// the instance becomes ready and before it stops (#285). A missing
	// directory runs nothing. Relative paths are taken from the working
	// directory `up` runs in.
	HooksDir string `json:"hooksDir"`
	// HookTimeout bounds each hook script.
	HookTimeout Duration `json:"hookTimeout"`
	// HookEnv names variables of `up`'s own environment passed to hooks
	// beyond the fixed allow-list (#598). Hooks get nothing else of it.
	HookEnv []string `json:"hookEnv,omitempty"`

	// CloudBuildHostSteps lets Cloud Build's CreateBuild and RetryBuild run
	// a step that is not a docker build, docker push or pack step (#1382).
	// Such a step runs as a container on the host's Docker with the Docker
	// socket mounted, which gives it control of the host, so it is opt-in,
	// and even then only for builds submitted from the host's loopback,
	// never from a pod (ADR-0004). A discovered ./cloudburrow.json cannot
	// set it.
	CloudBuildHostSteps bool `json:"cloudbuildHostSteps,omitempty"`

	// AllowUnconfinedContainers lets the instance run containers with
	// seccomp, AppArmor and the /proc and /sys masks unconfined (#2162):
	// the Dataproc DOCKER optional component's rootless Docker daemons. That
	// weakens the isolation between those containers and this machine, so
	// it is opt-in; without it a cluster with DOCKER is refused
	// FAILED_PRECONDITION. A discovered ./cloudburrow.json cannot set it.
	AllowUnconfinedContainers bool `json:"allowUnconfinedContainers,omitempty"`

	// LocalImagePulls makes the instance's image mirror (#2754) the only
	// registry its kind nodes pull from: a pull of an image the offline
	// cache lacks fails at once, and the instance logs it UNPREFETCHED,
	// rather than going on to Docker Hub, registry.k8s.io, ghcr.io and
	// the others. `up --offline` implies it; a harness that blocks the
	// nodes' egress (scripts/kind-egress-block.sh) sets it, so no node asks
	// a registry outside the machine. Without it the mirror is tried first
	// and a miss goes on to the registry.
	LocalImagePulls bool `json:"localImagePulls,omitempty"`

	// ArtifactRegistryCleanupInterval is how often Artifact Registry's
	// cleanup policies run (#1897); zero is Google's, about once a day.
	ArtifactRegistryCleanupInterval Duration `json:"artifactRegistryCleanupInterval,omitempty"`

	// AppEngineURL is the base URL of a local HTTP server standing in for
	// the App Engine app (#1506): Cloud Tasks and Cloud Scheduler deliver an
	// App Engine target's request there, at its relative_uri, with the Host
	// its AppEngineRouting computes and the headers Google documents. Empty,
	// the default, fails every App Engine attempt with HTTP 404, as for an
	// app that does not exist.
	AppEngineURL string `json:"appEngineUrl,omitempty"`

	// EmulatorHeapMiB is the maximum Java heap, in MiB, of each of Google's
	// Java emulators (Pub/Sub, Firestore, Datastore), and sizes their
	// containers' memory request and limit (#1603). 0 bounds neither: the
	// JVM then sizes its heap at a quarter of the node's memory, and
	// collects it so lazily that a soak read its growth as a leak.
	EmulatorHeapMiB int `json:"emulatorHeapMiB"`

	// BigQueryHeapMiB is the BigQuery emulator's GOMEMLIMIT, in MiB, and
	// sizes its container's memory request (#1618). 0 sets neither: the Go
	// runtime then lets the heap run to several times its live size between
	// collections, which a soak read as growth.
	BigQueryHeapMiB int `json:"bigQueryHeapMiB"`

	// RequestQuotas sets per-minute request quotas for every project, by
	// quota metric ("parametermanager.googleapis.com/read_requests": 600),
	// in place of Google's documented defaults (#2063). A metric no
	// enabled service enforces is refused at `up`; the admin API's
	// /admin/quotas changes them, also for one project, while the
	// instance runs.
	RequestQuotas map[string]int64 `json:"requestQuotas,omitempty"`

	// SeedFile is a seed document, the /admin/seed body, that `up` applies
	// once the services start and before the instance reports ready (#286).
	// Empty applies nothing.
	SeedFile string `json:"seedFile"`

	// Source is where the settings came from, which the trust gate needs
	// (#598). Load fills it; it is never read from or written to a file.
	Source Source `json:"-"`
}

// Source records the provenance the trust gate for `up` depends on (#598):
// a repository can ship ./cloudburrow.json and .cloudburrow/hooks, and the
// developer who runs `up` in it has not necessarily read either.
type Source struct {
	// File is the configuration file read, absolute; empty when none was.
	File string
	// Discovered is true when File is the ./cloudburrow.json found in the
	// working directory, rather than a file named by --config or
	// CLOUDBURROW_CONFIG.
	Discovered bool
	// HooksDirNamed is true when the hooks directory was named by
	// --hooks-dir, CLOUDBURROW_HOOKS_DIR or an explicitly named config file.
	// The developer chose it, so its scripts need no trust record.
	HooksDirNamed bool
	// StateDirSet is true when StateDir was set by --state-dir,
	// CLOUDBURROW_STATE_DIR or a configuration file, rather than defaulted:
	// `stop` and `delete` then never act on a running instance found in
	// another state directory (#2576).
	StateDirSet bool
	// TrustDir holds trust records: StateDir when --state-dir,
	// CLOUDBURROW_STATE_DIR or an explicitly named file set it, otherwise the
	// default state directory under $HOME. Never a directory the discovered
	// file chose, which would let a repository vouch for itself; empty when
	// there is no home directory to use.
	TrustDir string
	// MSSQLEULA is how AcceptMSSQLEULA was set: "flag" or "env", "" when
	// it was not.
	MSSQLEULA string
	// OmniTerms is how AlloyDB.AcceptOmniTerms was set: "flag", "env" or
	// "file", "" when it was not.
	OmniTerms string
	// TimesFMTerms and TabFMTerms are how AcceptTimesFMTerms and
	// AcceptTabFMTerms were set: "flag" or "env", "" when they were not.
	TimesFMTerms string
	TabFMTerms   string
	// OracleTerms is how AlloyDB.AcceptOracleInstantClientTerms was set:
	// "flag", "env" or "file", "" when it was not.
	OracleTerms string
}

// AlloyDBSettings are AlloyDB for PostgreSQL's settings.
type AlloyDBSettings struct {
	// AcceptOmniTerms is the user's acceptance of Google's AlloyDB Omni
	// licence terms (OmniTermsURL) for the AlloyDB clusters this instance
	// creates, whose servers then run Google's AlloyDB Omni image (#2207):
	// set by `up --accept-alloydb-omni-terms`,
	// CLOUDBURROW_ACCEPT_ALLOYDB_OMNI_TERMS=Y, or alloydb.acceptOmniTerms in
	// a configuration file the user named with --config or
	// CLOUDBURROW_CONFIG; never by default, and never by a ./cloudburrow.json
	// found in the working directory, which a repository can ship and the
	// developer has not necessarily read. Source.OmniTerms says which.
	AcceptOmniTerms bool `json:"acceptOmniTerms,omitempty"`
	// AcceptOracleInstantClientTerms is the user's acceptance of Oracle's
	// licence terms for Oracle Instant Client (OracleInstantClientTermsURL)
	// for the AlloyDB clusters this instance creates, whose servers then
	// run an image that downloads Instant Client and builds oracle_fdw
	// with it (#2316): set by `up --accept-oracle-instant-client-terms`,
	// CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS=Y, or
	// alloydb.acceptOracleInstantClientTerms in a configuration file the
	// user named; never by default, and never by a discovered
	// ./cloudburrow.json. Source.OracleTerms says which.
	AcceptOracleInstantClientTerms bool `json:"acceptOracleInstantClientTerms,omitempty"`
	// KeyCheckInterval is how often the clusters' customer-managed keys
	// are checked (#2313): 0 is Google's, about every five minutes (`up
	// --alloydb-key-check-interval`); tests set it shorter.
	KeyCheckInterval Duration `json:"keyCheckInterval,omitempty"`
	// VolumeInitialMiB is the first size of an encrypted server's volume,
	// which grows on its own as it fills (#2313): 0 is 10 GiB (`up
	// --alloydb-volume-initial-mib`); tests set it smaller, to grow it.
	VolumeInitialMiB int `json:"volumeInitialMiB,omitempty"`
}

// TimesFMTermsURL and TabFMTermsURL are the licences of
// google/timesfm-3.0-pytorch and google/tabfm-1.1.0-pytorch at their
// pinned revisions (internal/modelgarden's TimesFM3Model and TabFMModels,
// which TestTermsURLsMatchThePins holds them to).
const (
	TimesFMTermsURL = "https://huggingface.co/google/timesfm-3.0-pytorch/blob/297aa8f81ab7e152fa70c00de64e2da596d50572/LICENSE"
	TabFMTermsURL   = "https://huggingface.co/google/tabfm-1.1.0-pytorch/blob/d7cfd3b8d184d7c8fed4210aeba9e1c967d45f2a/LICENSE"
)

// OmniTermsURL is Google's AlloyDB Omni licence terms.
const OmniTermsURL = "https://cloud.google.com/terms/alloydb-omni-marketplace-terms"

// OracleInstantClientTermsURL is Oracle's licence terms for Oracle Instant
// Client, which its download pages link.
const OracleInstantClientTermsURL = "https://www.oracle.com/downloads/licenses/instant-client-lic.html"

// DefaultNodeImage is the pinned Kubernetes node image. It is duplicated from
// dependencies.json, which remains the source of truth; TestPinsMatchTheInventory
// keeps them in step (#597). Pinned by the multi-arch index digest (linux/amd64
// and linux/arm64), so the tag cannot be moved to different bytes.
const DefaultNodeImage = "kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed"

// GKEPreviousNodeImage is the kind node image of the Kubernetes Engine
// API's second served version, one minor below DefaultNodeImage, so a
// cluster can be made on it and upgraded (#2069). Pinned as DefaultNodeImage
// is, from the same kind release's notes; dependencies.json's
// gkePreviousNodeImage is the source of truth.
const GKEPreviousNodeImage = "kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0"

// DefaultName is the instance name used when none is given.
const DefaultName = "cloudburrow"

// Default returns the configuration used when nothing else is specified.
func Default() Config {
	return Config{
		Name:        DefaultName,
		BindAddress: "127.0.0.1",
		AllowRemote: false,
		Endpoints: Endpoints{
			Control: 9000,
			Storage: 9001,
			PubSub:  9002,
			Tasks:   9003,
			Run:     9004,
			Secrets: 9006,
			// Cloud KMS, in-process.
			KMS: 9018,
			// Always on: the project registry always exists, so its API does.
			ResourceManager: 9007,
			// Cloud Scheduler, beside Cloud Tasks in the in-process block.
			Scheduler: 9008,
			// Cloud Logging, in the in-process block.
			Logging: 9009,
			// 9080 rather than the 900x block: this is the port a developer
			// types into a browser, not one an SDK is pointed at.
			Ingress: 9080,
			// Back in the 900x block: this is an endpoint a client library is
			// pointed at, not one a human types into a browser.
			Metadata: 9005,
			Console:  9090,
			// The opt-in emulators get their own block, clear of the core
			// services' 900x range so neither has to move when the other grows.
			Firestore: 9010,
			Datastore: 9011,
			Bigtable:  9012,
			Spanner:   9013,
			BigQuery:  9014,
			// The Storage Read API: a second port for the same service.
			BigQueryStorage: 9015,
			Memorystore:     9016,
			// The admin API, served in-process over that server (#1302).
			MemorystoreAdmin: 9021,
			CloudSQLMySQL:    9017,
			// After KMS's 9018: the next free port in the block.
			CloudSQL: 9019,
			// The Cloud SQL Admin API (#1301), over the two servers above.
			SQLAdmin: 9020,
			// Spanner's second port, its REST API (#1331). 9020 and 9021
			// are Cloud SQL Admin's and Memorystore's admin APIs.
			SpannerREST: 9022,
			// The Service Usage API (#1352), always on beside Resource
			// Manager: the next free port in the block.
			ServiceUsage: 9023,
			// The Backup and DR Service (#1433): the next free port.
			BackupDR: 9024,
			// The ONNX runner of the onnx build (#1711): the next free
			// port.
			ONNX: 9025,
			// Firestore with MongoDB compatibility (#1703): the next free
			// port after the ONNX runner's 9025.
			FirestoreMongoDB: 9026,
			// The TensorFlow SavedModel converter (#1775): the next free
			// port.
			TFConvert: 9027,
			// Certificate Authority Service (#1834): the next free port.
			PrivateCA: 9028,
			// The API Keys API (#1915), always on beside Service Usage: the
			// next free port.
			APIKeys: 9029,
			// The Kubernetes Engine API (#1913): the next free port after the
			// API Keys API's 9029.
			GKE: 9030,
			// Cloud Monitoring (#1939): after 9029-9030 (API Keys, GKE)
			// and the ports other open branches took.
			Monitoring: 9033,
			// The Compute Engine API (#1936): its own port, as
			// compute.googleapis.com is its own API, the next free one
			// after Kubernetes Engine's 9030.
			Compute: 9031,
			// The Cloud Storage companion APIs (#1957): 9029-9034 are taken
			// by branches in flight, so the next three after them.
			StorageBatchOperations: 9035,
			StorageInsights:        9036,
			StorageTransfer:        9037,
			// The BigQuery Data Transfer Service (#1948): 9031 to 9033 are
			// taken by other branches, so 9034.
			DataTransfer: 9034,
			// BigQuery sharing (#1960): 9034 to 9041 are taken by open
			// branches (BigQuery Data Transfer, the Storage companions,
			// Workflows), so 9042.
			AnalyticsHub: 9042,
			// The Data Lineage API (#2783): 9081 is free on main and on
			// every open branch (2026-12-16), after the ingress's 9080.
			DataLineage: 9081,
			// The Firebase Rules API (#2048), beside Firestore: the next
			// free port after BigQuery sharing's 9042.
			FirebaseRules: 9043,
			// Workflows (#1986): after 9029-9037, which the API Keys API,
			// Kubernetes Engine, Compute Engine, Monitoring and other open
			// branches took.
			Workflows: 9038,
			// Parameter Manager (#2054): 9039 to 9046 are taken by open
			// branches, so 9047.
			ParameterManager: 9047,
			// Dataform (#2105): 9048 to 9057 are left to open branches.
			Dataform: 9058,
			// Dataproc (#2156): 9059 to 9065 are left to open branches.
			Dataproc: 9066,
			// App Hub (#2110): the next free port.
			AppHub: 9048,
			// Filestore (#2192): 9050 to 9070 are taken or claimed by open
			// branches, so 9071.
			Filestore: 9071,
			// Dataflow (#2215): 9072 and 9073 are left to open branches.
			Dataflow: 9074,
			// Cloud Trace (#2118): past the ports open branches took.
			Trace: 9052,
			// AlloyDB (#2191): past the ports open branches took.
			AlloyDB: 9063,
			// Database Migration Service (#2252): 9075 is left to open
			// branches.
			DataMigration: 9076,
			// Datastream (#3040): 9081 is Data Lineage's on an open
			// branch, so 9082.
			Datastream: 9082,
			// Cloud Workstations (#3374): 9083 is free on main and every
			// open branch (2026-12-23).
			Workstations: 9083,
			// Cloud DNS's DNS server (#2350): 9077 is free on main and on
			// every open branch (2026-11-30).
			CloudDNS: 9077,
			// Managed Service for Apache Kafka (#2358): 9077 is Cloud
			// DNS's on an open branch, so 9078 for the API; its brokers'
			// listener is on 9092, the port of Google's bootstrap
			// addresses.
			ManagedKafka:       9078,
			ManagedKafkaBroker: 9092,
			// Its mTLS listener (#2358 round 3) on 9093, beside the
			// brokers' 9092: Google's mTLS port, 9192, is outside the
			// port base's block of 100 (#2376), where the brokers of an
			// instance at base+100 would be. Pods still reach the
			// brokers' names at 9192.
			ManagedKafkaMTLS: 9093,
			// Service Directory (#2357 round 4): 9078 is Managed Kafka's
			// (#2358), and 9079 is free on main and every open branch
			// (2026-12-02).
			ServiceDirectory: 9079,
			// The Spark procedure runner (#2104): the next free port after
			// App Hub's 9048.
			Spark: 9049,
			// OS-assigned. The port is not what enables local AI —
			// LocalAI.ModelPath is. A configured port with no model binds
			// nothing, so there is no endpoint answering every request with
			// "no runtime configured".
			LocalAI: 0,
		},
		Cluster: Cluster{
			Provider:  "kind",
			NodeImage: DefaultNodeImage,
			Namespace: "cloudburrow",
		},
		Mode:            ModePersistent,
		StateDir:        defaultStateDir(),
		Services:        nil, // nil means all; resolved by EnabledServices
		ShutdownTimeout: Duration(30 * time.Second),
		ReadyTimeout:    Duration(5 * time.Minute),
		HooksDir:        filepath.Join(".cloudburrow", "hooks"),
		HookTimeout:     Duration(5 * time.Minute),
		LogLevel:        "info",
		EmulatorHeapMiB: DefaultEmulatorHeapMiB,
		BigQueryHeapMiB: DefaultBigQueryHeapMiB,
	}
}

// DefaultEmulatorHeapMiB is the Java emulators' default maximum heap
// (#1603). 512 MiB held the soak in docs/soak.md, but not a realistic
// document set (#1611, measured): 100,000 documents of about 1 KB held
// 330 MiB of Firestore's heap, and 512 MiB filled before 200,000, which made it
// exit and lose every document; Datastore's 100,000 entities held 175 MiB,
// and 410 MiB while its emulator wrote them to disk. 1024 MiB holds about
// twice that.
const DefaultEmulatorHeapMiB = 1024

// DefaultBigQueryHeapMiB is the BigQuery emulator's default GOMEMLIMIT
// (#1618). Measured on a standalone emulator in a loop of jobs.query: with
// no limit 6,300 queries took it to 2.3 GB, of which an idle collection
// returned 0.7 GB, and under 300 MiB 4,500 queries held it at 281 MB, so
// its live heap was under that; the 90-minute soak's container reached
// 318 MiB unbounded. 512 MiB is about twice the live heap measured, so a
// larger table does not make it collect continuously, and the limit is
// soft: past it the runtime collects more often, it never fails.
const DefaultBigQueryHeapMiB = 512

// MinEmulatorHeapMiB and MaxEmulatorHeapMiB bound EmulatorHeapMiB (and
// BigQueryHeapMiB) when it
// is not 0: below 128 MiB the emulators fail under the soak's load, and
// above 16 GiB it is no longer a bound on a developer's machine.
const (
	MinEmulatorHeapMiB = 128
	MaxEmulatorHeapMiB = 16384
)

func defaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".cloudburrow"
	}
	return filepath.Join(home, ".cloudburrow")
}

// DefaultProject is the project this instance serves by default: the one the
// console opens on, the ADC fixture and metadata server report, `env` exports,
// and the project registry is seeded with.
//
// It used to be the instance name, unconditionally. But the two follow
// different rules — an instance name may be 1–32 characters and start with a
// digit, a project ID must be 6–30 and start with a letter — so `up --name demo`
// started a healthy instance whose own default project every Cloud Run and Cloud
// Tasks call then refused as malformed. Nothing said the name was the cause.
//
// So the name is used when it is also a valid project ID, which covers the
// default instance and every existing instance that worked. Otherwise a project
// is derived from it deterministically, so the same name always yields the same
// project. An explicit Project wins over both.
func (c Config) DefaultProject() string {
	if c.Project != "" {
		return c.Project
	}
	return ProjectForName(c.Name)
}

// ProjectForName derives a valid project ID from an instance name.
//
// The name itself when it qualifies. Otherwise the smallest change that makes it
// qualify, so the result is still recognisably the instance's: a letter prefix
// when it starts with a digit, a "-local" suffix when it is too short, and
// truncation when it is too long.
func ProjectForName(name string) string {
	if resource.ValidProjectID(name) {
		return name
	}
	p := name
	if p == "" || p[0] < 'a' || p[0] > 'z' {
		p = "cb-" + p
	}
	if len(p) > 30 {
		p = p[:30]
	}
	p = strings.TrimRight(p, "-")
	if len(p) < 6 {
		p += "-local"
	}
	if resource.ValidProjectID(p) {
		return p
	}
	// Unreachable for any name Validate accepts; kept so a future change to the
	// name rule cannot make this return something that is not a project ID.
	return DefaultName
}

// ClusterName returns the kind cluster name for this instance. It always
// begins with "cloudburrow" so that ownership is identifiable and an unrelated
// cluster can never be mistaken for ours.
func (c Config) ClusterName() string {
	if c.Name == DefaultName {
		return DefaultName
	}
	return DefaultName + "-" + c.Name
}

// KubeconfigPath returns the explicit kubeconfig path for this instance.
func (c Config) KubeconfigPath() string {
	if c.Cluster.Kubeconfig != "" {
		return c.Cluster.Kubeconfig
	}
	return filepath.Join(c.StateDir, c.Name, "kubeconfig")
}

// InstanceDir is the per-instance directory holding host-side artifacts: the
// generated kubeconfig, the kind configuration, and anything else that
// belongs to this instance and not another.
func (c Config) InstanceDir() string {
	return filepath.Join(c.StateDir, c.Name)
}

// OwnerLabels are applied to every resource CloudBurrow creates, so cleanup can
// never touch something it does not own.
func (c Config) OwnerLabels() map[string]string {
	return map[string]string{
		"cloudburrow.dev/owned":    "true",
		"cloudburrow.dev/instance": c.Name,
	}
}

// EnabledServices returns the services to start, in deterministic order. A nil
// selection means all services; Validate rejects an explicitly empty one.
func (c Config) EnabledServices() []Service {
	if len(c.Services) == 0 {
		return AllServices()
	}
	set := make(map[Service]bool, len(c.Services))
	for _, s := range c.Services {
		set[s] = true
	}
	var out []Service
	for _, s := range KnownServices() {
		if set[s] {
			out = append(out, s)
		}
	}
	return out
}

// EphemeralServices returns enabled services whose state never survives a
// restart, so the CLI can say so rather than letting a user assume otherwise.
func (c Config) EphemeralServices() []Service {
	var out []Service
	for _, s := range c.EnabledServices() {
		if s.Persistence() == PersistenceNone || c.Mode == ModeEphemeral {
			out = append(out, s)
		}
	}
	return out
}

// DefaultCloudSQLConnectorPort is the port the Cloud SQL connectors dial:
// serverProxyPort in cloud.google.com/go/cloudsqlconn, and the same constant
// in the Java and Python connectors and the Auth Proxy.
const DefaultCloudSQLConnectorPort = 3307

// CloudSQLConnectorAddr is the address the Cloud SQL connector listener
// binds: CloudSQLConnector, or bindAddress at port 3307.
func (c Config) CloudSQLConnectorAddr() string {
	if c.CloudSQLConnector != "" {
		return c.CloudSQLConnector
	}
	return net.JoinHostPort(c.BindAddress, strconv.Itoa(DefaultCloudSQLConnectorPort))
}

// DefaultAlloyDBConnectorPort is the port the AlloyDB connectors dial:
// serverProxyPort in cloud.google.com/go/alloydbconn, and the same
// constant in the Java and Python connectors and the Auth Proxy.
const DefaultAlloyDBConnectorPort = 5433

// AlloyDBConnectorPortOffset is the AlloyDB connectors' listener's place
// in a PortBase layout: PortBase+85, a port no default endpoint takes.
const AlloyDBConnectorPortOffset = 85

// AlloyDBConnectorAddr is the address the AlloyDB connectors' listener
// binds: AlloyDBConnector; or bindAddress at port 5433, the connectors'
// own, with the default layout, as every fixed default is at the default
// base; or, with another PortBase, at PortBase+85, so a second instance's
// listener moves with the rest of its ports.
func (c Config) AlloyDBConnectorAddr() string {
	if c.AlloyDBConnector != "" {
		return c.AlloyDBConnector
	}
	port := DefaultAlloyDBConnectorPort
	if c.PortBase != 0 && c.PortBase != DefaultPortBase {
		port = c.PortBase + AlloyDBConnectorPortOffset
	}
	return net.JoinHostPort(c.BindAddress, strconv.Itoa(port))
}

// IsLoopback reports whether BindAddress is a loopback address.
func (c Config) IsLoopback() bool {
	ip := net.ParseIP(c.BindAddress)
	return ip != nil && ip.IsLoopback()
}

// instanceNameRE matches names usable as a Kubernetes label value and as part
// of a kind cluster name.
var instanceNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)

// nodeImageRE requires an explicit tag or digest, or both. An untagged
// reference would resolve to a mutable "latest", which ADR-0005 forbids in
// anything reproducible; tag@digest is the form the default uses (#597),
// the tag saying which Kubernetes it is and the digest fixing the bytes.
var nodeImageRE = regexp.MustCompile(`^[^:@\s]+(:[^:@\s]+|@sha256:[a-f0-9]{64}|:[^:@\s]+@sha256:[a-f0-9]{64})$`)

// FieldError is a single configuration problem, naming the field, the offending
// value, and what is wrong with it.
type FieldError struct {
	Field   string
	Value   string
	Message string
}

func (e FieldError) Error() string {
	if e.Value == "" {
		return fmt.Sprintf("%s: %s", e.Field, e.Message)
	}
	return fmt.Sprintf("%s: %s (got %q)", e.Field, e.Message, e.Value)
}

// ValidationError aggregates every problem found in one pass.
//
// Reporting all problems at once is deliberate: a developer fixing a config
// file should not have to restart six times to discover six mistakes.
type ValidationError struct {
	Problems []FieldError
}

func (e *ValidationError) Error() string {
	if len(e.Problems) == 1 {
		return "invalid configuration: " + e.Problems[0].Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "invalid configuration (%d problems):", len(e.Problems))
	for _, p := range e.Problems {
		b.WriteString("\n  - ")
		b.WriteString(p.Error())
	}
	return b.String()
}

// Validate checks the configuration and returns a *ValidationError listing
// every problem, or nil when the configuration is usable.
//
// This runs before a cluster is created or a listener opened, so a
// misconfigured instance fails with an actionable message rather than
// half-starting.
func (c *Config) Validate() error {
	var problems []FieldError
	add := func(field, value, msg string) {
		problems = append(problems, FieldError{Field: field, Value: value, Message: msg})
	}
	if c.TabFMVersion != "" && c.TabFMVersion != "1.0.0" && c.TabFMVersion != "1.1.0" {
		add("tabfm-version", c.TabFMVersion, "must be 1.0.0 or 1.1.0, the TabFM checkpoints published")
	}
	if c.AlloyDB.KeyCheckInterval < 0 {
		add("alloydb.keyCheckInterval", time.Duration(c.AlloyDB.KeyCheckInterval).String(), "must not be negative")
	}
	if c.AlloyDB.VolumeInitialMiB < 0 || (c.AlloyDB.VolumeInitialMiB > 0 && c.AlloyDB.VolumeInitialMiB < 512) {
		add("alloydb.volumeInitialMiB", strconv.Itoa(c.AlloyDB.VolumeInitialMiB), "must be 0 (10 GiB) or at least 512")
	}

	switch c.LocalAI.Accelerator {
	case "", "cpu":
	case "metal":
		if !MetalAvailable() {
			add("localAI.accelerator", c.LocalAI.Accelerator, "metal is the Apple GPU, on macOS on Apple silicon only; use cpu here")
		}
	default:
		add("localAI.accelerator", c.LocalAI.Accelerator, "must be metal or cpu")
	}

	if c.LocalAI.ModelGardenProxy != "" {
		if u, err := url.Parse(c.LocalAI.ModelGardenProxy); err != nil || u.Scheme != "http" || u.Hostname() == "" || u.Port() == "" ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			add("localAI.modelGardenProxy", c.LocalAI.ModelGardenProxy, "must be an http://HOST:PORT proxy URL, such as http://172.17.0.1:3128")
		}
	}

	if c.AppEngineURL != "" {
		if u, err := url.Parse(c.AppEngineURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("appEngineUrl", c.AppEngineURL, "must be an http:// or https:// URL, such as http://localhost:8080")
		}
	}

	if h := c.EmulatorHeapMiB; h != 0 && (h < MinEmulatorHeapMiB || h > MaxEmulatorHeapMiB) {
		add("emulatorHeapMiB", strconv.Itoa(h), fmt.Sprintf("must be 0 (unbounded) or between %d and %d", MinEmulatorHeapMiB, MaxEmulatorHeapMiB))
	}

	if h := c.BigQueryHeapMiB; h != 0 && (h < MinEmulatorHeapMiB || h > MaxEmulatorHeapMiB) {
		add("bigQueryHeapMiB", strconv.Itoa(h), fmt.Sprintf("must be 0 (no limit) or between %d and %d", MinEmulatorHeapMiB, MaxEmulatorHeapMiB))
	}

	for _, m := range sortedQuotaMetrics(c.RequestQuotas) {
		if v := c.RequestQuotas[m]; v < 0 {
			add("requestQuotas."+m, strconv.FormatInt(v, 10), "must be a count of requests per minute, 0 or more")
		}
	}

	// Instance name. It becomes a cluster name and a label value, so its
	// character set is not ours to choose.
	switch {
	case c.Name == "":
		add("name", "", "must not be empty")
	case !instanceNameRE.MatchString(c.Name):
		add("name", c.Name, "must be lowercase alphanumeric with internal hyphens, at most 32 characters")
	}

	// An explicit project must be one every service will accept. Refused here
	// rather than at the first API call, which is where it used to surface — as
	// a malformed resource name, far from its cause.
	if c.Project != "" && !resource.ValidProjectID(c.Project) {
		add("project", c.Project, "must be a valid project ID: 6-30 lowercase letters, "+
			"digits and hyphens, starting with a letter and not ending with a hyphen")
	}

	// Bind address. Hostnames are rejected: resolution can change what the
	// process binds between runs, which is a poor property for a security
	// boundary to have.
	ip := net.ParseIP(c.BindAddress)
	switch {
	case c.BindAddress == "":
		add("bindAddress", "", "must not be empty")
	case ip == nil:
		add("bindAddress", c.BindAddress, "must be an IP address literal, not a hostname")
	case !ip.IsLoopback() && !c.AllowRemote:
		add("bindAddress", c.BindAddress,
			"binds a non-loopback address, which exposes an unauthenticated emulator "+
				"to the network; pass --allow-remote to confirm")
	}

	if c.Compute != "" {
		if _, err := remotecompute.ParseTarget(c.Compute); err != nil {
			add("compute", c.Compute, "must be empty (this machine's Docker) or ssh://[user@]host[:port] (#2209): "+err.Error())
		}
	}

	// The Cloud SQL connector listener (#1364): an IP literal and a port,
	// loopback unless --allow-remote, as bindAddress is.
	if c.CloudSQLConnector != "" {
		host, port, err := net.SplitHostPort(c.CloudSQLConnector)
		hip := net.ParseIP(host)
		n, perr := strconv.Atoi(port)
		switch {
		case err != nil || perr != nil || n < 1 || n > 65535:
			add("cloudsqlConnector", c.CloudSQLConnector, "must be host:port, with a port between 1 and 65535 (default: bindAddress:3307)")
		case hip == nil:
			add("cloudsqlConnector", c.CloudSQLConnector, "must be an IP address literal, not a hostname")
		case !hip.IsLoopback() && !c.AllowRemote:
			add("cloudsqlConnector", c.CloudSQLConnector,
				"binds a non-loopback address, which exposes an unauthenticated emulator "+
					"to the network; pass --allow-remote to confirm")
		}
	}

	// The AlloyDB connector listener (#2376), as Cloud SQL's.
	if c.AlloyDBConnector != "" {
		host, port, err := net.SplitHostPort(c.AlloyDBConnector)
		hip := net.ParseIP(host)
		n, perr := strconv.Atoi(port)
		switch {
		case err != nil || perr != nil || n < 1 || n > 65535:
			add("alloydbConnector", c.AlloyDBConnector, "must be host:port, with a port between 1 and 65535 (default: bindAddress:5433, or a port of the instance's port range)")
		case hip == nil:
			add("alloydbConnector", c.AlloyDBConnector, "must be an IP address literal, not a hostname")
		case !hip.IsLoopback() && !c.AllowRemote:
			add("alloydbConnector", c.AlloyDBConnector,
				"binds a non-loopback address, which exposes an unauthenticated emulator "+
					"to the network; pass --allow-remote to confirm")
		}
	}

	// Port base. Checked on its own so a base that runs off the end of the
	// port range is reported once, by name, rather than as a list of
	// endpoints the user never set.
	if c.PortBase != 0 && (c.PortBase < MinPortBase || c.PortBase > MaxPortBase()) {
		add("portBase", fmt.Sprint(c.PortBase), fmt.Sprintf(
			"must be 0 (the defaults, from %d) or between %d and %d, so every port it lays out "+
				"(up to base+%d) stays below 65536", DefaultPortBase, MinPortBase, MaxPortBase(),
			65535-MaxPortBase()))
	}

	// Port range (#2376): well formed, and holding every fixed port, so
	// an instance confined to it is confined whole.
	if c.PortRange != "" {
		if r, err := portrange.Parse(c.PortRange); err != nil {
			add("portRange", c.PortRange, err.Error())
		} else {
			for _, np := range c.Endpoints.Named() {
				if np.Port > 0 && !r.Contains(np.Port) {
					add("endpoints."+np.Name, fmt.Sprint(np.Port), fmt.Sprintf(
						"is outside portRange %s; every fixed port must lie in it (set --port-base inside the range, or the port)", r))
				}
			}
		}
	}

	// Endpoints. 0 means "let the OS choose", so only non-zero ports are
	// checked for range and uniqueness.
	dupHint := ""
	if c.PortBase != 0 {
		dupHint = fmt.Sprintf("; portBase %d moved the defaults, so an explicit port can land on one of them", c.PortBase)
	}
	seen := map[int]string{}
	for _, np := range c.Endpoints.Named() {
		field := "endpoints." + np.Name
		switch {
		case np.Port < 0 || np.Port > 65535:
			add(field, fmt.Sprint(np.Port), "must be between 0 and 65535")
		case np.Port == 0:
			// OS-assigned; duplicates are impossible.
		default:
			if other, dup := seen[np.Port]; dup {
				add(field, fmt.Sprint(np.Port),
					fmt.Sprintf("duplicates endpoints.%s; each surface needs its own port%s", other, dupHint))
			} else {
				seen[np.Port] = np.Name
			}
		}
	}

	// Cluster.
	if c.Cluster.Provider != "kind" {
		add("cluster.provider", c.Cluster.Provider, `only "kind" is supported`)
	}
	switch {
	case c.Cluster.NodeImage == "":
		add("cluster.nodeImage", "", "must be set")
	case !nodeImageRE.MatchString(c.Cluster.NodeImage):
		add("cluster.nodeImage", c.Cluster.NodeImage,
			"must carry an explicit tag or digest; an untagged reference is a mutable target")
	}
	switch {
	case c.Cluster.Namespace == "":
		add("cluster.namespace", "", "must not be empty")
	case !instanceNameRE.MatchString(c.Cluster.Namespace):
		add("cluster.namespace", c.Cluster.Namespace, "must be a valid Kubernetes namespace name")
	}

	// Each allowed origin is one exact web origin (#677).
	for _, o := range c.Storage.CORSAllowOrigins {
		if _, err := hostguard.ParseOrigin(o); err != nil {
			add("storage.corsAllowOrigins", o, err.Error())
		}
	}

	// storage.backend was a switch between two implementations (#488); the
	// builtin server is now the only one (#519).
	if c.Storage.Backend != "" {
		add("storage.backend", c.Storage.Backend, "was removed: CloudBurrow's own Cloud Storage server is the only backend (#519); remove the setting")
	}

	// Mode.
	switch c.Mode {
	case ModeEphemeral, ModePersistent:
	case "":
		add("mode", "", fmt.Sprintf("must be %q or %q", ModeEphemeral, ModePersistent))
	default:
		add("mode", string(c.Mode), fmt.Sprintf("must be %q or %q", ModeEphemeral, ModePersistent))
	}

	// State directory. Host-side only; an existing path must be usable.
	if strings.TrimSpace(c.StateDir) == "" {
		add("stateDir", "", "must be set")
	} else if info, err := os.Stat(c.StateDir); err == nil && !info.IsDir() {
		add("stateDir", c.StateDir, "exists but is not a directory")
	}

	// Services.
	known := map[Service]bool{}
	for _, s := range KnownServices() {
		known[s] = true
	}
	if c.Services != nil && len(c.Services) == 0 {
		// Distinguishable from nil, which means "unset, so start everything".
		add("services", "", "must name at least one service; omit the flag to start all of them")
	}
	dupes := map[Service]bool{}
	for _, s := range c.Services {
		switch {
		case !known[s]:
			add("services", string(s), "unknown service; must be one of "+joinServices(KnownServices()))
		case dupes[s]:
			add("services", string(s), "listed more than once")
		default:
			dupes[s] = true
		}
	}

	// Timeouts.
	if c.ShutdownTimeout <= 0 {
		add("shutdownTimeout", c.ShutdownTimeout.String(), "must be greater than zero")
	}
	if c.ReadyTimeout <= 0 {
		add("readyTimeout", c.ReadyTimeout.String(), "must be greater than zero")
	}

	// Hook environment names, checked so a typo is not silently nothing.
	for _, name := range c.HookEnv {
		if !isEnvName(name) {
			add("hookEnv", name, "must be an environment variable name: letters, digits and underscores, not starting with a digit")
		}
	}

	switch c.IAMEnforcement {
	case "", IAMEnforcementOff, IAMEnforcementOn:
	default:
		add("iamEnforcement", c.IAMEnforcement, "must be off or on")
	}

	// Log level.
	switch c.LogLevel {
	case "trace", "debug", "info", "warn", "error":
	default:
		add("logLevel", c.LogLevel, "must be one of trace, debug, info, warn, error")
	}

	if len(problems) > 0 {
		sort.SliceStable(problems, func(i, j int) bool { return problems[i].Field < problems[j].Field })
		return &ValidationError{Problems: problems}
	}
	return nil
}

// isEnvName reports whether s is a portable environment variable name.
func isEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func joinServices(s []Service) string {
	parts := make([]string, len(s))
	for i, v := range s {
		parts[i] = string(v)
	}
	return strings.Join(parts, ", ")
}

// IAM enforcement modes (#1879).
const (
	IAMEnforcementOff = "off"
	IAMEnforcementOn  = "on"
)

// IAMEnforced reports whether served APIs check IAM permissions (#1879).
func (c Config) IAMEnforced() bool { return c.IAMEnforcement == IAMEnforcementOn }

func sortedQuotaMetrics(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
