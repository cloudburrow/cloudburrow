package managedkafka

// Managed Kafka Connect (#2358 round 2): Connect clusters and their
// connectors, on real Kafka Connect workers (Apache Kafka's own
// connect-distributed, Apache-2.0) in the instance's cluster, with the
// connector plugins Google documents
// (docs.cloud.google.com/managed-service-for-apache-kafka/docs/
// connect-cluster/connectors-overview, read 2026-12-02):
//
//   - MirrorMaker 2's source, checkpoint and heartbeat connectors, which
//     Kafka ships;
//   - Pub/Sub source and sink, googleapis/java-pubsub-group-kafka-connector;
//   - the Cloud Storage sink, Aiven's cloud-storage-connectors-for-apache-kafka;
//   - the BigQuery sink, Aiven's bigquery-connector-for-apache-kafka (its
//     classes still named com.wepay...).
//
// The workers reach the instance's Pub/Sub, Cloud Storage and BigQuery at
// Google's own host names (a relay of the CLI answers them with the
// instance's CA, which the workers trust), with tokens from the instance's
// metadata server, as Google's workers take their service agent's. Round
// 4 adds the PostgreSQL source connectors (Debezium, debezium.go).
//
// The API keeps each connector's configuration and hands it to the
// workers' REST API; their state is what the workers report.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/components"
)

// ConnectSpec is what a ConnectProvisioner runs for a Connect cluster.
type ConnectSpec struct {
	// ConnectCluster is the Connect cluster's resource name.
	ConnectCluster string
	// Server is the worker's server (Deployment and Service) name.
	Server string
	// Kafka is the primary Kafka cluster's spec: its brokers' INTERNAL
	// listeners and the service agent's login.
	Kafka Spec
	// GroupID is the workers' group.id.
	GroupID string
	// TopicSuffix names the internal topics, Google's
	// PROJECT-LOCATION-CONNECT_CLUSTER-UUID (components.ConnectTopic).
	TopicSuffix string `json:",omitempty"`
	// Workers is how many workers run (ConnectWorkers; 0 is one, a round 2
	// state file).
	Workers int `json:",omitempty"`
	// Config are the worker configurations the cluster overrides.
	Config map[string]string
	// Secrets are the secret versions the workers mount (secret_paths):
	// file name under /var/secrets -> value. Not kept in the state file;
	// read again from Secret Manager when the worker is started.
	Secrets map[string]string `json:"-"`
	// SecretPaths are the secret versions to read.
	SecretPaths []string
	// VCPUMillis and MemoryBytes are the worker's capacity.
	VCPUMillis  int64
	MemoryBytes int64
}

// ConnectProvisioner runs a Connect cluster's worker.
type ConnectProvisioner interface {
	// ProvisionConnect runs spec's worker (again, after a restart) and
	// returns its REST API's host address once it serves.
	ProvisionConnect(ctx context.Context, spec ConnectSpec) (restAddr string, err error)
	// RemoveConnect stops the worker.
	RemoveConnect(ctx context.Context, spec ConnectSpec) error
}

// SecretLookup reads a Secret Manager secret version's payload.
type SecretLookup func(ctx context.Context, version string) ([]byte, error)

// ConnectWorkers is how many workers a Connect cluster runs: Google
// "distributes workers across a minimum of three zones"
// (kafka-connect-overview, read 2026-12-02), so three, one a zone, each
// with a third of the Connect cluster's capacity. Google does not say how
// the count grows with the capacity: it stays three (UNVERIFIED, docs
// re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-connect-overview).
const ConnectWorkers = 3

// Count is how many workers spec runs.
func (c ConnectSpec) Count() int {
	if c.Workers <= 0 {
		return 1
	}
	return c.Workers
}

// WorkerName is worker n's server name: worker 0 is Server, whose REST
// API the API calls.
func (c ConnectSpec) WorkerName(n int) string {
	if n == 0 {
		return c.Server
	}
	return fmt.Sprintf("%s-w%d", c.Server, n)
}

// Topic names an internal topic: kind is configs, offsets or status.
func (c ConnectSpec) Topic(kind string) string {
	return components.ConnectTopic(c.TopicSuffix, c.GroupID, kind)
}

// Google's per-Connect-cluster limits (troubleshoot-kafka-connect, read
// 2026-12-02): "A Connect Cluster can have a maximum of 20 connectors. A
// connector can have a maximum of 200 tasks."
const (
	maxConnectors = 20
	maxTasks      = 200
)

// connectDetached is ConnectCluster.State DETACHED, which the discovery
// document publishes and the v1 proto does not yet (overlay.go): "the
// underlying Kafka cluster has been deleted or is in the process of being
// deleted ... the Connect Cluster is permanently stopped"
// (troubleshoot-kafka-connect).
const connectDetached = mkpb.ConnectCluster_State(4)

// newUUID is a random UUID, version 4.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// detachLocked marks the Connect clusters of a Kafka cluster being deleted
// DETACHED and stops their workers, for good.
func (s *Server) detachLocked(kafka string) {
	for name, r := range s.connect {
		if r.C.GetKafkaCluster() != kafka || r.C.GetState() == connectDetached {
			continue
		}
		r.C.State = connectDetached
		r.C.UpdateTime = timestamppb.New(s.now())
		r.restAddr = ""
		spec := r.Spec
		if s.opts.ConnectProvisioner != nil {
			s.work.Add(1)
			go func() {
				defer s.work.Done()
				_ = s.opts.ConnectProvisioner.RemoveConnect(s.bg, spec)
			}()
		}
		if s.opts.Logf != nil {
			s.opts.Logf("managedkafka: %s: DETACHED: its Kafka cluster %s is being deleted", name, kafka)
		}
	}
	_ = s.saveLocked()
}

// ConnectServerName names a Connect cluster's worker.
func ConnectServerName(name string) string {
	return "kconnect-" + strings.TrimPrefix(ServerName(name), ServerPrefix)
}

// ConnectServerPrefix starts every Connect worker's server name.
const ConnectServerPrefix = "kconnect-"

type connectClusterRecord struct {
	C        *mkpb.ConnectCluster
	Spec     ConnectSpec
	restAddr string
	startErr string
}

type connectorRecord struct {
	C *mkpb.Connector
	// retries counts each failed task's restarts (the task restart
	// policy), by task id; next is when it is next restarted.
	retries map[int]int
	next    map[int]time.Time
}

type keptConnectCluster struct {
	Cluster json.RawMessage `json:"cluster"`
	Spec    ConnectSpec     `json:"spec"`
}

var (
	connectClusterRE = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/connectClusters/([^/]+)$`)
	connectorRE      = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/connectClusters/[^/]+)/connectors/([^/]+)$`)
	secretVersionRE  = regexp.MustCompile(`^projects/([^/]+)/secrets/([^/]+)/versions/([0-9]+)$`)
)

// connectState is the Connect side of Server.
type connectState struct {
	cmu        sync.Mutex // the workers' REST calls, one Connect cluster at a time
	connect    map[string]*connectClusterRecord
	connectors map[string]*connectorRecord
	watching   bool
}

// connectServer serves google.cloud.managedkafka.v1.ManagedKafkaConnect.
type connectServer struct {
	mkpb.UnimplementedManagedKafkaConnectServer
	s *Server
}

func (s *Server) initConnect() {
	s.connect = map[string]*connectClusterRecord{}
	s.connectors = map[string]*connectorRecord{}
}

// The connector classes Google documents, by kind.
const (
	classMirrorSource     = "org.apache.kafka.connect.mirror.MirrorSourceConnector"
	classMirrorCheckpoint = "org.apache.kafka.connect.mirror.MirrorCheckpointConnector"
	classMirrorHeartbeat  = "org.apache.kafka.connect.mirror.MirrorHeartbeatConnector"
	classPubSubSource     = "com.google.pubsub.kafka.source.CloudPubSubSourceConnector"
	classPubSubSink       = "com.google.pubsub.kafka.sink.CloudPubSubSinkConnector"
	classGCSSink          = "io.aiven.kafka.connect.gcs.GcsSinkConnector"
	classBigQuerySink     = "com.wepay.kafka.connect.bigquery.BigQuerySinkConnector"
	classPostgres         = "io.debezium.connector.postgresql.PostgresConnector"
)

// required are each class's required configurations, as Google's guides
// name them (create-*-connector, read 2026-12-02).
var required = map[string][]string{
	classMirrorSource:     {"source.cluster.alias", "target.cluster.alias", "source.cluster.bootstrap.servers", "target.cluster.bootstrap.servers"},
	classMirrorCheckpoint: {"source.cluster.alias", "target.cluster.alias", "source.cluster.bootstrap.servers", "target.cluster.bootstrap.servers", "groups"},
	classMirrorHeartbeat:  {"source.cluster.alias", "target.cluster.alias", "source.cluster.bootstrap.servers", "target.cluster.bootstrap.servers"},
	classPubSubSource:     {"cps.project", "cps.subscription", "kafka.topic"},
	classPubSubSink:       {"topics", "cps.topic", "cps.project"},
	classGCSSink:          {"topics", "gcs.bucket.name"},
	classBigQuerySink:     {"topics", "project", "defaultDataset"},
	classPostgres:         {}, // checkPostgres
}

// checkConnectorConfigs applies Google's documented rules to a
// connector's configurations.
// UNVERIFIED wording: Google publishes the required properties, not its
// errors (docs re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/connectors-overview).
func checkConnectorConfigs(c map[string]string) error {
	if err := checkGoogleHosts("connector.configs", c); err != nil {
		return err
	}
	class := c["connector.class"]
	switch class {
	case "":
		return apierror.InvalidArgument("connector.configs must set connector.class")
	case classPostgres:
		if err := checkPostgres(c); err != nil {
			return err
		}
	}
	req, ok := required[class]
	if !ok {
		return apierror.InvalidArgument("connector.class %q is not a connector Managed Kafka Connect runs: custom connector plugins cannot be uploaded", class)
	}
	for _, k := range req {
		if strings.TrimSpace(c[k]) == "" {
			return apierror.InvalidArgument("connector.configs must set %s for %s", k, class)
		}
	}
	if class == classMirrorSource && strings.TrimSpace(c["topics"]) == "" {
		return apierror.InvalidArgument("connector.configs must set topics for %s", class)
	}
	if class == classGCSSink && c["gcs.credentials.default"] != "true" {
		return apierror.InvalidArgument("connector.configs must set gcs.credentials.default to true for %s", class)
	}
	if v, ok := c["tasks.max"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 {
			return apierror.InvalidArgument("connector.configs tasks.max %q must be a positive integer", v)
		}
		if n > maxTasks {
			return apierror.InvalidArgument("connector.configs tasks.max is %d: a connector can have a maximum of %d tasks", n, maxTasks)
		}
	}
	return nil
}

func checkConnectCapacity(c *mkpb.CapacityConfig) error { return checkCapacity(c) }

// googleHostRE finds the Google host names in a configuration's value: a
// URL's, a host:port's or a bare one's (a key file's token_uri included).
var googleHostRE = regexp.MustCompile(`(?i)(?:^|[^a-z0-9.-])((?:[a-z0-9-]+\.)*(?:googleapis\.com|google\.com|googleusercontent\.com|google\.internal|goog|gcr\.io|pkg\.dev|appspot\.com|run\.app|cloudfunctions\.net))(?:$|[^a-z0-9.-])`)

// googleDomains are googleHostRE's domains, which name no host.
var googleDomains = map[string]bool{"googleapis.com": true, "google.com": true, "googleusercontent.com": true,
	"google.internal": true, "gcr.io": true, "pkg.dev": true, "appspot.com": true, "run.app": true, "cloudfunctions.net": true}

// managedKafkaHostRE is a Managed Kafka cluster's bootstrap or broker
// name (Domain), which the cluster's DNS answers with the instance's
// front (cmd/cloudburrow's managedKafkaDNSRule).
var managedKafkaHostRE = regexp.MustCompile(`(?i)^(?:[a-z0-9-]+\.)+managedkafka\.(?:[a-z0-9-]+\.)+cloud\.goog$`)

// checkGoogleHosts refuses a connector's or a Connect cluster's
// configuration that names a Google host the workers do not reach
// locally (#2680): a Kafka Connect plugin dials what its configuration
// names, and on a user's machine nothing stops it reaching Google. The
// names the workers resolve to the relay (RelayAnswers), which serves or
// refuses each, and Managed Kafka clusters' own names are allowed.
// CloudBurrow's refusal: Google's workers reach Google.
func checkGoogleHosts(field string, c map[string]string) error {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := c[k]
		for i := 0; i < len(v); {
			m := googleHostRE.FindStringSubmatchIndex(v[i:])
			if m == nil {
				break
			}
			host := strings.ToLower(v[i+m[2] : i+m[3]])
			// The match's trailing boundary may start the next one.
			i += m[3]
			if strings.HasPrefix(host, "com.") || strings.HasPrefix(host, "io.") || strings.HasPrefix(host, "org.") {
				// A Java class or package name (com.google.cloud...),
				// not a host.
				continue
			}
			if !strings.Contains(host, ".") || googleDomains[host] {
				// A domain, not a host: a key file's universe_domain.
				continue
			}
			if reachesLocally(host) || managedKafkaHostRE.MatchString(host) {
				continue
			}
			return apierror.InvalidArgument("%s %s names %s, a Google host CloudBurrow does not serve to Managed Kafka Connect: its workers reach only the instance's services, never Google", field, k, host)
		}
	}
	return nil
}

// checkConnectGcp checks a Connect cluster's networks and secrets.
func (s *Server) checkConnectGcp(ctx context.Context, region string, g *mkpb.ConnectGcpConfig) error {
	if g == nil || g.GetAccessConfig() == nil {
		return apierror.InvalidArgument("gcp_config.access_config is required")
	}
	ncs := g.GetAccessConfig().GetNetworkConfigs()
	if len(ncs) == 0 || len(ncs) > maxNetworks {
		return apierror.InvalidArgument("gcp_config.access_config.network_configs must have between 1 and %d networks, not %d", maxNetworks, len(ncs))
	}
	for i, nc := range ncs {
		m := subnetRE.FindStringSubmatch(nc.GetPrimarySubnet())
		if m == nil {
			return apierror.InvalidArgument("gcp_config.access_config.network_configs[%d].primary_subnet %q must be projects/{project}/regions/{region}/subnetworks/{subnet_id}", i, nc.GetPrimarySubnet())
		}
		if m[2] != region {
			return apierror.InvalidArgument("gcp_config.access_config.network_configs[%d].primary_subnet %q must be in the Connect cluster's region, %s", i, nc.GetPrimarySubnet(), region)
		}
		if s.opts.Subnets != nil {
			if _, err := s.opts.Subnets(ctx, nc.GetPrimarySubnet()); err != nil {
				return err
			}
		}
		if err := s.checkWorkerSubnet(i, nc.GetPrimarySubnet()); err != nil {
			return err
		}
	}
	if len(g.GetSecretPaths()) > 32 {
		return apierror.InvalidArgument("gcp_config.secret_paths takes up to 32 secret versions, not %d", len(g.GetSecretPaths()))
	}
	for _, p := range g.GetSecretPaths() {
		if !secretVersionRE.MatchString(p) {
			return apierror.InvalidArgument("gcp_config.secret_paths %q must be an exact version, projects/{project}/secrets/{secret}/versions/{version}: aliases are not supported", p)
		}
	}
	return nil
}

// readSecrets reads spec's secret versions, each to the file Google mounts
// it at, /var/secrets/PROJECT-SECRET-VERSION.
func (s *Server) readSecrets(ctx context.Context, paths []string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range paths {
		m := secretVersionRE.FindStringSubmatch(p)
		if m == nil {
			continue
		}
		if s.opts.Secrets == nil {
			return nil, apierror.FailedPrecondition("gcp_config.secret_paths needs Secret Manager, which this instance does not serve")
		}
		b, err := s.opts.Secrets(ctx, p)
		if err != nil {
			return nil, err
		}
		// A mounted file a connector reads (a key file's URLs, a
		// properties file) names no Google host the workers cannot reach
		// locally either (#2680).
		if err := checkGoogleHosts("gcp_config.secret_paths", map[string]string{p: string(b)}); err != nil {
			return nil, err
		}
		out[m[1]+"-"+m[2]+"-"+m[3]] = string(b)
	}
	return out, nil
}

func connectView(r *connectClusterRecord) *mkpb.ConnectCluster {
	return proto.Clone(r.C).(*mkpb.ConnectCluster)
}

// ListConnectClusters lists a location's Connect clusters.
func (c *connectServer) ListConnectClusters(_ context.Context, req *mkpb.ListConnectClustersRequest) (*mkpb.ListConnectClustersResponse, error) {
	s := c.s
	m := parentRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}", req.GetParent())
	}
	if req.GetPageSize() < 0 {
		return nil, apierror.InvalidArgument("page_size must not be negative")
	}
	s.mu.Lock()
	var out []*mkpb.ConnectCluster
	for name, r := range s.connect {
		cm := connectClusterRE.FindStringSubmatch(name)
		if cm[1] != m[1] || (m[2] != "-" && cm[2] != m[2]) {
			continue
		}
		out = append(out, connectView(r))
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	out, err := aipfilter.Apply(req.GetFilter(), out)
	if err != nil {
		return nil, err
	}
	page, next, err := aipfilter.Page("mk-connect:"+req.GetParent()+"|"+req.GetFilter()+"|"+req.GetOrderBy(), out, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &mkpb.ListConnectClustersResponse{ConnectClusters: page, NextPageToken: next}, nil
}

func (s *Server) connectLocked(name string) (*connectClusterRecord, error) {
	if connectClusterRE.FindStringSubmatch(name) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/connectClusters/{connect_cluster}", name)
	}
	r, ok := s.connect[name]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	return r, nil
}

// GetConnectCluster describes a Connect cluster.
func (c *connectServer) GetConnectCluster(_ context.Context, req *mkpb.GetConnectClusterRequest) (*mkpb.ConnectCluster, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	r, err := c.s.connectLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	return connectView(r), nil
}

// CreateConnectCluster creates a Connect cluster and runs its worker, in
// an operation that completes once it serves.
func (c *connectServer) CreateConnectCluster(ctx context.Context, req *mkpb.CreateConnectClusterRequest) (*longrunningpb.Operation, error) {
	s := c.s
	m := parentRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}", req.GetParent())
	}
	if !validLocation(m[2]) {
		return nil, apierror.InvalidArgument("location %q is not a region Managed Service for Apache Kafka runs in", m[2])
	}
	id := req.GetConnectClusterId()
	if len(id) < 1 || len(id) > 63 || !clusterIDRE.MatchString(id) {
		return nil, apierror.InvalidArgument("connect_cluster_id %q must be 1-63 characters long and match the regular expression [a-z]([-a-z0-9]*[a-z0-9])?", id)
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	in := req.GetConnectCluster()
	if in == nil {
		return nil, apierror.InvalidArgument("connect_cluster is required")
	}
	if err := checkConnectCapacity(in.GetCapacityConfig()); err != nil {
		return nil, err
	}
	if err := checkLabels(in.GetLabels()); err != nil {
		return nil, err
	}
	if err := s.checkConnectGcp(ctx, m[2], in.GetGcpConfig()); err != nil {
		return nil, err
	}
	if in.GetKafkaCluster() == "" {
		return nil, apierror.InvalidArgument("connect_cluster.kafka_cluster is required")
	}
	if err := checkGoogleHosts("connect_cluster.config", in.GetConfig()); err != nil {
		return nil, err
	}
	if err := s.checkWorkerVPC(ctx, in); err != nil {
		return nil, err
	}
	if s.opts.ConnectProvisioner == nil {
		return nil, apierror.Unimplemented("CreateConnectCluster needs the instance's Kubernetes cluster, which this instance does not run")
	}
	name := req.GetParent() + "/connectClusters/" + id
	now := s.now()
	cl := proto.Clone(in).(*mkpb.ConnectCluster)
	cl.Name = name
	cl.CreateTime = timestamppb.New(now)
	cl.UpdateTime = timestamppb.New(now)
	cl.State = mkpb.ConnectCluster_CREATING

	s.mu.Lock()
	defer s.mu.Unlock()
	kr, ok := s.clusters[in.GetKafkaCluster()]
	if !ok {
		// UNVERIFIED code: Google documents the field, not this error.
		// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-connect-cluster.
		return nil, apierror.NotFound("Resource '%s' was not found", in.GetKafkaCluster())
	}
	if _, exists := s.connect[name]; exists {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	spec := ConnectSpec{ConnectCluster: name, Server: ConnectServerName(name), Kafka: kr.Spec, GroupID: id,
		TopicSuffix: m[1] + "-" + m[2] + "-" + id + "-" + newUUID(), Workers: ConnectWorkers,
		Config: in.GetConfig(), SecretPaths: in.GetGcpConfig().GetSecretPaths(),
		VCPUMillis: in.GetCapacityConfig().GetVcpuCount() * 1000, MemoryBytes: in.GetCapacityConfig().GetMemoryBytes()}
	r := &connectClusterRecord{C: cl, Spec: spec}
	s.connect[name] = r
	if err := s.saveLocked(); err != nil {
		delete(s.connect, name)
		return nil, apierror.Internal(err, "keep the Connect cluster")
	}
	return s.startOpLocked(req.GetParent(), name, "create", func(ctx context.Context) (any, error) {
		return s.provisionConnect(ctx, spec)
	}, func(res any, err error) proto.Message {
		r, ok := s.connect[name]
		if !ok {
			s.removeWorkersLater(spec) // reset meanwhile
			return nil
		}
		if err != nil {
			delete(s.connect, name)
			_ = s.saveLocked()
			go func() { _ = s.opts.ConnectProvisioner.RemoveConnect(context.Background(), spec) }()
			return nil
		}
		r.restAddr, r.startErr = res.(string), ""
		r.C.State = mkpb.ConnectCluster_ACTIVE
		r.C.UpdateTime = timestamppb.New(s.now())
		s.watchConnectorsLocked()
		return connectView(r)
	}), nil
}

// provisionConnect reads the secrets and runs the worker; the primary
// cluster's brokers must serve.
func (s *Server) provisionConnect(ctx context.Context, spec ConnectSpec) (string, error) {
	secrets, err := s.readSecrets(ctx, spec.SecretPaths)
	if err != nil {
		return "", err
	}
	spec.Secrets = secrets
	addr, err := s.opts.ConnectProvisioner.ProvisionConnect(ctx, spec)
	if err != nil {
		return "", apierror.Internal(err, "start the Connect cluster's workers: %v", err)
	}
	return addr, nil
}

// connectUpdatable are UpdateConnectCluster's mask paths, snake_case.
var connectUpdatable = map[string]bool{
	"labels": true, "capacity_config": true, "capacity_config.vcpu_count": true, "capacity_config.memory_bytes": true,
	"config": true, "gcp_config": true, "gcp_config.access_config": true, "gcp_config.access_config.network_configs": true,
	"gcp_config.secret_paths": true,
}

// UpdateConnectCluster changes a Connect cluster's labels, capacity,
// worker configurations, networks and secrets, in an operation; the
// worker restarts to take a new size, configuration or secret, as
// Google's do.
func (c *connectServer) UpdateConnectCluster(ctx context.Context, req *mkpb.UpdateConnectClusterRequest) (*longrunningpb.Operation, error) {
	s := c.s
	in := req.GetConnectCluster()
	if in == nil {
		return nil, apierror.InvalidArgument("connect_cluster is required")
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	s.mu.Lock()
	r, err := s.connectLocked(in.GetName())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := s.busyLocked(in.GetName()); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	next := proto.Clone(r.C).(*mkpb.ConnectCluster)
	s.mu.Unlock()
	for _, raw := range paths {
		p := snake(raw)
		switch {
		case p == "*":
			if in.GetKafkaCluster() != "" && in.GetKafkaCluster() != next.GetKafkaCluster() {
				return nil, apierror.InvalidArgument("kafka_cluster is immutable")
			}
			next.Labels, next.CapacityConfig, next.Config = in.GetLabels(), in.GetCapacityConfig(), in.GetConfig()
			next.PlatformConfig = in.GetPlatformConfig()
		case p == "kafka_cluster":
			return nil, apierror.InvalidArgument("kafka_cluster is immutable")
		case !connectUpdatable[p]:
			return nil, apierror.InvalidArgument("update_mask path %q cannot be updated", raw)
		case p == "labels":
			next.Labels = in.GetLabels()
		case p == "config":
			next.Config = in.GetConfig()
		case p == "capacity_config":
			next.CapacityConfig = in.GetCapacityConfig()
		case p == "capacity_config.vcpu_count":
			next.CapacityConfig = proto.Clone(next.GetCapacityConfig()).(*mkpb.CapacityConfig)
			next.CapacityConfig.VcpuCount = in.GetCapacityConfig().GetVcpuCount()
		case p == "capacity_config.memory_bytes":
			next.CapacityConfig = proto.Clone(next.GetCapacityConfig()).(*mkpb.CapacityConfig)
			next.CapacityConfig.MemoryBytes = in.GetCapacityConfig().GetMemoryBytes()
		case p == "gcp_config.secret_paths":
			g := proto.Clone(next.GetGcpConfig()).(*mkpb.ConnectGcpConfig)
			g.SecretPaths = in.GetGcpConfig().GetSecretPaths()
			next.PlatformConfig = &mkpb.ConnectCluster_GcpConfig{GcpConfig: g}
		case strings.HasPrefix(p, "gcp_config"):
			g := proto.Clone(next.GetGcpConfig()).(*mkpb.ConnectGcpConfig)
			if p == "gcp_config" {
				g = in.GetGcpConfig()
			} else {
				g.AccessConfig = in.GetGcpConfig().GetAccessConfig()
			}
			next.PlatformConfig = &mkpb.ConnectCluster_GcpConfig{GcpConfig: g}
		}
	}
	if err := checkConnectCapacity(next.GetCapacityConfig()); err != nil {
		return nil, err
	}
	if err := checkLabels(next.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkGoogleHosts("connect_cluster.config", next.GetConfig()); err != nil {
		return nil, err
	}
	m := connectClusterRE.FindStringSubmatch(next.GetName())
	if err := s.checkConnectGcp(ctx, m[2], next.GetGcpConfig()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err = s.connectLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	if err := s.busyLocked(in.GetName()); err != nil {
		return nil, err
	}
	spec := r.Spec
	spec.Config = next.GetConfig()
	spec.SecretPaths = next.GetGcpConfig().GetSecretPaths()
	spec.VCPUMillis = next.GetCapacityConfig().GetVcpuCount() * 1000
	spec.MemoryBytes = next.GetCapacityConfig().GetMemoryBytes()
	restart := fmt.Sprint(spec.Config, spec.SecretPaths, spec.VCPUMillis, spec.MemoryBytes) !=
		fmt.Sprint(r.Spec.Config, r.Spec.SecretPaths, r.Spec.VCPUMillis, r.Spec.MemoryBytes)
	name := r.C.GetName()
	return s.startOpLocked("projects/"+m[1]+"/locations/"+m[2], name, "update", func(ctx context.Context) (any, error) {
		if !restart {
			return "", nil
		}
		return s.provisionConnect(ctx, spec)
	}, func(res any, err error) proto.Message {
		r, ok := s.connect[name]
		if !ok {
			if restart {
				s.removeWorkersLater(spec) // reset meanwhile
			}
			return nil
		}
		if err != nil {
			return nil
		}
		if a, _ := res.(string); a != "" {
			r.restAddr = a
		}
		next.UpdateTime = timestamppb.New(s.now())
		next.State = mkpb.ConnectCluster_ACTIVE
		r.C, r.Spec = next, spec
		_ = s.saveLocked()
		return connectView(r)
	}), nil
}

// DeleteConnectCluster deletes a Connect cluster, its connectors and its
// worker, in an operation.
func (c *connectServer) DeleteConnectCluster(_ context.Context, req *mkpb.DeleteConnectClusterRequest) (*longrunningpb.Operation, error) {
	s := c.s
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.connectLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	if err := s.busyLocked(req.GetName()); err != nil {
		return nil, err
	}
	r.C.State = mkpb.ConnectCluster_DELETING
	name, spec := req.GetName(), r.Spec
	r.restAddr = ""
	m := connectClusterRE.FindStringSubmatch(name)
	return s.startOpLocked("projects/"+m[1]+"/locations/"+m[2], name, "delete", func(ctx context.Context) (any, error) {
		return nil, s.removeConnect(ctx, spec)
	}, func(_ any, err error) proto.Message {
		if err != nil {
			if r, ok := s.connect[name]; ok {
				r.C.State = mkpb.ConnectCluster_ACTIVE
			}
			return nil
		}
		s.dropConnectLocked(name)
		return &emptypb.Empty{}
	}), nil
}

// removeConnect stops spec's worker and deletes its internal topics.
func (s *Server) removeConnect(ctx context.Context, spec ConnectSpec) error {
	if err := s.opts.ConnectProvisioner.RemoveConnect(ctx, spec); err != nil {
		return apierror.Internal(err, "remove the Connect cluster's workers: %v", err)
	}
	if a, err := s.adminOf(spec.Kafka.Cluster); err == nil {
		for _, kind := range []string{"configs", "offsets", "status"} {
			_, _ = a.adm.DeleteTopic(ctx, spec.Topic(kind))
		}
	}
	return nil
}

func (s *Server) dropConnectLocked(name string) {
	delete(s.connect, name)
	for n := range s.connectors {
		if strings.HasPrefix(n, name+"/connectors/") {
			delete(s.connectors, n)
		}
	}
	_ = s.saveLocked()
}

// connectRebalanceWait bounds how long connectREST waits through a
// rebalance of the workers. A var for the tests.
var connectRebalanceWait = 60 * time.Second

// rebalancing is whether a Connect REST answer is the workers' "come back
// in a moment": while the group rebalances, or a worker has not yet read a
// configuration change, Kafka Connect answers 409 Conflict with "Cannot
// complete request momentarily due to stale configuration (typically
// caused by a concurrent config change)", "... due to no known leader URL,
// likely because a rebalance was underway" or "Cannot complete request
// because of a conflicting operation (e.g. worker rebalance)". Its other
// 409, "Connector X already exists", is no such thing.
func rebalancing(b []byte, code int) bool {
	m := strings.ToLower(restErr(b, code))
	// A worker that is not the leader forwards a write to the leader's
	// URL; while a rebalance moves the leadership that URL can refuse the
	// connection, and Kafka Connect answers 500 "IO Error trying to forward
	// REST request" (#2680's run): a moment's wait as well.
	if code == http.StatusInternalServerError && strings.Contains(m, "trying to forward rest request") {
		return true
	}
	if code != http.StatusConflict {
		return false
	}
	return strings.Contains(m, "momentarily") || strings.Contains(m, "rebalanc") || strings.Contains(m, "conflicting operation")
}

// connectREST calls a Connect cluster's workers' REST API. It waits
// through the workers' rebalances (rebalancing), trying the call again
// for up to connectRebalanceWait, as Google's service does not hand its
// workers' momentary 409 to the caller; a rebalance that outlasts that is
// UNAVAILABLE, a retryable code, never an internal error. Main's run
// 47571039571 had RestartConnector fail with a 500 carrying the workers'
// "stale configuration" 409 right after a connector update.
func (s *Server) connectREST(ctx context.Context, cluster, method, path string, body any) ([]byte, int, error) {
	deadline := time.Now().Add(connectRebalanceWait)
	wait := 250 * time.Millisecond
	for {
		b, code, err := s.connectRESTOnce(ctx, cluster, method, path, body)
		if err != nil || !rebalancing(b, code) {
			return b, code, err
		}
		if time.Now().Add(wait).After(deadline) {
			return nil, 0, &apierror.Error{Code: codes.Unavailable,
				Message: "the Connect cluster's workers are rebalancing; retry shortly: " + restErr(b, code)}
		}
		select {
		case <-ctx.Done():
			return nil, 0, &apierror.Error{Code: codes.Unavailable,
				Message: "the Connect cluster's workers are rebalancing; retry shortly: " + restErr(b, code), Cause: ctx.Err()}
		case <-time.After(wait):
		}
		if wait < 4*time.Second {
			wait *= 2
		}
	}
}

// connectRESTOnce is one call of connectREST.
func (s *Server) connectRESTOnce(ctx context.Context, cluster, method, path string, body any) ([]byte, int, error) {
	s.mu.Lock()
	r, err := s.connectLocked(cluster)
	if err != nil {
		s.mu.Unlock()
		return nil, 0, err
	}
	addr, state, startErr := r.restAddr, r.C.GetState(), r.startErr
	s.mu.Unlock()
	if state != mkpb.ConnectCluster_ACTIVE {
		// UNVERIFIED wording. Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-connect-cluster.
		return nil, 0, apierror.FailedPrecondition("Connect cluster %s is %s, not ACTIVE", cluster, state)
	}
	if addr == "" {
		msg := "the Connect cluster's workers are starting; retry shortly"
		if startErr != "" {
			msg = "the Connect cluster's workers did not start: " + startErr
		}
		return nil, 0, &apierror.Error{Code: codes.Unavailable, Message: msg}
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, rd)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: 90 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, &apierror.Error{Code: codes.Unavailable, Message: "the Connect cluster's workers did not answer: " + err.Error(), Cause: err}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return b, resp.StatusCode, nil
}

// restError is a Connect REST error answer as the API's error, its code
// the one Google's service gives for the same condition rather than an
// internal error for every answer: a request the workers refuse is
// INVALID_ARGUMENT, a conflict left after connectREST's wait ABORTED (the
// code for a concurrent change, to retry), workers that cannot serve it
// now UNAVAILABLE, a timeout DEADLINE_EXCEEDED.
func restError(b []byte, code int, format string, a ...any) error {
	msg := fmt.Sprintf(format, a...) + ": " + restErr(b, code)
	switch code {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return apierror.InvalidArgument("%s", msg)
	case http.StatusConflict:
		return &apierror.Error{Code: codes.Aborted, Message: msg, Reason: "aborted"}
	case http.StatusServiceUnavailable, http.StatusBadGateway:
		return &apierror.Error{Code: codes.Unavailable, Message: msg}
	case http.StatusGatewayTimeout, http.StatusRequestTimeout:
		return &apierror.Error{Code: codes.DeadlineExceeded, Message: msg}
	}
	return apierror.Internal(errors.New(restErr(b, code)), "%s", msg)
}

// restErr is a Connect REST error's message.
func restErr(b []byte, code int) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &e) == nil && e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("HTTP %d: %s", code, strings.TrimSpace(string(b)))
}

func splitConnector(name string) (cluster, id string, err error) {
	m := connectorRE.FindStringSubmatch(name)
	if m == nil || connectClusterRE.FindStringSubmatch(m[1]) == nil {
		return "", "", apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/connectClusters/{connect_cluster}/connectors/{connector}", name)
	}
	return m[1], m[2], nil
}

// workerConfigs are the configurations handed to the workers: the
// connector's, with a MirrorMaker 2 connector's Managed Service for Apache
// Kafka clusters reached as Google reaches them ("automatically configured
// to use OAuthBearer authentication", create-mirrormaker-connector): here,
// at their brokers' internal listeners, signed in as their service agent.
func (s *Server) workerConfigs(connectCluster, id string, in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		out[k] = v
	}
	out["name"] = id
	s.postgresWorkerConfigs(connectCluster, out)
	for _, side := range []string{"source", "target"} {
		key := side + ".cluster.bootstrap.servers"
		spec, ok := s.clusterOfBootstrap(out[key])
		if !ok {
			continue
		}
		out[key] = internalBootstrap(spec)
		out[side+".cluster.security.protocol"] = "SASL_PLAINTEXT"
		out[side+".cluster.sasl.mechanism"] = "SCRAM-SHA-512"
		out[side+".cluster.sasl.jaas.config"] = "org.apache.kafka.common.security.scram.ScramLoginModule required username=" +
			fmt.Sprintf("%q", spec.Agent) + " password=" + fmt.Sprintf("%q", spec.AgentSecret) + ";"
	}
	return out
}

// clusterOfBootstrap is the cluster whose bootstrap address (or a broker's)
// a bootstrap.servers list names.
func (s *Server) clusterOfBootstrap(servers string) (Spec, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, srv := range strings.Split(servers, ",") {
		host := strings.TrimSpace(srv)
		if h, _, ok := strings.Cut(host, ":"); ok {
			host = h
		}
		host = strings.ToLower(host)
		for _, r := range s.clusters {
			if host == "bootstrap."+r.Spec.Domain || strings.HasSuffix(host, "."+r.Spec.Domain) {
				return r.Spec, true
			}
		}
	}
	return Spec{}, false
}

// InternalNamespace is the namespace the brokers' Services are in, which
// a Connect worker reaches them at; the provisioner sets it.
var InternalNamespace = "cloudburrow"

// internalBootstrap is a cluster's brokers' INTERNAL listeners.
func internalBootstrap(spec Spec) string {
	var out []string
	for i := 0; i < spec.Count(); i++ {
		out = append(out, fmt.Sprintf("%s.%s.svc.cluster.local:%d", spec.BrokerName(i), InternalNamespace, components.KafkaInternalPort))
	}
	return strings.Join(out, ",")
}

// connectorStatus is the workers' status of a connector.
type connectorStatus struct {
	Connector struct {
		State string `json:"state"`
		Trace string `json:"trace"`
	} `json:"connector"`
	Tasks []struct {
		ID    int    `json:"id"`
		State string `json:"state"`
		Trace string `json:"trace"`
	} `json:"tasks"`
}

func (s *Server) status(ctx context.Context, cluster, id string) (*connectorStatus, error) {
	b, code, err := s.connectREST(ctx, cluster, http.MethodGet, "/connectors/"+url.PathEscape(id)+"/status", nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if code/100 != 2 {
		return nil, restError(b, code, "the connector's status")
	}
	var st connectorStatus
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, apierror.Internal(err, "the connector's status")
	}
	return &st, nil
}

// connectorView is a connector with the workers' state.
func (s *Server) connectorView(ctx context.Context, name string) (*mkpb.Connector, error) {
	cluster, id, err := splitConnector(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	rec, ok := s.connectors[name]
	var c *mkpb.Connector
	if ok {
		c = proto.Clone(rec.C).(*mkpb.Connector)
	}
	s.mu.Unlock()
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	c.State = mkpb.Connector_UNASSIGNED
	if st, err := s.status(ctx, cluster, id); err == nil && st != nil {
		if v, ok := mkpb.Connector_State_value[st.Connector.State]; ok {
			c.State = mkpb.Connector_State(v)
		}
	}
	return c, nil
}

// ListConnectors lists a Connect cluster's connectors.
func (c *connectServer) ListConnectors(ctx context.Context, req *mkpb.ListConnectorsRequest) (*mkpb.ListConnectorsResponse, error) {
	s := c.s
	if req.GetPageSize() < 0 {
		return nil, apierror.InvalidArgument("page_size must not be negative")
	}
	s.mu.Lock()
	if _, err := s.connectLocked(req.GetParent()); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var names []string
	for n := range s.connectors {
		if strings.HasPrefix(n, req.GetParent()+"/connectors/") {
			names = append(names, n)
		}
	}
	s.mu.Unlock()
	sort.Strings(names)
	page, next, err := aipfilter.Page("mk-connectors:"+req.GetParent(), names, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	out := &mkpb.ListConnectorsResponse{NextPageToken: next}
	for _, n := range page {
		v, err := s.connectorView(ctx, n)
		if err != nil {
			continue
		}
		out.Connectors = append(out.Connectors, v)
	}
	return out, nil
}

// GetConnector describes a connector and its state.
func (c *connectServer) GetConnector(ctx context.Context, req *mkpb.GetConnectorRequest) (*mkpb.Connector, error) {
	if _, _, err := splitConnector(req.GetName()); err != nil {
		return nil, err
	}
	return c.s.connectorView(ctx, req.GetName())
}

func checkRetryPolicy(c *mkpb.Connector) error {
	p := c.GetTaskRestartPolicy()
	if p == nil {
		return nil
	}
	lo, hi := p.GetMinimumBackoff().AsDuration(), p.GetMaximumBackoff().AsDuration()
	if p.GetMinimumBackoff() != nil && lo < 0 || p.GetMaximumBackoff() != nil && hi < 0 ||
		p.GetMinimumBackoff() != nil && p.GetMaximumBackoff() != nil && hi < lo {
		return apierror.InvalidArgument("task_restart_policy: maximum_backoff must not be less than minimum_backoff, and neither negative")
	}
	return nil
}

// putConnector hands a connector's configurations to the workers.
func (s *Server) putConnector(ctx context.Context, cluster, id string, configs map[string]string) error {
	b, code, err := s.connectREST(ctx, cluster, http.MethodPut, "/connectors/"+url.PathEscape(id)+"/config", s.workerConfigs(cluster, id, configs))
	if err != nil {
		return err
	}
	switch {
	case code/100 == 2:
		return nil
	case code == http.StatusBadRequest:
		return apierror.InvalidArgument("connector %s: %s", id, restErr(b, code))
	case code == http.StatusConflict:
		return &apierror.Error{Code: codes.Unavailable, Message: "the Connect cluster's workers are rebalancing; retry shortly: " + restErr(b, code)}
	}
	return apierror.Internal(errors.New(restErr(b, code)), "connector %s: %s", id, restErr(b, code))
}

// CreateConnector creates a connector on the workers.
func (c *connectServer) CreateConnector(ctx context.Context, req *mkpb.CreateConnectorRequest) (*mkpb.Connector, error) {
	s := c.s
	id := req.GetConnectorId()
	if len(id) < 1 || len(id) > 63 || !clusterIDRE.MatchString(id) {
		return nil, apierror.InvalidArgument("connector_id %q must be 1-63 characters long and match the regular expression [a-z]([-a-z0-9]*[a-z0-9])?", id)
	}
	in := req.GetConnector()
	if in == nil {
		return nil, apierror.InvalidArgument("connector is required")
	}
	if err := checkConnectorConfigs(in.GetConfigs()); err != nil {
		return nil, err
	}
	if err := checkRetryPolicy(in); err != nil {
		return nil, err
	}
	name := req.GetParent() + "/connectors/" + id
	s.mu.Lock()
	cr, err := s.connectLocked(req.GetParent())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if cr.C.GetState() == connectDetached {
		s.mu.Unlock()
		// UNVERIFIED code and wording (troubleshoot-kafka-connect,
		// re-read 2026-12-02, names the state, not the error).
		return nil, apierror.FailedPrecondition("Connect cluster %s is DETACHED: its Kafka cluster was deleted, and it is permanently stopped", req.GetParent())
	}
	if _, exists := s.connectors[name]; exists {
		s.mu.Unlock()
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	count := 0
	for n := range s.connectors {
		if strings.HasPrefix(n, req.GetParent()+"/connectors/") {
			count++
		}
	}
	s.mu.Unlock()
	if count >= maxConnectors {
		// UNVERIFIED code and wording: Google documents the limit only
		// (troubleshoot-kafka-connect, re-read 2026-12-02).
		return nil, &apierror.Error{Code: codes.ResourceExhausted, Message: fmt.Sprintf("Connect cluster %s has %d connectors: a Connect Cluster can have a maximum of %d connectors", req.GetParent(), count, maxConnectors)}
	}
	if err := s.putConnector(ctx, req.GetParent(), id, in.GetConfigs()); err != nil {
		return nil, err
	}
	rec := &connectorRecord{C: &mkpb.Connector{Name: name, Configs: in.GetConfigs(), RestartPolicy: in.GetRestartPolicy()}}
	s.mu.Lock()
	s.connectors[name] = rec
	_ = s.saveLocked()
	s.mu.Unlock()
	// The workers start a connector within moments; answer its state once
	// they report one.
	deadline := time.Now().Add(15 * time.Second)
	for {
		v, err := s.connectorView(ctx, name)
		if err != nil || v.GetState() != mkpb.Connector_UNASSIGNED || time.Now().After(deadline) {
			return v, err
		}
		select {
		case <-ctx.Done():
			return v, nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// UpdateConnector replaces a connector's configurations (update_mask
// "configs", or configs["KEY"] each) and its task restart policy.
func (c *connectServer) UpdateConnector(ctx context.Context, req *mkpb.UpdateConnectorRequest) (*mkpb.Connector, error) {
	s := c.s
	in := req.GetConnector()
	if in == nil {
		return nil, apierror.InvalidArgument("connector is required")
	}
	cluster, id, err := splitConnector(in.GetName())
	if err != nil {
		return nil, err
	}
	paths := req.GetUpdateMask().GetPaths()
	if raw := queryMask(ctx); raw != nil {
		paths = raw
	}
	if len(paths) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	s.mu.Lock()
	rec, ok := s.connectors[in.GetName()]
	if !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Resource '%s' was not found", in.GetName())
	}
	next := proto.Clone(rec.C).(*mkpb.Connector)
	s.mu.Unlock()
	configs := map[string]string{}
	for k, v := range next.GetConfigs() {
		configs[k] = v
	}
	for _, p := range paths {
		switch sp := snake(p); {
		case sp == "*":
			configs = in.GetConfigs()
			next.RestartPolicy = in.GetRestartPolicy()
		case sp == "configs":
			configs = in.GetConfigs()
		case strings.HasPrefix(sp, "task_restart_policy"):
			next.RestartPolicy = in.GetRestartPolicy()
		default:
			m := configKeyRE.FindStringSubmatch(p)
			if m == nil {
				return nil, apierror.InvalidArgument("update_mask path %q cannot be updated", p)
			}
			k := m[1] + m[2]
			if v, ok := in.GetConfigs()[k]; ok {
				configs[k] = v
			} else {
				delete(configs, k)
			}
		}
	}
	if configs["connector.class"] != rec.C.GetConfigs()["connector.class"] && configs["connector.class"] != "" {
		return nil, apierror.InvalidArgument("connector.class cannot be changed")
	}
	if err := checkConnectorConfigs(configs); err != nil {
		return nil, err
	}
	next.Configs = configs
	if err := checkRetryPolicy(next); err != nil {
		return nil, err
	}
	if err := s.putConnector(ctx, cluster, id, configs); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if r, ok := s.connectors[in.GetName()]; ok {
		r.C = next
		r.retries, r.next = nil, nil
	}
	_ = s.saveLocked()
	s.mu.Unlock()
	return s.connectorView(ctx, in.GetName())
}

// DeleteConnector deletes a connector from the workers.
func (c *connectServer) DeleteConnector(ctx context.Context, req *mkpb.DeleteConnectorRequest) (*emptypb.Empty, error) {
	s := c.s
	cluster, id, err := splitConnector(req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	_, ok := s.connectors[req.GetName()]
	s.mu.Unlock()
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	b, code, err := s.connectREST(ctx, cluster, http.MethodDelete, "/connectors/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	if code/100 != 2 && code != http.StatusNotFound {
		return nil, restError(b, code, "delete connector %s", id)
	}
	s.mu.Lock()
	delete(s.connectors, req.GetName())
	_ = s.saveLocked()
	s.mu.Unlock()
	return &emptypb.Empty{}, nil
}

// connectorAction runs a pause, resume, stop or restart on the workers.
func (s *Server) connectorAction(ctx context.Context, name, method, verb string) error {
	cluster, id, err := splitConnector(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	rec, ok := s.connectors[name]
	if ok {
		rec.retries, rec.next = nil, nil
	}
	s.mu.Unlock()
	if !ok {
		return apierror.NotFound("Resource '%s' was not found", name)
	}
	b, code, err := s.connectREST(ctx, cluster, method, "/connectors/"+url.PathEscape(id)+"/"+verb, nil)
	if err != nil {
		return err
	}
	if code/100 != 2 {
		if code == http.StatusNotFound {
			// The workers lost it (a worker restarted without its
			// configurations topic): hand it to them again.
			s.mu.Lock()
			cfg := map[string]string{}
			if r, ok := s.connectors[name]; ok {
				cfg = r.C.GetConfigs()
			}
			s.mu.Unlock()
			if err := s.putConnector(ctx, cluster, id, cfg); err != nil {
				return err
			}
			return s.connectorAction(ctx, name, method, verb)
		}
		return restError(b, code, "%s connector %s", strings.SplitN(verb, "?", 2)[0], id)
	}
	return nil
}

// PauseConnector pauses a connector: "its state is preserved ... Message
// processing is halted until the connector is resumed."
func (c *connectServer) PauseConnector(ctx context.Context, req *mkpb.PauseConnectorRequest) (*mkpb.PauseConnectorResponse, error) {
	if err := c.s.connectorAction(ctx, req.GetName(), http.MethodPut, "pause"); err != nil {
		return nil, err
	}
	return &mkpb.PauseConnectorResponse{}, nil
}

// ResumeConnector resumes a paused connector.
func (c *connectServer) ResumeConnector(ctx context.Context, req *mkpb.ResumeConnectorRequest) (*mkpb.ResumeConnectorResponse, error) {
	if err := c.s.connectorAction(ctx, req.GetName(), http.MethodPut, "resume"); err != nil {
		return nil, err
	}
	return &mkpb.ResumeConnectorResponse{}, nil
}

// StopConnector stops a connector's tasks, keeping its state.
func (c *connectServer) StopConnector(ctx context.Context, req *mkpb.StopConnectorRequest) (*mkpb.StopConnectorResponse, error) {
	if err := c.s.connectorAction(ctx, req.GetName(), http.MethodPut, "stop"); err != nil {
		return nil, err
	}
	return &mkpb.StopConnectorResponse{}, nil
}

// RestartConnector "completely stops and then restarts its tasks"; a
// stopped connector is resumed first, as Google's guide restarts one.
func (c *connectServer) RestartConnector(ctx context.Context, req *mkpb.RestartConnectorRequest) (*mkpb.RestartConnectorResponse, error) {
	s := c.s
	cluster, id, err := splitConnector(req.GetName())
	if err != nil {
		return nil, err
	}
	if st, err := s.status(ctx, cluster, id); err == nil && st != nil && st.Connector.State == "STOPPED" {
		if err := s.connectorAction(ctx, req.GetName(), http.MethodPut, "resume"); err != nil {
			return nil, err
		}
	}
	if err := s.connectorAction(ctx, req.GetName(), http.MethodPost, "restart?includeTasks=true&onlyFailed=false"); err != nil {
		return nil, err
	}
	return &mkpb.RestartConnectorResponse{}, nil
}

// watchConnectorsLocked starts the task restart policy's watcher once.
func (s *Server) watchConnectorsLocked() {
	if s.watching {
		return
	}
	s.watching = true
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.bg.Done():
				return
			case <-t.C:
				s.restartFailedTasks(s.bg)
			}
		}
	}()
}

// Google's documented default task restart policy (connectors.Connector,
// TaskRetryPolicy, read 2026-12-02): "a minimumBackoff of 60 seconds, and
// a maximumBackoff of 12 hours".
const (
	defaultMinBackoff = 60 * time.Second
	defaultMaxBackoff = 12 * time.Hour
)

// restartFailedTasks restarts each failed task of a connector with a task
// restart policy, after its backoff, doubling from the minimum to the
// maximum: the policy "is implemented on a best-effort basis".
func (s *Server) restartFailedTasks(ctx context.Context) {
	s.mu.Lock()
	type item struct {
		name, cluster, id string
		policy            *mkpb.TaskRetryPolicy
	}
	var items []item
	for n, r := range s.connectors {
		p := r.C.GetTaskRestartPolicy()
		if p == nil || taskRetryDisabled(p) {
			continue
		}
		cluster, id, err := splitConnector(n)
		if err != nil {
			continue
		}
		items = append(items, item{n, cluster, id, p})
	}
	s.mu.Unlock()
	for _, it := range items {
		st, err := s.status(ctx, it.cluster, it.id)
		if err != nil || st == nil {
			continue
		}
		lo, hi := defaultMinBackoff, defaultMaxBackoff
		if it.policy.GetMinimumBackoff() != nil {
			lo = it.policy.GetMinimumBackoff().AsDuration()
		}
		if it.policy.GetMaximumBackoff() != nil {
			hi = it.policy.GetMaximumBackoff().AsDuration()
		}
		for _, task := range st.Tasks {
			s.mu.Lock()
			r, ok := s.connectors[it.name]
			if !ok {
				s.mu.Unlock()
				break
			}
			if r.retries == nil {
				r.retries, r.next = map[int]int{}, map[int]time.Time{}
			}
			if task.State != "FAILED" {
				delete(r.retries, task.ID)
				delete(r.next, task.ID)
				s.mu.Unlock()
				continue
			}
			when, planned := r.next[task.ID]
			if !planned {
				d := lo << r.retries[task.ID]
				if d > hi || d <= 0 {
					d = hi
				}
				r.next[task.ID] = time.Now().Add(d)
				s.mu.Unlock()
				continue
			}
			if time.Now().Before(when) {
				s.mu.Unlock()
				continue
			}
			r.retries[task.ID]++
			delete(r.next, task.ID)
			s.mu.Unlock()
			_, _, _ = s.connectREST(ctx, it.cluster, http.MethodPost, fmt.Sprintf("/connectors/%s/tasks/%d/restart", url.PathEscape(it.id), task.ID), nil)
		}
	}
}

// ConnectServers are every kept Connect cluster's worker server names.
func (s *Server) ConnectServers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.connect {
		for i := 0; i < r.Spec.Count(); i++ {
			out = append(out, r.Spec.WorkerName(i))
		}
	}
	sort.Strings(out)
	return out
}

// ConnectInfo is what the console reads of a Connect cluster beside the
// proto: whether its workers serve.
func (s *Server) ConnectInfo(name string) (serving bool, startErr string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.connect[name]
	if !ok {
		return false, "", false
	}
	return r.restAddr != "", r.startErr, true
}

func (s *Server) loadConnect(k kept) error {
	for _, kc := range k.ConnectClusters {
		c := &mkpb.ConnectCluster{}
		if err := protojson.Unmarshal(kc.Cluster, c); err != nil {
			return fmt.Errorf("%s: %w", s.opts.State, err)
		}
		s.connect[c.GetName()] = &connectClusterRecord{C: c, Spec: kc.Spec}
	}
	for _, raw := range k.Connectors {
		c := &mkpb.Connector{}
		if err := protojson.Unmarshal(raw, c); err != nil {
			return fmt.Errorf("%s: %w", s.opts.State, err)
		}
		s.connectors[c.GetName()] = &connectorRecord{C: c}
	}
	return nil
}

func (s *Server) saveConnectLocked(k *kept) error {
	names := make([]string, 0, len(s.connect))
	for n := range s.connect {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := s.connect[n]
		b, err := protojson.Marshal(r.C)
		if err != nil {
			return err
		}
		k.ConnectClusters = append(k.ConnectClusters, keptConnectCluster{Cluster: b, Spec: r.Spec})
	}
	names = names[:0]
	for n := range s.connectors {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		b, err := protojson.Marshal(s.connectors[n].C)
		if err != nil {
			return err
		}
		k.Connectors = append(k.Connectors, b)
	}
	return nil
}

// restoreConnectLocked runs every kept Connect cluster's worker again once
// its Kafka cluster serves, hands it its connectors if its configurations
// topic lost them, and finishes the operations a restart cut short.
func (s *Server) restoreConnectLocked() {
	if s.opts.ConnectProvisioner == nil {
		return
	}
	for name, r := range s.connect {
		if r.C.GetState() == connectDetached {
			continue // stopped for good
		}
		name, spec := name, r.Spec
		op := s.pendingOpLocked(name)
		verb := ""
		if op != nil {
			md := &mkpb.OperationMetadata{}
			_ = op.Op.GetMetadata().UnmarshalTo(md)
			verb = md.GetVerb()
		}
		s.work.Add(1)
		go func() {
			defer s.work.Done()
			if verb == "delete" {
				err := s.removeConnect(s.bg, spec)
				s.mu.Lock()
				defer s.mu.Unlock()
				if err != nil {
					s.completeLocked(op, nil, err)
					return
				}
				s.dropConnectLocked(name)
				s.completeLocked(op, &emptypb.Empty{}, nil)
				return
			}
			// The primary cluster's brokers first.
			for s.bg.Err() == nil {
				if _, err := s.adminOf(spec.Kafka.Cluster); err == nil {
					break
				}
				select {
				case <-s.bg.Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
			s.mu.Lock()
			if kr, ok := s.clusters[spec.Kafka.Cluster]; ok {
				spec.Kafka = kr.Spec
			}
			s.mu.Unlock()
			addr, err := s.provisionConnect(s.bg, spec)
			if s.bg.Err() != nil {
				return // stopping: still pending
			}
			s.mu.Lock()
			r, ok := s.connect[name]
			if !ok {
				s.removeWorkersLater(spec) // reset meanwhile
				s.mu.Unlock()
				return
			}
			if err != nil {
				r.startErr = err.Error()
				if verb == "create" {
					// A failed create keeps nothing, as CreateConnectCluster's.
					delete(s.connect, name)
					s.removeWorkersLater(spec)
					s.completeLocked(op, nil, err)
				} else if op != nil {
					s.completeLocked(op, nil, err)
				}
				s.mu.Unlock()
				return
			}
			r.restAddr, r.startErr, r.Spec = addr, "", spec
			r.C.State = mkpb.ConnectCluster_ACTIVE
			if op != nil {
				s.completeLocked(op, connectView(r), nil)
			} else {
				_ = s.saveLocked()
			}
			s.watchConnectorsLocked()
			var mine []string
			for n := range s.connectors {
				if strings.HasPrefix(n, name+"/connectors/") {
					mine = append(mine, n)
				}
			}
			s.mu.Unlock()
			for _, n := range mine {
				_, id, _ := splitConnector(n)
				if st, err := s.status(s.bg, name, id); err == nil && st == nil {
					s.mu.Lock()
					cfg := s.connectors[n].C.GetConfigs()
					s.mu.Unlock()
					_ = s.putConnector(s.bg, name, id, cfg)
				}
			}
		}()
	}
}

// Connect is the ManagedKafkaConnect service, for in-process callers (the
// console).
func (s *Server) Connect() mkpb.ManagedKafkaConnectServer { return &connectServer{s: s} }

// reservedWorkerRange is the range Google keeps for its own use, which a
// worker subnet must not be in (create-connect-cluster, read 2026-12-02:
// "The endpoint must not be in the 172.16.0.0/14 range").
var reservedWorkerRange = netip.MustParsePrefix("172.16.0.0/14")

// checkWorkerSubnet checks network_configs[i]'s worker subnet's primary
// range (#2358 round 5): "The subnet CIDR range must have a minimum size
// of /22 (1024 addresses)", outside reservedWorkerRange
// (create-connect-cluster). UNVERIFIED wording, re-read 2026-12-02: Google
// publishes the rules, not its errors:
// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-connect-cluster.
func (s *Server) checkWorkerSubnet(i int, subnet string) error {
	if s.opts.SubnetRange == nil {
		return nil
	}
	cidr, ok := s.opts.SubnetRange(subnet)
	if !ok {
		return nil
	}
	pfx, err := netip.ParsePrefix(cidr)
	if err != nil {
		return nil
	}
	if pfx.Bits() > 22 {
		return apierror.InvalidArgument("gcp_config.access_config.network_configs[%d].primary_subnet %s: the subnet's range %s is smaller than the minimum of /22 (1024 addresses)", i, subnet, cidr)
	}
	if pfx.Overlaps(reservedWorkerRange) {
		return apierror.InvalidArgument("gcp_config.access_config.network_configs[%d].primary_subnet %s: the subnet's range %s overlaps %s, which is reserved for internal use", i, subnet, cidr, reservedWorkerRange)
	}
	return nil
}

// checkWorkerVPC checks that each worker subnet is in the VPC network of
// one of the Kafka cluster's subnets (#2358 round 5): "The subnet must be
// in the same parent VPC as one of the primary Kafka cluster's connected
// subnets" (create-connect-cluster). UNVERIFIED wording, re-read 2026-12-02:
// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-connect-cluster.
func (s *Server) checkWorkerVPC(ctx context.Context, in *mkpb.ConnectCluster) error {
	if s.opts.Subnets == nil {
		return nil
	}
	s.mu.Lock()
	kr, ok := s.clusters[in.GetKafkaCluster()]
	var kafkaSubnets []string
	if ok {
		for _, nc := range kr.C.GetGcpConfig().GetAccessConfig().GetNetworkConfigs() {
			kafkaSubnets = append(kafkaSubnets, nc.GetSubnet())
		}
	}
	s.mu.Unlock()
	if !ok {
		return nil // NOT_FOUND below
	}
	nets := map[string]bool{}
	for _, sn := range kafkaSubnets {
		if n, err := s.opts.Subnets(ctx, sn); err == nil {
			nets[networkRel(n)] = true
		}
	}
	for i, nc := range in.GetGcpConfig().GetAccessConfig().GetNetworkConfigs() {
		n, err := s.opts.Subnets(ctx, nc.GetPrimarySubnet())
		if err != nil {
			return err
		}
		if !nets[networkRel(n)] {
			return apierror.InvalidArgument("gcp_config.access_config.network_configs[%d].primary_subnet %s must be in the same VPC network as one of the Kafka cluster %s's subnets", i, nc.GetPrimarySubnet(), in.GetKafkaCluster())
		}
	}
	return nil
}

// networkRel is a network's relative name (projects/P/global/networks/N)
// from its URL or relative name.
func networkRel(n string) string {
	if i := strings.Index(n, "projects/"); i >= 0 {
		return n[i:]
	}
	return n
}
