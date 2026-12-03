// Package managedkafka serves Google Cloud Managed Service for Apache Kafka
// (managedkafka.googleapis.com v1, #2358): clusters, their topics and their
// consumer groups, over real Apache Kafka brokers.
//
// Each cluster is three Apache Kafka brokers in KRaft mode (the official
// apache/kafka image, pinned by digest), one per zone of the cluster's
// region, as Google spreads a cluster's brokers over three zones. A
// Provisioner runs them; the API reads and changes topics and consumer
// groups on the brokers themselves, so a topic a client makes through the
// Kafka protocol is listed by ListTopics, as on Google.
//
// Clients reach a cluster as Google documents it
// (docs.cloud.google.com/managed-service-for-apache-kafka/docs/authentication-kafka,
// read 2026-12-02): at its bootstrap address,
// bootstrap.CLUSTER.REGION.managedkafka.PROJECT.cloud.goog:9092, over TLS
// only, authenticated with SASL OAUTHBEARER (Google's
// GcpLoginCallbackHandler token) or SASL PLAIN (a principal's email and an
// access token). Front, in front.go, is that listener.
//
// Customer-managed encryption keys are in cmek.go and mTLS in mtls.go
// (#2358 round 3).
package managedkafka

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// clusterUpdating is Cluster.State UPDATING, which the discovery document
// publishes (4) and the v1 proto does not yet (overlay.go).
const clusterUpdating = mkpb.Cluster_State(4)

// Brokers is how many brokers each cluster runs: one per zone of three,
// as Google places a cluster's brokers.
const Brokers = 3

// Capacity limits, from CapacityConfig's documentation and "Create a
// cluster" (read 2026-12-02): at least 3 vCPUs, at least 3 GiB, and
// between 1 GiB and 8 GiB of memory per vCPU.
const (
	MinVCPUs        = 3
	MinMemoryBytes  = 3 << 30
	minGiBPerVCPU   = 1
	maxGiBPerVCPU   = 8
	maxNetworks     = 10
	defaultPageSize = 100
)

// Spec is what a Provisioner runs for a cluster.
type Spec struct {
	// Cluster is the cluster's resource name.
	Cluster string
	// Server names the cluster's brokers: Server-0, Server-1, ...
	Server string
	// Domain is the cluster's DNS domain,
	// CLUSTER.REGION.managedkafka.PROJECT.cloud.goog: the bootstrap
	// address is bootstrap.Domain, broker N broker-N.Domain.
	Domain string
	// KafkaClusterID is the brokers' cluster.id (a base64 UUID), kept so
	// a restart forms the same cluster over the same data.
	KafkaClusterID string
	// Racks are each broker's zone (broker.rack), one per broker.
	Racks []string
	// Brokers is how many brokers the cluster runs, Google's count for its
	// vCPUs (BrokerCount); 0 is Brokers, a state file of round 1.
	Brokers int `json:",omitempty"`
	// VCPUMillis and MemoryBytes are each broker's share of the cluster's
	// capacity, as Google divides it: LocalSize sizes the containers.
	VCPUMillis  int64 `json:",omitempty"`
	MemoryBytes int64 `json:",omitempty"`
	// AdminSecret is the brokers' admin user's password
	// (components.KafkaAdminUser): the API's own admin client.
	AdminSecret string `json:",omitempty"`
	// Agent is the project's Managed Kafka service agent, a super user of
	// the brokers, and AgentSecret its SCRAM password, which Managed Kafka
	// Connect's workers sign in with.
	Agent       string `json:",omitempty"`
	AgentSecret string `json:",omitempty"`
	// KMSKey is the cluster's customer-managed key (gcp_config.kms_key),
	// and KMSKeyVersion and WrappedKey the version that last wrapped its
	// data key, at its brokers' last start, and the wrapped key (cmek.go).
	KMSKey        string `json:",omitempty"`
	KMSKeyVersion string `json:",omitempty"`
	WrappedKey    []byte `json:",omitempty"`
	// MappingRules are tls_config.ssl_principal_mapping_rules, a static
	// broker configuration: a change restarts the brokers.
	MappingRules string `json:",omitempty"`
	// Public and PublicRanges are gcp_config.access_config's
	// public_cluster_config, DiskGiB broker_capacity_config.disk_size_gib
	// (0 without a custom size) and EffectiveDiskGiB each broker's disk
	// (public.go, #2358 round 4).
	Public           bool     `json:",omitempty"`
	PublicRanges     []string `json:",omitempty"`
	DiskGiB          int64    `json:",omitempty"`
	EffectiveDiskGiB int64    `json:",omitempty"`
	// SizedDisk says each broker's volume is a file system of
	// EffectiveDiskGiB (#2358 round 5): every cluster created since. A
	// cluster made before keeps its volumes as they were.
	SizedDisk bool `json:",omitempty"`
}

// DiskGrower is a Provisioner that grows the brokers' volumes in place.
type DiskGrower interface {
	// GrowDisks grows each broker's volume to spec.EffectiveDiskGiB and
	// restarts a broker that has stopped (one whose disk had filled).
	GrowDisks(ctx context.Context, spec Spec) error
}

// Count is how many brokers the cluster runs.
func (s Spec) Count() int {
	if s.Brokers <= 0 {
		return Brokers
	}
	return s.Brokers
}

// BrokerName is broker n's server name.
func (s Spec) BrokerName(n int) string { return fmt.Sprintf("%s-%d", s.Server, n) }

// BrokerHost is broker n's advertised host name.
func (s Spec) BrokerHost(n int) string { return fmt.Sprintf("broker-%d.%s", n, s.Domain) }

// Provisioner runs a cluster's brokers.
type Provisioner interface {
	// Provision runs spec's brokers (again, after a restart of
	// CloudBurrow) and returns once they serve, with the host address of
	// each broker's client listener, in broker order, and the Kafka
	// version they run.
	Provision(ctx context.Context, spec Spec) (addrs []string, version string, err error)
	// Roll (re)starts broker n alone at spec's size, a broker added to the
	// cluster or one resized, and returns its client listener's host
	// address once it serves.
	Roll(ctx context.Context, spec Spec, n int) (addr string, err error)
	// Remove stops the brokers and deletes their data.
	Remove(ctx context.Context, spec Spec) error
}

// SubnetLookup answers the network of a subnetwork
// (projects/P/regions/R/subnetworks/S), or NOT_FOUND.
type SubnetLookup func(ctx context.Context, subnet string) (network string, err error)

// Options are the server's collaborators.
type Options struct {
	// Provisioner runs the brokers; nil answers CreateCluster
	// UNIMPLEMENTED.
	Provisioner Provisioner
	// Subnets checks a cluster's subnets exist (Compute Engine); nil
	// checks their form only.
	Subnets SubnetLookup
	// SubnetRange answers a subnetwork's primary range (CIDR), for a
	// Connect cluster's worker subnet; nil skips the check.
	SubnetRange func(subnet string) (cidr string, ok bool)
	// ConnectProvisioner runs Managed Kafka Connect's workers; nil answers
	// CreateConnectCluster UNIMPLEMENTED.
	ConnectProvisioner ConnectProvisioner
	// Secrets reads the secret versions a Connect cluster mounts; nil
	// refuses secret_paths.
	Secrets SecretLookup
	// State is the file the clusters are kept in; "" keeps them in memory.
	State string
	// FakeBrokers says the Provisioner's brokers are stand-ins (tests):
	// no logins are made on them.
	FakeBrokers bool
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Keys are the instance's Cloud KMS keys, for gcp_config.kms_key; nil
	// refuses a key (cmek.go).
	Keys *cmek.Keys
	// KeyCheck is how often a cluster's key is checked (DefaultKeyCheck
	// when 0).
	KeyCheck time.Duration
	// CAPools reads Certificate Authority Service's CA pools, for mTLS's
	// trust stores; nil fails every fetch (mtls.go).
	CAPools CAPoolLookup
	// TrustRefresh is how often the trust stores are refreshed
	// (TrustRefresh, an hour, when 0).
	TrustRefresh time.Duration
	// Log writes the clusters' platform logs to Cloud Logging; nil drops
	// them.
	Log PlatformLog
	// SQLPrivateHosts answers the Cloud SQL instances with a private IP
	// on a VPC network (projects/P/global/networks/N): each IP, and the
	// host a Connect worker reaches the instance's server at. nil reaches
	// none (debezium.go).
	SQLPrivateHosts func(network string) map[string]string
	// Logf logs what the server does in the background; nil logs nothing.
	Logf func(format string, args ...any)
}

// Server serves google.cloud.managedkafka.v1.ManagedKafka.
type Server struct {
	mkpb.UnimplementedManagedKafkaServer

	opts Options
	bg   context.Context
	stop context.CancelFunc
	work sync.WaitGroup

	mu       sync.Mutex
	clusters map[string]*clusterRecord // by resource name
	ops      map[string]*opRecord
	busy     map[string]string // resource name -> operation
	connectState
	// fakeBrokers skips the brokers' logins (unit tests' fake brokers).
	fakeBrokers bool
	// logins are the SCRAM passwords the front signs principals in to
	// each cluster's brokers with: cluster -> email -> password.
	logins map[string]map[string]string
	// listeners are told when a cluster's brokers are ready or gone, by
	// the front.
	listeners []func(name string, spec *Spec, addrs []string)
	// keyBlocked are the clusters whose Cloud KMS key cannot be used
	// (cmek.go), and trust their mTLS trust stores (mtls.go).
	keyBlocked map[string]bool
	trust      map[string]*trustStore
	// registry is the schema registry (schemaregistry.go), served beside.
	registry *SchemaRegistryServer
}

type clusterRecord struct {
	C    *mkpb.Cluster
	Spec Spec
	// Pending and PendingSpec are the cluster and its brokers an update
	// in progress makes, kept so a restart finishes it.
	Pending        *mkpb.Cluster
	PendingSpec    *Spec
	KafkaVersion   string
	BootstrapAddrs []string // host addresses of the brokers, while they serve
	admin          *admin
	// startErr is why the brokers do not serve after a restart, "" while
	// they start or serve.
	startErr string
}

type opRecord struct {
	Op   *longrunningpb.Operation
	done chan struct{}
}

// NewServer loads the kept clusters. Call Restore to run their brokers.
func NewServer(opts Options) (*Server, error) {
	bg, stop := context.WithCancel(context.Background())
	s := &Server{opts: opts, bg: bg, stop: stop, clusters: map[string]*clusterRecord{},
		ops: map[string]*opRecord{}, busy: map[string]string{}, logins: map[string]map[string]string{},
		keyBlocked: map[string]bool{}, trust: map[string]*trustStore{}}
	s.initConnect()
	s.fakeBrokers = opts.FakeBrokers
	if opts.State != "" {
		if err := s.load(); err != nil {
			stop()
			return nil, err
		}
	}
	reg, err := NewSchemaRegistryServer(SchemaRegistryState(opts.State))
	if err != nil {
		stop()
		return nil, err
	}
	s.registry = reg
	s.work.Add(2)
	go func() { defer s.work.Done(); s.watchKeys() }()
	go func() { defer s.work.Done(); s.watchTrust() }()
	return s, nil
}

// Register adds the APIs to a gRPC server or the JSON transcoder: the
// ManagedKafka service, ManagedKafkaConnect, the schema registry
// (ManagedSchemaRegistry), Operations and Locations.
func (s *Server) Register(g grpc.ServiceRegistrar) {
	mkpb.RegisterManagedKafkaServer(g, s)
	mkpb.RegisterManagedKafkaConnectServer(g, &connectServer{s: s})
	s.registry.Register(g)
	longrunningpb.RegisterOperationsServer(g, &operationsServer{s: s})
	locations.Register(g, &locationsServer{})
}

// Registry is the schema registry.
func (s *Server) Registry() *SchemaRegistryServer { return s.registry }

// Close stops the operations in progress and closes the admin clients.
func (s *Server) Close() {
	s.stop()
	s.work.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.clusters {
		if r.admin != nil {
			r.admin.close()
			r.admin = nil
		}
	}
}

// OnBrokers calls f whenever a cluster's brokers come to serve (addrs set)
// or stop (addrs nil), and once now for each cluster that serves.
func (s *Server) OnBrokers(f func(name string, spec *Spec, addrs []string)) {
	s.mu.Lock()
	s.listeners = append(s.listeners, f)
	var now []*clusterRecord
	for _, r := range s.clusters {
		if r.BootstrapAddrs != nil {
			now = append(now, r)
		}
	}
	s.mu.Unlock()
	for _, r := range now {
		spec := r.Spec
		f(r.C.GetName(), &spec, append([]string(nil), r.BootstrapAddrs...))
	}
}

func (s *Server) notifyLocked(name string, spec Spec, addrs []string) {
	ls := append([]func(string, *Spec, []string){}, s.listeners...)
	go func() {
		for _, f := range ls {
			f(name, &spec, addrs)
		}
	}()
}

func (s *Server) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

var (
	parentRE    = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)$`)
	clusterRE   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/clusters/([^/]+)$`)
	clusterIDRE = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	subnetRE    = regexp.MustCompile(`^projects/([^/]+)/regions/([^/]+)/subnetworks/([^/]+)$`)
	uuidRE      = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// validLocation is whether loc is a region the service runs in.
func validLocation(loc string) bool {
	for _, r := range locations.Regions {
		if r == loc {
			return true
		}
	}
	return false
}

// Domain is a cluster's DNS domain, as gcloud synthesizes its bootstrap
// address: CLUSTER.REGION.managedkafka.PROJECT.cloud.goog, a
// domain-scoped project ("example.com:proj") written proj.example.com.
func Domain(name string) string {
	m := clusterRE.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	project := m[1]
	if d, p, ok := strings.Cut(project, ":"); ok {
		project = p + "." + d
	}
	return m[3] + "." + m[2] + ".managedkafka." + project + ".cloud.goog"
}

// BootstrapHost is a cluster's bootstrap host name.
func BootstrapHost(name string) string { return "bootstrap." + Domain(name) }

// ServerName names a cluster's brokers: "kafka-", its ID, and a hash of
// its whole resource name, within Kubernetes' 63 with the broker suffix.
func ServerName(name string) string {
	sum := sha256.Sum256([]byte(name))
	id := name[strings.LastIndex(name, "/")+1:]
	if len(id) > 40 {
		id = strings.TrimRight(id[:40], "-")
	}
	return "kafka-" + id + "-" + hex.EncodeToString(sum[:4])
}

// ServerPrefix starts every cluster's server names.
const ServerPrefix = "kafka-"

// newKafkaClusterID is a Kafka cluster.id: a random UUID, base64url
// without padding, as kafka-storage random-uuid prints one.
func newKafkaClusterID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// racks are the zones of a region n brokers are placed in, round the
// zones: "with a maximum difference of one" between them (brokers).
func racks(region string, n int) []string {
	zs := locations.Zones(region)
	if len(zs) > 3 {
		zs = zs[:3]
	}
	if len(zs) == 0 {
		zs = []string{region + "-a", region + "-b", region + "-c"}
	}
	out := make([]string, n)
	for i := range out {
		out[i] = zs[i%len(zs)]
	}
	return out
}

// checkCapacity applies Google's capacity rules.
// UNVERIFIED wording: Google's errors are not published (docs re-read 2026-12-02:
// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/create-cluster).
func checkCapacity(c *mkpb.CapacityConfig) error {
	if c == nil {
		return apierror.InvalidArgument("capacity_config is required")
	}
	if c.GetVcpuCount() < MinVCPUs {
		return apierror.InvalidArgument("capacity_config.vcpu_count must be at least %d, not %d", MinVCPUs, c.GetVcpuCount())
	}
	if c.GetMemoryBytes() < MinMemoryBytes {
		return apierror.InvalidArgument("capacity_config.memory_bytes must be at least %d (3 GiB), not %d", int64(MinMemoryBytes), c.GetMemoryBytes())
	}
	const gib = int64(1) << 30
	lo, hi := c.GetVcpuCount()*minGiBPerVCPU*gib, c.GetVcpuCount()*maxGiBPerVCPU*gib
	if c.GetMemoryBytes() < lo || c.GetMemoryBytes() > hi {
		return apierror.InvalidArgument("the CPU:memory ratio (vCPU:GiB) must be between 1:1 and 1:8: %d vCPUs take between %d and %d bytes of memory, not %d",
			c.GetVcpuCount(), lo, hi, c.GetMemoryBytes())
	}
	return nil
}

// checkGcpConfig checks the cluster's network access and refuses what is
// not built.
func (s *Server) checkGcpConfig(ctx context.Context, region string, g *mkpb.GcpConfig) error {
	if g == nil || g.GetAccessConfig() == nil {
		return apierror.InvalidArgument("gcp_config.access_config is required")
	}
	ncs := g.GetAccessConfig().GetNetworkConfigs()
	if len(ncs) == 0 || len(ncs) > maxNetworks {
		return apierror.InvalidArgument("gcp_config.access_config.network_configs must have between 1 and %d networks, not %d", maxNetworks, len(ncs))
	}
	networks := map[string]string{}
	for i, nc := range ncs {
		m := subnetRE.FindStringSubmatch(nc.GetSubnet())
		if m == nil {
			return apierror.InvalidArgument("gcp_config.access_config.network_configs[%d].subnet %q must be projects/{project}/regions/{region}/subnetworks/{subnet_id}", i, nc.GetSubnet())
		}
		if m[2] != region {
			return apierror.InvalidArgument("gcp_config.access_config.network_configs[%d].subnet %q must be in the cluster's region, %s", i, nc.GetSubnet(), region)
		}
		if s.opts.Subnets == nil {
			continue
		}
		network, err := s.opts.Subnets(ctx, nc.GetSubnet())
		if err != nil {
			return err
		}
		if prev, dup := networks[network]; dup {
			return apierror.InvalidArgument("subnets %q and %q are of the same network, %s: a cluster takes one subnet per network", prev, nc.GetSubnet(), network)
		}
		networks[network] = nc.GetSubnet()
	}
	return nil
}

func checkLabels(l map[string]string) error {
	if len(l) > 64 {
		return apierror.InvalidArgument("a resource has at most 64 labels, not %d", len(l))
	}
	return nil
}

func checkRequestID(id string) error {
	if id != "" && (!uuidRE.MatchString(id) || id == "00000000-0000-0000-0000-000000000000") {
		return apierror.InvalidArgument("request_id %q must be a valid non-zero UUID", id)
	}
	return nil
}

// view is a cluster as the API answers it.
func (r *clusterRecord) view() *mkpb.Cluster {
	c := proto.Clone(r.C).(*mkpb.Cluster)
	withDiscoveryFields(c, false, "", nil, &r.Spec, External)
	return c
}

// fullView is the cluster with the FULL view's fields: its Kafka version
// and its brokers.
func (r *clusterRecord) fullView() *mkpb.Cluster {
	c := proto.Clone(r.C).(*mkpb.Cluster)
	withDiscoveryFields(c, true, r.KafkaVersion, r.Spec.Racks, &r.Spec, External)
	return c
}

// ListClusters lists a location's clusters, or every location's
// ("locations/-"), filtered, ordered and paged.
func (s *Server) ListClusters(_ context.Context, req *mkpb.ListClustersRequest) (*mkpb.ListClustersResponse, error) {
	m := parentRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}", req.GetParent())
	}
	if req.GetPageSize() < 0 {
		return nil, apierror.InvalidArgument("page_size must not be negative")
	}
	s.mu.Lock()
	var out []*mkpb.Cluster
	for name, r := range s.clusters {
		cm := clusterRE.FindStringSubmatch(name)
		if cm[1] != m[1] || (m[2] != "-" && cm[2] != m[2]) {
			continue
		}
		out = append(out, r.view())
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	out, err := aipfilter.Apply(req.GetFilter(), out)
	if err != nil {
		return nil, err
	}
	if err := orderClusters(out, req.GetOrderBy()); err != nil {
		return nil, err
	}
	page, next, err := aipfilter.Page("mk-clusters:"+req.GetParent()+"|"+req.GetFilter()+"|"+req.GetOrderBy(), out, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &mkpb.ListClustersResponse{Clusters: page, NextPageToken: next}, nil
}

func pageSize(n int32) int {
	if n <= 0 {
		return defaultPageSize
	}
	return int(n)
}

// orderClusters sorts by order_by: name, create_time or update_time,
// each optionally desc.
func orderClusters(cs []*mkpb.Cluster, orderBy string) error {
	if strings.TrimSpace(orderBy) == "" {
		return nil
	}
	type key struct {
		field string
		desc  bool
	}
	var keys []key
	for _, part := range strings.Split(orderBy, ",") {
		f := strings.Fields(part)
		if len(f) == 0 || len(f) > 2 || (len(f) == 2 && f[1] != "desc" && f[1] != "asc") {
			return apierror.InvalidArgument("order_by %q is not a comma-separated list of fields, each optionally followed by desc", orderBy)
		}
		field := strings.ReplaceAll(f[0], "Time", "_time")
		switch field {
		case "name", "create_time", "update_time":
		default:
			return apierror.InvalidArgument("order_by field %q is not name, create_time or update_time", f[0])
		}
		keys = append(keys, key{field, len(f) == 2 && f[1] == "desc"})
	}
	sort.SliceStable(cs, func(i, j int) bool {
		for _, k := range keys {
			var a, b string
			switch k.field {
			case "name":
				a, b = cs[i].GetName(), cs[j].GetName()
			case "create_time":
				a, b = cs[i].GetCreateTime().AsTime().Format(time.RFC3339Nano), cs[j].GetCreateTime().AsTime().Format(time.RFC3339Nano)
			case "update_time":
				a, b = cs[i].GetUpdateTime().AsTime().Format(time.RFC3339Nano), cs[j].GetUpdateTime().AsTime().Format(time.RFC3339Nano)
			}
			if a != b {
				return (a < b) != k.desc
			}
		}
		return false
	})
	return nil
}

// GetCluster describes a cluster.
func (s *Server) GetCluster(ctx context.Context, req *mkpb.GetClusterRequest) (*mkpb.Cluster, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.clusterLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	if requestedView(req) == clusterViewFull || queryView(ctx) == clusterViewFull {
		return r.fullView(), nil
	}
	return r.view(), nil
}

// ClusterInfo is what the console and the JSON API's added fields read of
// a cluster beside the proto: its Kafka version and brokers.
type ClusterInfo struct {
	KafkaVersion string
	Racks        []string
	Serving      bool
	Error        string
}

// Info answers a cluster's ClusterInfo.
func (s *Server) Info(name string) (ClusterInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.clusters[name]
	if !ok {
		return ClusterInfo{}, false
	}
	return ClusterInfo{KafkaVersion: r.KafkaVersion, Racks: append([]string(nil), r.Spec.Racks...),
		Serving: r.BootstrapAddrs != nil, Error: r.startErr}, true
}

func (s *Server) clusterLocked(name string) (*clusterRecord, error) {
	if clusterRE.FindStringSubmatch(name) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/clusters/{cluster}", name)
	}
	r, ok := s.clusters[name]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	return r, nil
}

// CreateCluster creates a cluster and runs its brokers, in an operation
// that completes once they serve.
func (s *Server) CreateCluster(ctx context.Context, req *mkpb.CreateClusterRequest) (*longrunningpb.Operation, error) {
	m := parentRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}", req.GetParent())
	}
	if !validLocation(m[2]) {
		return nil, apierror.InvalidArgument("location %q is not a region Managed Service for Apache Kafka runs in", m[2])
	}
	id := req.GetClusterId()
	if len(id) < 1 || len(id) > 63 || !clusterIDRE.MatchString(id) {
		return nil, apierror.InvalidArgument("cluster_id %q must be 1-63 characters long and match the regular expression [a-z]([-a-z0-9]*[a-z0-9])?", id)
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	c := req.GetCluster()
	if c == nil {
		return nil, apierror.InvalidArgument("cluster is required")
	}
	if err := checkCapacity(c.GetCapacityConfig()); err != nil {
		return nil, err
	}
	if err := checkLabels(c.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkTLS(c.GetTlsConfig()); err != nil {
		return nil, err
	}
	if err := s.checkGcpConfig(ctx, m[2], c.GetGcpConfig()); err != nil {
		return nil, err
	}
	if key := c.GetGcpConfig().GetKmsKey(); key != "" {
		if err := s.checkKMSKey(ctx, m[1], m[2], key); err != nil {
			return nil, err
		}
	}
	if s.opts.Provisioner == nil {
		return nil, apierror.Unimplemented("CreateCluster needs the instance's Kubernetes cluster, which this instance does not run")
	}
	name := req.GetParent() + "/clusters/" + id
	now := s.now()
	cl := proto.Clone(c).(*mkpb.Cluster)
	cl.Name = name
	cl.CreateTime = timestamppb.New(now)
	cl.UpdateTime = timestamppb.New(now)
	cl.State = mkpb.Cluster_CREATING
	if cl.RebalanceConfig == nil || cl.RebalanceConfig.Mode == mkpb.RebalanceConfig_MODE_UNSPECIFIED {
		cl.RebalanceConfig = &mkpb.RebalanceConfig{Mode: mkpb.RebalanceConfig_NO_REBALANCE}
	}
	f := false
	cl.SatisfiesPzi, cl.SatisfiesPzs = &f, &f
	spec := sized(Spec{Cluster: name, Server: ServerName(name), Domain: Domain(name), KafkaClusterID: newKafkaClusterID(),
		AdminSecret: newSecret(), Agent: serviceAgent(m[1]), AgentSecret: newSecret(),
		KMSKey: c.GetGcpConfig().GetKmsKey(), MappingRules: c.GetTlsConfig().GetSslPrincipalMappingRules()}, c.GetCapacityConfig())
	spec.Racks = racks(m[2], spec.Count())
	if ranges, ok := publicRanges(c.GetGcpConfig().GetAccessConfig()); ok {
		if err := checkPublicRanges(ranges); err != nil {
			return nil, err
		}
		spec.Public, spec.PublicRanges = true, ranges
	}
	if gib, ok := brokerDisk(c); ok {
		if err := checkDisk(gib, spec, 0); err != nil {
			return nil, err
		}
		spec.DiskGiB = gib
	}
	spec.EffectiveDiskGiB = effectiveDisk(spec, 0)
	spec.SizedDisk = true
	dropOverlayFields(cl)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.clusters[name]; exists {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	r := &clusterRecord{C: cl, Spec: spec}
	s.clusters[name] = r
	if err := s.saveLocked(); err != nil {
		delete(s.clusters, name)
		return nil, apierror.Internal(err, "keep the cluster")
	}
	tc := cl.GetTlsConfig()
	op := s.startOpLocked(req.GetParent(), name, "create", func(ctx context.Context) (any, error) {
		p, err := s.provision(ctx, spec)
		if err == nil && tc != nil {
			s.refreshTrust(ctx, name, tc)
		}
		return p, err
	}, func(res any, err error) proto.Message {
		r, ok := s.clusters[name]
		if !ok {
			s.removeBrokersLater(spec) // reset meanwhile
			return nil
		}
		if err != nil {
			// A cluster whose brokers never served is not kept, as a
			// failed create leaves nothing on Google.
			delete(s.clusters, name)
			_ = s.saveLocked()
			go func() { _ = s.opts.Provisioner.Remove(context.Background(), spec) }()
			return nil
		}
		s.servingLocked(r, res.(provisioned))
		r.C.State = mkpb.Cluster_ACTIVE
		r.C.UpdateTime = timestamppb.New(s.now())
		return r.view()
	})
	return op, nil
}

type provisioned struct {
	addrs   []string
	version string
}

func (s *Server) provision(ctx context.Context, spec Spec) (provisioned, error) {
	// A cluster with a customer-managed key starts its brokers only with
	// the key's primary version usable (cmek.go).
	if err := s.wrapKey(ctx, &spec); err != nil {
		return provisioned{}, apiError(codes.FailedPrecondition, "start the cluster's brokers: its Cloud KMS key %s cannot be used: %v", spec.KMSKey, err)
	}
	s.keptWrapped(spec)
	addrs, version, err := s.opts.Provisioner.Provision(ctx, spec)
	if err != nil {
		return provisioned{}, apierror.Internal(err, "start the cluster's brokers: %v", err)
	}
	if s.fakeBrokers {
		return provisioned{addrs, version}, nil
	}
	// The service agent's SCRAM login, which Managed Kafka Connect's
	// workers sign in with.
	a := newAdmin(spec, addrs)
	defer a.close()
	if err := a.upsertSCRAM(ctx, spec.Agent, spec.AgentSecret); err != nil {
		return provisioned{}, apierror.Internal(err, "sign the service agent in to the brokers: %v", err)
	}
	return provisioned{addrs, version}, nil
}

// keptWrapped keeps the data key a broker start wrapped.
func (s *Server) keptWrapped(spec Spec) {
	if spec.KMSKey == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.clusters[spec.Cluster]; ok {
		r.Spec.KMSKeyVersion, r.Spec.WrappedKey = spec.KMSKeyVersion, spec.WrappedKey
		if r.PendingSpec != nil {
			r.PendingSpec.KMSKeyVersion, r.PendingSpec.WrappedKey = spec.KMSKeyVersion, spec.WrappedKey
		}
		_ = s.saveLocked()
	}
}

// newSecret is a random password.
func newSecret() string {
	var b [24]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// servingLocked records a cluster's brokers as serving at p.
func (s *Server) servingLocked(r *clusterRecord, p provisioned) {
	if r.admin != nil {
		r.admin.close()
	}
	r.BootstrapAddrs, r.KafkaVersion, r.startErr = p.addrs, p.version, ""
	r.admin = newAdmin(r.Spec, p.addrs)
	s.notifyLocked(r.C.GetName(), r.Spec, append([]string(nil), p.addrs...))
}

// Restore runs every kept cluster's brokers again, in the background, and
// finishes the operations a restart cut short: a create completes once
// the brokers serve, an update once they run at its size, a delete once
// they are gone.
func (s *Server) Restore() {
	if s.opts.Provisioner == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, r := range s.clusters {
		name, spec := name, r.Spec
		op := s.pendingOpLocked(name)
		verb := ""
		if op != nil {
			md := &mkpb.OperationMetadata{}
			_ = op.Op.GetMetadata().UnmarshalTo(md)
			verb = md.GetVerb()
		}
		if verb == "update" && r.PendingSpec != nil {
			spec = *r.PendingSpec
		}
		s.work.Add(1)
		go func() {
			defer s.work.Done()
			if verb == "delete" {
				err := s.opts.Provisioner.Remove(s.bg, spec)
				s.mu.Lock()
				defer s.mu.Unlock()
				if err != nil {
					if r, ok := s.clusters[name]; ok {
						r.C.State = mkpb.Cluster_ACTIVE
					}
					s.completeLocked(op, nil, apierror.Internal(err, "remove the cluster's brokers: %v", err))
					return
				}
				delete(s.clusters, name)
				s.completeLocked(op, &emptypb.Empty{}, nil)
				return
			}
			p, err := s.provision(s.bg, spec)
			if s.bg.Err() != nil {
				return // stopping: still pending
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			r, ok := s.clusters[name]
			if !ok {
				s.removeBrokersLater(spec) // reset meanwhile
				return
			}
			if err != nil {
				r.startErr = err.Error()
				switch verb {
				case "create":
					delete(s.clusters, name)
					s.completeLocked(op, nil, err)
				case "update":
					r.Pending, r.PendingSpec = nil, nil
					r.C.State = mkpb.Cluster_ACTIVE
					s.completeLocked(op, nil, err)
				}
				return
			}
			if verb == "update" && r.Pending != nil {
				r.Pending.State = mkpb.Cluster_ACTIVE
				r.Pending.UpdateTime = timestamppb.New(s.now())
				r.Pending.CreateTime = r.C.CreateTime
				r.C, r.Spec = r.Pending, spec
				r.Pending, r.PendingSpec = nil, nil
			}
			s.servingLocked(r, p)
			if tc := r.C.GetTlsConfig(); tc != nil {
				s.work.Add(1)
				go func() { defer s.work.Done(); s.refreshTrust(s.bg, name, tc) }()
			}
			if r.C.State == mkpb.Cluster_CREATING || r.C.State == clusterUpdating {
				r.C.State = mkpb.Cluster_ACTIVE
				r.C.UpdateTime = timestamppb.New(s.now())
			}
			if op != nil {
				s.completeLocked(op, r.view(), nil)
				return
			}
			_ = s.saveLocked()
		}()
	}
	s.restoreConnectLocked()
}

// Servers are every kept cluster's broker server names, which a caller
// tidying the instance's cluster must keep.
func (s *Server) Servers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.clusters {
		for i := 0; i < r.Spec.Count(); i++ {
			out = append(out, r.Spec.BrokerName(i))
		}
	}
	sort.Strings(out)
	return out
}

// updatable are UpdateCluster's mask paths, snake_case.
var updatable = map[string]bool{
	"labels": true, "capacity_config": true, "capacity_config.vcpu_count": true, "capacity_config.memory_bytes": true,
	"rebalance_config": true, "rebalance_config.mode": true,
	"gcp_config": true, "gcp_config.access_config": true, "gcp_config.access_config.network_configs": true,
	"tls_config": true, "tls_config.trust_config": true, "tls_config.trust_config.cas_configs": true, "tls_config.ssl_principal_mapping_rules": true,
	// update_options is the update's own option, not a field of the
	// cluster (allowDownscale reads it): gcloud's
	// --allow-broker-downscale-on-cluster-upscale names it in the mask.
	"update_options": true, "update_options.allow_broker_downscale_on_cluster_upscale": true,
}

// External is the clusters' external address, public_cluster_details'
// (public.go): the front's host address; the provisioner sets it.
var External = ""

// snake is a mask path in snake_case.
func snake(p string) string {
	var b strings.Builder
	for _, r := range p {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
			b.WriteRune(r + ('a' - 'A'))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// UpdateCluster changes a cluster's labels, capacity, rebalance mode and
// networks, in an operation. The brokers keep running: capacity is kept as
// configured (see docs/managedkafka.md).
func (s *Server) UpdateCluster(ctx context.Context, req *mkpb.UpdateClusterRequest) (*longrunningpb.Operation, error) {
	in := req.GetCluster()
	if in == nil {
		return nil, apierror.InvalidArgument("cluster is required")
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	s.mu.Lock()
	r, err := s.clusterLocked(in.GetName())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := s.busyLocked(in.GetName()); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	next := proto.Clone(r.C).(*mkpb.Cluster)
	s.mu.Unlock()
	// The public and disk settings the mask names (public.go): nil leaves
	// them.
	var nextPublic *[]string
	var nextDisk *int64
	takePublic := func() {
		ranges, ok := publicRanges(in.GetGcpConfig().GetAccessConfig())
		if !ok {
			ranges = nil
		}
		nextPublic = &ranges
	}
	for _, raw := range paths {
		p := snake(raw)
		switch {
		case p == "gcp_config.access_config.public_cluster_config" || p == "gcp_config.access_config.public_cluster_config.allowed_source_ip_ranges":
			takePublic()
			continue
		case p == "broker_capacity_config" || p == "broker_capacity_config.disk_size_gib" || p == "broker_capacity_config.disk_size_gb":
			gib, _ := brokerDisk(in)
			nextDisk = &gib
			continue
		case p == "*" || p == "gcp_config" || p == "gcp_config.access_config":
			takePublic()
			if p == "*" {
				gib, _ := brokerDisk(in)
				nextDisk = &gib
			}
		}
		if p == "*" {
			next.Labels, next.CapacityConfig, next.RebalanceConfig, next.TlsConfig =
				in.GetLabels(), in.GetCapacityConfig(), in.GetRebalanceConfig(), in.GetTlsConfig()
			if g := in.GetGcpConfig(); g != nil {
				if g.GetKmsKey() != next.GetGcpConfig().GetKmsKey() {
					return nil, apierror.InvalidArgument("gcp_config.kms_key is immutable")
				}
				next.PlatformConfig = &mkpb.Cluster_GcpConfig{GcpConfig: g}
			}
			continue
		}
		if !updatable[p] {
			return nil, apierror.InvalidArgument("update_mask path %q cannot be updated", raw)
		}
		switch {
		case p == "labels":
			next.Labels = in.GetLabels()
		case p == "capacity_config":
			next.CapacityConfig = in.GetCapacityConfig()
		case p == "capacity_config.vcpu_count":
			if next.CapacityConfig == nil {
				next.CapacityConfig = &mkpb.CapacityConfig{}
			}
			next.CapacityConfig.VcpuCount = in.GetCapacityConfig().GetVcpuCount()
		case p == "capacity_config.memory_bytes":
			if next.CapacityConfig == nil {
				next.CapacityConfig = &mkpb.CapacityConfig{}
			}
			next.CapacityConfig.MemoryBytes = in.GetCapacityConfig().GetMemoryBytes()
		case strings.HasPrefix(p, "rebalance_config"):
			next.RebalanceConfig = in.GetRebalanceConfig()
		case strings.HasPrefix(p, "gcp_config"):
			g := proto.Clone(next.GetGcpConfig()).(*mkpb.GcpConfig)
			if g == nil {
				g = &mkpb.GcpConfig{}
			}
			if in.GetGcpConfig().GetKmsKey() != next.GetGcpConfig().GetKmsKey() && p == "gcp_config" {
				return nil, apierror.InvalidArgument("gcp_config.kms_key is immutable")
			}
			g.AccessConfig = in.GetGcpConfig().GetAccessConfig()
			next.PlatformConfig = &mkpb.Cluster_GcpConfig{GcpConfig: g}
		case p == "tls_config":
			next.TlsConfig = in.GetTlsConfig()
		case strings.HasPrefix(p, "tls_config.trust_config"):
			// gcloud's --mtls-ca-pools (or --clear-mtls-ca-pools) names
			// only the trust config: the mapping rules stay.
			tc := proto.Clone(next.GetTlsConfig()).(*mkpb.TlsConfig)
			if tc == nil {
				tc = &mkpb.TlsConfig{}
			}
			tc.TrustConfig = in.GetTlsConfig().GetTrustConfig()
			next.TlsConfig = tc
		case p == "tls_config.ssl_principal_mapping_rules":
			tc := proto.Clone(next.GetTlsConfig()).(*mkpb.TlsConfig)
			if tc == nil {
				tc = &mkpb.TlsConfig{}
			}
			tc.SslPrincipalMappingRules = in.GetTlsConfig().GetSslPrincipalMappingRules()
			next.TlsConfig = tc
		}
	}
	if next.RebalanceConfig == nil || next.RebalanceConfig.Mode == mkpb.RebalanceConfig_MODE_UNSPECIFIED {
		next.RebalanceConfig = &mkpb.RebalanceConfig{Mode: mkpb.RebalanceConfig_NO_REBALANCE}
	}
	if err := checkCapacity(next.GetCapacityConfig()); err != nil {
		return nil, err
	}
	if err := checkLabels(next.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkTLS(next.GetTlsConfig()); err != nil {
		return nil, err
	}
	m := clusterRE.FindStringSubmatch(next.GetName())
	if err := s.checkGcpConfig(ctx, m[2], next.GetGcpConfig()); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	r, err = s.clusterLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	if err := s.busyLocked(in.GetName()); err != nil {
		return nil, err
	}
	if err := checkResize(r.C.GetCapacityConfig(), next.GetCapacityConfig(), r.Spec.Count(), allowDownscale(in)); err != nil {
		return nil, err
	}
	nextSpec := sized(r.Spec, next.GetCapacityConfig())
	nextSpec.Racks = racks(m[2], nextSpec.Count())
	nextSpec.MappingRules = next.GetTlsConfig().GetSslPrincipalMappingRules()
	if nextPublic != nil {
		if len(*nextPublic) == 0 {
			// --no-public-cluster: the mask names it, the body has none.
			nextSpec.Public, nextSpec.PublicRanges = false, nil
		} else {
			if err := checkPublicRanges(*nextPublic); err != nil {
				return nil, err
			}
			nextSpec.Public, nextSpec.PublicRanges = true, *nextPublic
		}
	}
	if nextDisk != nil {
		// UNVERIFIED wording (docs re-read 2026-12-02:
		// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/brokers/configure-disk-size).
		if *nextDisk == 0 && r.Spec.DiskGiB > 0 {
			return nil, apierror.InvalidArgument("broker_capacity_config: a cluster's custom disk size can't be disabled once it is set")
		}
		nextSpec.DiskGiB = *nextDisk
	}
	if nextSpec.DiskGiB > 0 && (nextDisk != nil || nextSpec.VCPUMillis != r.Spec.VCPUMillis) {
		if err := checkDisk(nextSpec.DiskGiB, nextSpec, r.Spec.EffectiveDiskGiB); err != nil {
			return nil, err
		}
	}
	nextSpec.EffectiveDiskGiB = effectiveDisk(nextSpec, r.Spec.EffectiveDiskGiB)
	dropOverlayFields(next)
	// A change of the mapping rules, a static broker configuration,
	// restarts the brokers one at a time, as a resize does (mtls.go).
	resize := nextSpec.Count() != r.Spec.Count() || nextSpec.VCPUMillis != r.Spec.VCPUMillis || nextSpec.MemoryBytes != r.Spec.MemoryBytes ||
		nextSpec.MappingRules != r.Spec.MappingRules
	tlsChanged := !proto.Equal(next.GetTlsConfig(), r.C.GetTlsConfig())
	r.C.State = clusterUpdating
	r.Pending = next
	r.PendingSpec = &nextSpec
	name := r.C.GetName()
	oldCount := r.Spec.Count()
	rebalance := next.GetRebalanceConfig().GetMode() == mkpb.RebalanceConfig_AUTO_REBALANCE_ON_SCALE_UP
	grow := nextSpec.EffectiveDiskGiB > r.Spec.EffectiveDiskGiB
	return s.startOpLocked(m[0][:strings.Index(m[0], "/clusters/")], name, "update", func(ctx context.Context) (any, error) {
		if resize && s.opts.Provisioner != nil {
			if err := s.roll(ctx, name, nextSpec, oldCount, rebalance); err != nil {
				return nil, err
			}
		}
		// A larger disk is applied in place (configure-disk-size: "If your
		// cluster runs out of disk space on a broker, you can increase
		// the disk capacity ... to make the cluster operational").
		if g, ok := s.opts.Provisioner.(DiskGrower); ok && grow && nextSpec.SizedDisk {
			if err := g.GrowDisks(ctx, nextSpec); err != nil {
				return nil, apierror.Internal(err, "grow the brokers' disks: %v", err)
			}
		}
		if tlsChanged {
			s.refreshTrust(ctx, name, next.GetTlsConfig())
		}
		return nil, nil
	}, func(_ any, err error) proto.Message {
		r, ok := s.clusters[name]
		if !ok {
			s.removeBrokersLater(nextSpec) // reset meanwhile
			return nil
		}
		r.Pending, r.PendingSpec = nil, nil
		if err != nil {
			r.C.State = mkpb.Cluster_ACTIVE
			_ = s.saveLocked()
			return nil
		}
		next.State = mkpb.Cluster_ACTIVE
		next.UpdateTime = timestamppb.New(s.now())
		next.CreateTime = r.C.CreateTime
		r.C = next
		r.Spec = nextSpec
		_ = s.saveLocked()
		return r.view()
	}), nil
}

// allowDownscale is the request's
// update_options.allow_broker_downscale_on_cluster_upscale, which the JSON
// API sets (overlay.go).
func allowDownscale(c *mkpb.Cluster) bool {
	v, ok := overlay.Get(c, fieldUpdateOptions)
	if !ok || !v.Message().IsValid() {
		return false
	}
	m := v.Message()
	f := m.Descriptor().Fields().ByName("allow_broker_downscale_on_cluster_upscale")
	return f != nil && m.Get(f).Bool()
}

// roll resizes a cluster's brokers to spec, one at a time as Google
// restarts them: the brokers but the controller, then the controller
// (broker 0), then the brokers the new size adds. Each must be back in
// every partition's in-sync replicas before the next goes down. With
// AUTO_REBALANCE_ON_SCALE_UP, added brokers are given their share of the
// partitions.
func (s *Server) roll(ctx context.Context, name string, spec Spec, oldCount int, rebalance bool) error {
	order := make([]int, 0, spec.Count())
	for i := 1; i < oldCount; i++ {
		order = append(order, i)
	}
	order = append(order, 0)
	for i := oldCount; i < spec.Count(); i++ {
		order = append(order, i)
	}
	for _, n := range order {
		// "broker restarts will fail" while the cluster's key cannot be
		// used (cmek.go).
		if err := s.wrapKey(ctx, &spec); err != nil {
			return apiError(codes.FailedPrecondition, "restart broker %d: the cluster's Cloud KMS key %s cannot be used: %v", n, spec.KMSKey, err)
		}
		s.keptWrapped(spec)
		addr, err := s.opts.Provisioner.Roll(ctx, spec, n)
		if err != nil {
			return apierror.Internal(err, "restart broker %d: %v", n, err)
		}
		s.mu.Lock()
		r, ok := s.clusters[name]
		if !ok {
			s.mu.Unlock()
			return apierror.NotFound("Resource '%s' was not found", name)
		}
		addrs := append([]string(nil), r.BootstrapAddrs...)
		for len(addrs) <= n {
			addrs = append(addrs, "")
		}
		addrs[n] = addr
		ready := true
		for _, a := range addrs {
			ready = ready && a != ""
		}
		var a *admin
		if ready {
			sp := r.Spec
			sp.Brokers = len(addrs)
			sp.Racks = spec.Racks[:len(addrs)]
			r.Spec = sp
			s.servingLocked(r, provisioned{addrs, r.KafkaVersion})
			a = r.admin
		}
		s.mu.Unlock()
		if a != nil && !s.fakeBrokers {
			if err := a.waitInSync(ctx); err != nil {
				return apierror.Internal(err, "broker %d did not rejoin the in-sync replicas: %v", n, err)
			}
		}
	}
	if !s.fakeBrokers {
		s.mu.Lock()
		var a *admin
		if r, ok := s.clusters[name]; ok {
			a = r.admin
		}
		s.mu.Unlock()
		if a != nil {
			if err := a.waitBrokers(ctx, spec.Count()); err != nil {
				return apierror.Internal(err, "the brokers did not all join: %v", err)
			}
		}
	}
	if rebalance && spec.Count() > oldCount && !s.fakeBrokers {
		s.mu.Lock()
		a := s.clusters[name].admin
		s.mu.Unlock()
		if a != nil {
			if err := a.rebalance(ctx, spec.Count()); err != nil {
				return apierror.Internal(err, "rebalance the partitions: %v", err)
			}
		}
	}
	return nil
}

// DeleteCluster deletes a cluster, its brokers and their data, in an
// operation.
func (s *Server) DeleteCluster(_ context.Context, req *mkpb.DeleteClusterRequest) (*longrunningpb.Operation, error) {
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.clusterLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	if err := s.busyLocked(req.GetName()); err != nil {
		return nil, err
	}
	r.C.State = mkpb.Cluster_DELETING
	name, spec := req.GetName(), r.Spec
	if r.admin != nil {
		r.admin.close()
		r.admin = nil
	}
	r.BootstrapAddrs = nil
	delete(s.trust, name)
	delete(s.keyBlocked, name)
	s.notifyLocked(name, spec, nil)
	s.detachLocked(name)
	m := clusterRE.FindStringSubmatch(name)
	return s.startOpLocked("projects/"+m[1]+"/locations/"+m[2], name, "delete", func(ctx context.Context) (any, error) {
		if s.opts.Provisioner == nil {
			return nil, nil
		}
		if err := s.opts.Provisioner.Remove(ctx, spec); err != nil {
			return nil, apierror.Internal(err, "remove the cluster's brokers: %v", err)
		}
		return nil, nil
	}, func(_ any, err error) proto.Message {
		if err != nil {
			if r, ok := s.clusters[name]; ok {
				r.C.State = mkpb.Cluster_ACTIVE
			}
			return nil
		}
		delete(s.clusters, name)
		_ = s.saveLocked()
		return &emptypb.Empty{}
	}), nil
}

// startOpLocked records a running operation on target and runs work in
// the background; finish, called with s.mu held, records the outcome and
// answers the operation's response. s.mu is held. The operation is kept
// in the state file from now on, so a restart answers it, and finishes it
// (Restore).
func (s *Server) startOpLocked(location, target, verb string, work func(ctx context.Context) (any, error), finish func(res any, err error) proto.Message) *longrunningpb.Operation {
	rec := s.newOpLocked(location, target, verb)
	_ = s.saveLocked()
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		ctx, cancel := context.WithTimeout(s.bg, 30*time.Minute)
		res, err := work(ctx)
		cancel()
		if s.bg.Err() != nil {
			// The instance is stopping: the operation stays pending in the
			// state file, and Restore finishes it when the instance starts.
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.completeLocked(rec, finish(res, err), err)
	}()
	return proto.Clone(rec.Op).(*longrunningpb.Operation)
}

// newOpLocked records a running operation on target.
func (s *Server) newOpLocked(location, target, verb string) *opRecord {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	now := s.now()
	name := fmt.Sprintf("%s/operations/operation-%d-%s", location, now.UnixMilli(), hex.EncodeToString(rnd[:]))
	md := &mkpb.OperationMetadata{CreateTime: timestamppb.New(now), Target: target, Verb: verb, ApiVersion: "v1"}
	mdAny, _ := anypb.New(md)
	rec := &opRecord{Op: &longrunningpb.Operation{Name: name, Metadata: mdAny}, done: make(chan struct{})}
	s.ops[name] = rec
	s.busy[target] = name
	return rec
}

// completeLocked records an operation's outcome: out its response, or err.
func (s *Server) completeLocked(rec *opRecord, out proto.Message, err error) {
	md := &mkpb.OperationMetadata{}
	_ = rec.Op.GetMetadata().UnmarshalTo(md)
	if s.busy[md.GetTarget()] == rec.Op.GetName() {
		delete(s.busy, md.GetTarget())
	}
	md.EndTime = timestamppb.New(s.now())
	rec.Op.Metadata, _ = anypb.New(md)
	rec.Op.Done = true
	if err != nil {
		e := apierror.From(err)
		rec.Op.Result = &longrunningpb.Operation_Error{Error: &rpcstatus.Status{Code: int32(e.Code), Message: e.Message}}
	} else {
		if out == nil {
			out = &emptypb.Empty{}
		}
		a, _ := anypb.New(out)
		rec.Op.Result = &longrunningpb.Operation_Response{Response: a}
	}
	s.pruneOpsLocked()
	_ = s.saveLocked()
	select {
	case <-rec.done:
	default:
		close(rec.done)
	}
}

// keptOps bounds the finished operations kept: the newest.
const keptOps = 500

func (s *Server) pruneOpsLocked() {
	if len(s.ops) <= keptOps {
		return
	}
	var done []string
	for n, r := range s.ops {
		if r.Op.GetDone() {
			done = append(done, n)
		}
	}
	// Names carry their creation time in milliseconds: oldest first
	// within a location, which is close enough to drop the oldest.
	sort.Slice(done, func(i, j int) bool { return opTime(done[i]) < opTime(done[j]) })
	for _, n := range done {
		if len(s.ops) <= keptOps {
			return
		}
		delete(s.ops, n)
	}
}

// opTime is the creation time in an operation's name.
func opTime(name string) string {
	id := name[strings.LastIndex(name, "/")+1:]
	parts := strings.Split(id, "-")
	if len(parts) < 2 {
		return ""
	}
	return fmt.Sprintf("%020s", parts[1])
}

// pendingOpLocked is the operation still running on target that a restart
// cut short, or nil.
func (s *Server) pendingOpLocked(target string) *opRecord {
	name, ok := s.busy[target]
	if !ok {
		return nil
	}
	return s.ops[name]
}

// busyLocked refuses a change to a cluster another operation is changing.
// UNVERIFIED wording. Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/create-cluster.
func (s *Server) busyLocked(name string) error {
	if op, ok := s.busy[name]; ok {
		return apierror.FailedPrecondition("Operation %s is in progress on %s; retry when it completes.", op, name)
	}
	return nil
}

// WaitDone waits until operation name is done or ctx ends.
func (s *Server) WaitDone(ctx context.Context, name string) {
	s.mu.Lock()
	rec, ok := s.ops[name]
	s.mu.Unlock()
	if !ok {
		return
	}
	select {
	case <-rec.done:
	case <-ctx.Done():
	}
}

// kept is the state file's form.
type kept struct {
	Clusters []keptCluster `json:"clusters"`
	// Operations are every kept operation, done or running (#2358 round
	// 2: Google keeps them across its own restarts).
	Operations []json.RawMessage `json:"operations,omitempty"`
	// ConnectClusters and Connectors are Managed Kafka Connect's.
	ConnectClusters []keptConnectCluster `json:"connectClusters,omitempty"`
	Connectors      []json.RawMessage    `json:"connectors,omitempty"`
}

type keptCluster struct {
	Cluster     json.RawMessage `json:"cluster"`
	Spec        Spec            `json:"spec"`
	Pending     json.RawMessage `json:"pending,omitempty"`
	PendingSpec *Spec           `json:"pendingSpec,omitempty"`
}

func (s *Server) load() error {
	b, err := os.ReadFile(s.opts.State)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var k kept
	if err := json.Unmarshal(b, &k); err != nil {
		return fmt.Errorf("%s: %w", s.opts.State, err)
	}
	for _, raw := range k.Operations {
		op := &longrunningpb.Operation{}
		if err := protojson.Unmarshal(raw, op); err != nil {
			return fmt.Errorf("%s: %w", s.opts.State, err)
		}
		rec := &opRecord{Op: op, done: make(chan struct{})}
		if op.GetDone() {
			close(rec.done)
		} else {
			md := &mkpb.OperationMetadata{}
			_ = op.GetMetadata().UnmarshalTo(md)
			// Restore finishes it.
			s.busy[md.GetTarget()] = op.GetName()
		}
		s.ops[op.GetName()] = rec
	}
	for _, kc := range k.Clusters {
		c := &mkpb.Cluster{}
		if err := protojson.Unmarshal(kc.Cluster, c); err != nil {
			return fmt.Errorf("%s: %w", s.opts.State, err)
		}
		r := &clusterRecord{C: c, Spec: kc.Spec, PendingSpec: kc.PendingSpec}
		if len(kc.Pending) > 0 {
			r.Pending = &mkpb.Cluster{}
			if err := protojson.Unmarshal(kc.Pending, r.Pending); err != nil {
				return fmt.Errorf("%s: %w", s.opts.State, err)
			}
		}
		// A cluster kept by round 1 has no SASL logins: its brokers are
		// given them when Restore runs them again.
		if r.Spec.AdminSecret == "" {
			r.Spec.AdminSecret, r.Spec.AgentSecret = newSecret(), newSecret()
		}
		if r.Spec.Agent == "" {
			if m := clusterRE.FindStringSubmatch(c.GetName()); m != nil {
				r.Spec.Agent = serviceAgent(m[1])
			}
		}
		if r.Spec.VCPUMillis == 0 {
			r.Spec = sized(r.Spec, c.GetCapacityConfig())
		}
		if c.State == mkpb.Cluster_DELETING && s.pendingOpLocked(c.GetName()) == nil {
			// Its deletion was cut short before its operation was kept.
			c.State = mkpb.Cluster_ACTIVE
		}
		s.clusters[c.GetName()] = r
	}
	return s.loadConnect(k)
}

func (s *Server) saveLocked() error {
	if s.opts.State == "" {
		return nil
	}
	var k kept
	names := make([]string, 0, len(s.clusters))
	for n := range s.clusters {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := s.clusters[n]
		b, err := protojson.Marshal(r.C)
		if err != nil {
			return err
		}
		kc := keptCluster{Cluster: b, Spec: r.Spec, PendingSpec: r.PendingSpec}
		if r.Pending != nil {
			if kc.Pending, err = protojson.Marshal(r.Pending); err != nil {
				return err
			}
		}
		k.Clusters = append(k.Clusters, kc)
	}
	opNames := make([]string, 0, len(s.ops))
	for n := range s.ops {
		opNames = append(opNames, n)
	}
	sort.Strings(opNames)
	for _, n := range opNames {
		b, err := protojson.Marshal(s.ops[n].Op)
		if err != nil {
			return err
		}
		k.Operations = append(k.Operations, b)
	}
	if err := s.saveConnectLocked(&k); err != nil {
		return err
	}
	b, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.opts.State), 0o700); err != nil {
		return err
	}
	tmp := s.opts.State + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.opts.State)
}

// AgentRemover is a Provisioner that keeps something for a service agent
// beside its Connect workers (the worker's metadata alias), removed by a
// reset once no Connect cluster runs as the agent (#2401).
type AgentRemover interface {
	RemoveAgent(ctx context.Context, email string) error
}

// ResetProject deletes every cluster of project ("" every project), as
// `cloudburrow reset` does: its brokers, their Services, volumes and
// disks; its Connect clusters' workers, their Services and internal
// topics, and their connectors; its schema registries; its operations.
// Another project's Connect cluster on a cluster that goes is DETACHED
// and its workers stopped, as when the cluster is deleted (#2401).
func (s *Server) ResetProject(ctx context.Context, project string) error {
	in := func(name string) bool { return project == "" || strings.HasPrefix(name, "projects/"+project+"/") }
	s.mu.Lock()
	var gone []Spec
	reset := map[string]bool{}
	for name, r := range s.clusters {
		if !in(name) {
			continue
		}
		if r.admin != nil {
			r.admin.close()
			r.admin = nil
		}
		gone = append(gone, r.Spec)
		// An update growing the cluster runs the brokers it adds too.
		if r.PendingSpec != nil && r.PendingSpec.Count() > r.Spec.Count() {
			gone = append(gone, *r.PendingSpec)
		}
		reset[name] = true
		s.notifyLocked(name, r.Spec, nil)
		delete(s.clusters, name)
		delete(s.trust, name)
		delete(s.keyBlocked, name)
		delete(s.logins, name)
	}
	type goneWorkers struct {
		spec   ConnectSpec
		topics bool // the internal topics are deleted: their cluster stays
	}
	var workers []goneWorkers
	for name, r := range s.connect {
		switch {
		case in(name):
			workers = append(workers, goneWorkers{r.Spec, !reset[r.Spec.Kafka.Cluster] && r.C.GetState() != connectDetached})
			delete(s.connect, name)
			for n := range s.connectors {
				if strings.HasPrefix(n, name+"/connectors/") {
					delete(s.connectors, n)
				}
			}
		case reset[r.C.GetKafkaCluster()] && r.C.GetState() != connectDetached:
			r.C.State = connectDetached
			r.C.UpdateTime = timestamppb.New(s.now())
			r.restAddr = ""
			workers = append(workers, goneWorkers{spec: r.Spec})
		}
	}
	for n, op := range s.ops {
		if in(n) {
			delete(s.ops, n)
			md := &mkpb.OperationMetadata{}
			_ = op.Op.GetMetadata().UnmarshalTo(md)
			if s.busy[md.GetTarget()] == n {
				delete(s.busy, md.GetTarget())
			}
		}
	}
	// The service agents no Connect cluster left runs as.
	agents := map[string]bool{}
	for _, w := range workers {
		if a := w.spec.Kafka.Agent; a != "" {
			agents[a] = true
		}
	}
	for _, r := range s.connect {
		if r.C.GetState() != connectDetached {
			delete(agents, r.Spec.Kafka.Agent)
		}
	}
	err := s.saveLocked()
	s.mu.Unlock()
	if rerr := s.registry.ResetProject(project); rerr != nil && err == nil {
		err = rerr
	}
	// The workers before their brokers, which they would otherwise fail
	// against while they stop.
	if s.opts.ConnectProvisioner != nil {
		for _, w := range workers {
			var rerr error
			if w.topics {
				rerr = s.removeConnect(ctx, w.spec)
			} else {
				rerr = s.opts.ConnectProvisioner.RemoveConnect(ctx, w.spec)
			}
			if rerr != nil && err == nil {
				err = fmt.Errorf("remove the Connect cluster %s's workers: %w", w.spec.ConnectCluster, rerr)
			}
		}
		if ar, ok := s.opts.ConnectProvisioner.(AgentRemover); ok {
			for a := range agents {
				if rerr := ar.RemoveAgent(ctx, a); rerr != nil && err == nil {
					err = rerr
				}
			}
		}
	}
	if s.opts.Provisioner != nil {
		for _, spec := range gone {
			if rerr := s.opts.Provisioner.Remove(ctx, spec); rerr != nil && err == nil {
				err = fmt.Errorf("remove the cluster %s's brokers: %w", spec.Cluster, rerr)
			}
		}
	}
	return err
}

// removeBrokersLater removes the brokers an operation or a restart ran
// for a cluster a reset forgot meanwhile (#2401). s.mu is held.
func (s *Server) removeBrokersLater(spec Spec) {
	if s.opts.Provisioner == nil {
		return
	}
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		_ = s.opts.Provisioner.Remove(ctx, spec)
	}()
}

// removeWorkersLater removes the workers an operation or a restart ran
// for a Connect cluster a reset forgot meanwhile (#2401). s.mu is held.
func (s *Server) removeWorkersLater(spec ConnectSpec) {
	if s.opts.ConnectProvisioner == nil {
		return
	}
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		_ = s.opts.ConnectProvisioner.RemoveConnect(ctx, spec)
	}()
}

// serviceAgent is the Managed Kafka Service Agent of project,
// service-NUMBER@gcp-sa-managedkafka.iam.gserviceaccount.com, as Service
// Usage's generateServiceIdentity names it (serviceusage.ServiceAgent; a
// service package does not import another's, docs/architecture.md §3).
func serviceAgent(project string) string {
	return fmt.Sprintf("service-%d@gcp-sa-managedkafka.iam.gserviceaccount.com", resource.ProjectNumber(project))
}
