// Package alloydb serves AlloyDB for PostgreSQL (alloydb.googleapis.com
// v1, #2191): clusters, instances (a primary and read pools), backups
// (on-demand, automated and continuous, with point-in-time recovery),
// users, databases, supported database flags, connection information and
// the client certificates the AlloyDB connectors and the Auth Proxy ask
// for, with the server-side proxy those connectors dial on port 5433.
//
// Each instance is a PostgreSQL server of the cluster's major version
// that an Engine runs (in the instance's Kubernetes cluster, as Cloud
// SQL's created instances are): a read pool is a streaming replica of its
// cluster's primary. AlloyDB Omni, Google's own image of the engine, is
// not used: its use is governed by licence terms
// (cloud.google.com/terms/alloydb-omni-marketplace-terms) that CloudBurrow
// cannot accept for the user, so the engine is the PostgreSQL of the same
// major version, and docs/alloydb.md lists what differs.
//
// As Google documents it (docs.cloud.google.com/alloydb/docs, read
// 2026-11-23):
//
//   - a cluster holds one primary instance and any number of read pool
//     instances; a read pool has 1 to 20 nodes (instance-overview);
//   - cluster, instance and backup IDs are RFC 1035 labels: lower-case
//     letters, digits and hyphens, starting with a letter, at most 63
//     characters (the proto and gcloud's reference);
//   - a cluster with instances is deleted only with force, which deletes
//     them too (DeleteClusterRequest.force);
//   - continuous backup and recovery is on by default with a 14-day
//     window, 1 to 35 days (ContinuousBackupConfig);
//   - restoring a backup or a point in time makes a new cluster, without
//     instances, whose primary has the restored data (backup/restore).
//
// What the docs leave unsaid is marked UNVERIFIED where it is decided.
// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest.)
package alloydb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// ServerSpec is one instance's PostgreSQL server, as the Engine runs it.
type ServerSpec struct {
	// Server names the server: a DNS label, unique in the CloudBurrow
	// instance (serverName).
	Server string
	// Version is the cluster's database version, such as POSTGRES_16.
	Version string
	// Flags are the instance's database flags, by PostgreSQL's names.
	Flags map[string]string
	// ReplicaOf is the primary's Server for a read pool, "" for a primary.
	ReplicaOf string
	// PITR archives the server's WAL, for continuous backup.
	PITR bool
	// Password is the postgres user's password (the cluster's initial
	// user), "" for none.
	Password string
	// Epoch, for a replica, rebuilds its data from ReplicaOf when it
	// differs from the one it was last built at: a switchover's former
	// primary, and the replicas that follow it.
	Epoch int64
	// Pooler, when not nil, runs the managed connection pooler beside the
	// server, with these PgBouncer settings.
	Pooler map[string]string
	// Omni, when it records who accepted the AlloyDB Omni terms, runs the
	// server on Google's AlloyDB Omni image of Version (#2207); nil runs
	// PostgreSQL.
	Omni *OmniAcceptance
	// OracleFDW, when it records who accepted Oracle Instant Client's
	// terms, runs the server on an image with oracle_fdw built against
	// Instant Client (#2316); nil leaves oracle_fdw not available.
	OracleFDW *OracleAcceptance
	// Project and Location are the instance's, for the URLs its
	// google_ml_integration infers (#2285).
	Project, Location string
	// CPUs is the instance's machine_config.cpu_count: google_ml_integration
	// retrains proxy models periodically only with 32 or more (#2289).
	CPUs int32
	// Encrypted is set for a server of a cluster with a customer-managed
	// key (#2313): its volume is kept encrypted with DataKey, a 256-bit
	// key derived from the cluster's data key, which Cloud KMS unwraps. An
	// Engine refuses an encrypted server without its key, and never makes
	// its volume in the clear.
	Encrypted bool
	DataKey   []byte
	// OutboundPublicIP is whether the server's own connections (dblink,
	// postgres_fdw, a subscription) may leave for any address: its
	// instance has outbound public IP (#2573, outbound.go). Without it they
	// reach only the cluster's network and Google's services.
	OutboundPublicIP bool
	// ActivityQuerySize, when not 0, is the server's
	// track_activity_query_size: advanced query insights' query length
	// (#2353), how much of each connection's query pg_stat_activity
	// keeps for the Active queries view.
	ActivityQuerySize int
}

// Egress is an Engine that sets a running server's own outbound
// connections apart from Start (#2573): open when its instance has
// outbound public IP, as ServerSpec.OutboundPublicIP; Start applies the
// spec's too.
type Egress interface {
	SetOutbound(ctx context.Context, server string, open bool) error
}

// Engine runs the instances' PostgreSQL servers. Every method may take
// minutes; none is called with the server's lock held.
type Engine interface {
	// Start runs spec's server, or applies spec to it, and returns once it
	// answers.
	Start(ctx context.Context, spec ServerSpec) error
	// Stop shuts the server down, keeping its data.
	Stop(ctx context.Context, server string) error
	// Restart restarts the server.
	Restart(ctx context.Context, server string) error
	// Remove deletes the server and its data.
	Remove(ctx context.Context, server string) error
	// Addr is the host address the server's PostgreSQL answers on, "" while
	// it does not serve.
	Addr(server string) string
	// Dump writes the server's databases into dir; Load replaces them with
	// those dumped in dir.
	Dump(ctx context.Context, server, dir string) error
	Load(ctx context.Context, server, dir string) error
	// PITRBase takes a base backup for point-in-time recovery: the
	// server can be recovered to any time after it.
	PITRBase(ctx context.Context, server string) error
	// RecoverTo dumps, into dir, the server's databases as they were at at.
	RecoverTo(ctx context.Context, server string, at time.Time, dir string) error
	// Promote ends a replica's recovery: it then takes writes. Start, with
	// its spec's ReplicaOf "", follows to keep it so.
	Promote(ctx context.Context, server string) error
	// PoolerAddr is the host address the server's managed connection
	// pooler answers on (the connectors' pool when connectors), "" while
	// it has none.
	PoolerAddr(server string, connectors bool) string
}

// Options are the server's collaborators.
type Options struct {
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Engine runs the servers; nil refuses instances with FAILED_PRECONDITION.
	Engine Engine
	// BackupsDir keeps the backups' dumps; "" keeps none (backups are
	// refused).
	BackupsDir string
	// ConnectorHost is the address the connectors dial (port 5433), which
	// GetConnectionInfo returns as each instance's IP address.
	ConnectorHost string
	// IAMToken resolves an OAuth 2.0 access token minted by this instance
	// to its principal's email; nil knows none.
	IAMToken func(token string) (email string, ok bool)
	// AdminUser and AdminPassword are CloudBurrow's management role on
	// every server (#2208, components.AlloyDBAdminUser), which the API
	// signs in as: every TCP sign-in is checked by password. An IAM
	// user's role has a password derived from AdminPassword, which the
	// connectors' server-side proxy signs in with once it has checked the
	// connection's token.
	AdminUser, AdminPassword string
	// InstanceAddresses are the addresses instances take for their own,
	// in order (DefaultInstanceAddresses); those the host does not have
	// are skipped. With none, every instance has ConnectorHost.
	InstanceAddresses []string
	// Ports, for tests, move the instance addresses' ports.
	Ports *ListenPorts
	// InstancePorts are the ports the instances with no address of their
	// own take for their 5432 and 6432 at the shared address, in order
	// (hostports.go); with none, the system picks them.
	InstancePorts []int
	// Transfers and Objects run ExportCluster and ImportCluster; nil
	// refuses them with FAILED_PRECONDITION.
	Transfers Transfers
	Objects   Objects
	// Logf logs background failures; nil discards them.
	Logf func(format string, args ...any)
	// KeyCheckEvery is how often RunKeyChecks checks the customer-managed
	// keys (#2313); 0 is DefaultKeyCheckEvery.
	KeyCheckEvery time.Duration
	// Networks are Compute Engine's networks (nil when it is not served):
	// an instance of a cluster whose network has a private services
	// access range takes its private IP from it (#2448, privateip.go).
	Networks func() Networks
}

// Server serves google.cloud.alloydb.v1.AlloyDBAdmin.
type Server struct {
	alloydbpb.UnimplementedAlloyDBAdminServer

	opts  Options
	state string

	mu       sync.Mutex
	clusters map[string]*alloydbpb.Cluster
	// listen are the host addresses of the instances whose ip_address is
	// a private IP of a private services access range, by instance name
	// (#2448): their own loopback address, or the shared one.
	listen    map[string]string
	instances map[string]*alloydbpb.Instance
	backups   map[string]*alloydbpb.Backup
	users     map[string]*alloydbpb.User
	ops       map[string]*longrunningpb.Operation
	// requests are the operations of the request IDs already seen.
	requests map[string]string
	// restores are the dump directories a restored cluster's primary is
	// loaded from when it is created, by cluster name.
	restores map[string]string
	// passwords are the clusters' initial users' passwords, by cluster.
	passwords map[string]string
	// versions are the API versions (v1alpha, v1beta) an operation was
	// started through, by operation name; v1 is not recorded.
	versions map[string]string
	// lastAuto is each cluster's last automated backup time.
	lastAuto map[string]time.Time
	// epochs are the rebuild epochs of replicas a switchover rebuilt, by
	// instance name (ServerSpec.Epoch).
	epochs map[string]int64
	// bases are the times of each cluster's first continuous backup base
	// on its current primary: the earliest it can be recovered to.
	bases map[string]time.Time
	// omni are the acceptances of the AlloyDB Omni terms the clusters that
	// run Omni were created under, by cluster (#2207).
	omni map[string]*OmniAcceptance
	// omniTerms is the acceptance `up` was given for every new cluster;
	// nil accepts nothing.
	omniTerms *OmniAcceptance
	// oracle are the acceptances of Oracle Instant Client's terms the
	// clusters whose servers have oracle_fdw were created under, by
	// cluster, and oracleTerms `up`'s for every new cluster (#2316).
	oracle      map[string]*OracleAcceptance
	oracleTerms *OracleAcceptance
	// tel is the telemetry collector's state by instance (#2253), and
	// logSink where it sends the servers' log lines; telMu guards both.
	telMu   sync.Mutex
	tel     map[string]*telemetryState
	logSink func([]LogLine)
	// telLogs are how far each server's log was read while its instance
	// does not serve (an update's restart, a stop), by telemetry key, so
	// the collector reads on from there when it serves again (#2311).
	telLogs map[string]logPosition
	// auditSink is where it sends the servers' pgAudit records (#2278).
	auditSink func(AuditEntry)
	// autoscale are the read pools' autoscalers, by instance (#2278), and
	// signals the readings they act on; mu guards both.
	autoscale map[string]*autoscaleState
	signals   AutoscaleSignals
	// scales are the autoscaler's resizes running, with their instances;
	// a reset cancels and waits for them (#2405). mu guards it.
	scales map[*scaleRun]string
	// ml is the model gateway google_ml_integration calls (#2285), and
	// mlModels the models each server's databases registered, by server
	// and database; mu guards mlModels.
	ml       *mlGateway
	mlOnce   sync.Once
	mlModels map[string]map[string][]MLModel
	// mlKnown, set on a gateway of NewModelGateway's (#2420), decides
	// which servers it serves in place of the clusters' instances.
	mlKnown func(server string) bool
	// mlProxies are the proxy models' function types each server's
	// databases store (#2286), by server and database; mu guards it.
	mlProxies map[string]map[string][]string
	// userEvents are the users created, updated and deleted, for System
	// insights' events timeline (#2253).
	userEvents []UserEvent
	// bdr is each cluster's Backup and DR protection (#1524), and bdrAPI
	// the service that resolves its backups and data sources.
	bdr    map[string]*bdrState
	bdrAPI BackupDR
	// keys is Cloud KMS (#2313), nil until SetKeys; dataKeys are the data
	// keys sealed with customer-managed keys, by cluster or backup name
	// (and continuousKeyName, restoreKeyName); down are the clusters
	// stopped because their key cannot be used.
	keys     atomic.Pointer[cmek.Keys]
	dataKeys map[string]*dataKey
	down     map[string]*keyDown
	// vaultRestores are the Backup and DR backups or data sources whose
	// vault's key sealed the data a restored cluster's primary loads, by
	// cluster (#2313).
	vaultRestores map[string]string

	// turns are the read pools' turns among their nodes, by instance
	// (nodes.go).
	turns sync.Map

	ca *authority
	// conn is the listeners, once ServeConnector runs.
	conn *Connector
	// hostPorts are the ports of the instances with no address of their
	// own, their 5432's and 6432's, by instance (hostports.go).
	hostPorts map[string][]int
	// clients are the poolers' clients' addresses (poolerclients.go).
	clients poolerClients
	// work tracks the background operations, for Close.
	work sync.WaitGroup
}

// NewServer loads the records in state ("" keeps them in memory) and the
// connector's certificate authority from caPath ("" makes one in memory).
func NewServer(state, caPath string, opts Options) (*Server, error) {
	s := &Server{opts: opts, state: state}
	s.clear()
	if state != "" {
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	ca, err := loadOrCreateAuthority(caPath)
	if err != nil {
		return nil, fmt.Errorf("alloydb: the connectors' certificate authority: %w", err)
	}
	s.ca = ca
	return s, nil
}

func (s *Server) clear() {
	s.clusters = map[string]*alloydbpb.Cluster{}
	s.instances = map[string]*alloydbpb.Instance{}
	s.backups = map[string]*alloydbpb.Backup{}
	s.users = map[string]*alloydbpb.User{}
	s.ops = map[string]*longrunningpb.Operation{}
	s.requests = map[string]string{}
	s.restores = map[string]string{}
	s.passwords = map[string]string{}
	s.versions = map[string]string{}
	s.lastAuto = map[string]time.Time{}
	s.bases = map[string]time.Time{}
	s.epochs = map[string]int64{}
	s.omni = map[string]*OmniAcceptance{}
	s.oracle = map[string]*OracleAcceptance{}
	s.bdr = map[string]*bdrState{}
	s.dataKeys = map[string]*dataKey{}
	s.down = map[string]*keyDown{}
	s.vaultRestores = map[string]string{}
}

// Wait waits for the background operations started so far.
func (s *Server) Wait() { s.work.Wait() }

func (s *Server) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

func (s *Server) logf(format string, args ...any) {
	if s.opts.Logf != nil {
		s.opts.Logf(format, args...)
	}
}

var (
	projectRE  = regexp.MustCompile(`^projects/([^/]+)$`)
	parentRE   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)$`)
	clusterRE  = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/clusters/([^/]+)$`)
	instanceRE = regexp.MustCompile(`^(projects/([^/]+)/locations/([^/]+)/clusters/([^/]+))/instances/([^/]+)$`)
	userRE     = regexp.MustCompile(`^(projects/([^/]+)/locations/([^/]+)/clusters/([^/]+))/users/([^/]+)$`)
	backupRE   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/backups/([^/]+)$`)
	// idRE is a cluster's, instance's or backup's ID (RFC 1035).
	idRE = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// Locations are the regions AlloyDB answers ListLocations with: Google's
// regions (internal/locations). AlloyDB's own list is a subset that the
// locations page names; UNVERIFIED which regions it leaves out.
// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest.)
func Locations() []string { return locations.Regions }

func validLocation(loc string) bool {
	for _, r := range Locations() {
		if r == loc {
			return true
		}
	}
	return false
}

// checkParent is a parent's project and location; "-" (every location) is
// accepted where any is.
func checkParent(field, parent string, any bool) (string, string, error) {
	m := parentRE.FindStringSubmatch(parent)
	if m == nil {
		return "", "", apierror.InvalidArgument("%s %q must be projects/{project}/locations/{location}", field, parent)
	}
	if m[2] == "-" && any {
		return m[1], m[2], nil
	}
	if !validLocation(m[2]) {
		return "", "", apierror.InvalidArgument("location %q is not an AlloyDB location", m[2])
	}
	return m[1], m[2], nil
}

func checkID(kind, id string) error {
	if !idRE.MatchString(id) {
		return apierror.InvalidArgument("%s ID %q must be 1 to 63 lower-case letters, digits or hyphens, starting with a letter and not ending with a hyphen", kind, id)
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newUID() string {
	b := randomHex(16)
	return b[:8] + "-" + b[8:12] + "-" + b[12:16] + "-" + b[16:20] + "-" + b[20:32]
}

func clone[T proto.Message](m T) T { return proto.Clone(m).(T) }

func etag() string { return randomHex(8) }

// serverName is an instance's server: "alloydb-" and a hash of its full
// name, a DNS label of 20 characters, whatever the IDs' lengths.
func serverName(instance string) string {
	h := sha256.Sum256([]byte(instance))
	return "alloydb-" + hex.EncodeToString(h[:6])
}

// ServerOf is instance's server name (the Engine's), for the console.
func ServerOf(instance string) string { return serverName(instance) }

func sortedKeys[V any](m map[string]V, prefix string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func listPage[T proto.Message](scope, filter, orderBy string, items []T, token string, size int32) ([]T, string, error) {
	out, next, err := aipfilter.ListPage(scope+"|"+filter+"|"+orderBy, filter, orderBy, items, token, int(size))
	if err != nil {
		return nil, "", apierror.InvalidArgument("%v", err)
	}
	return out, next, nil
}

// inLocation is whether name is in parent, where parent's location may be
// "-".
func inLocation(name, parent string) bool {
	if strings.HasSuffix(parent, "/locations/-") {
		project := strings.TrimSuffix(parent, "/locations/-")
		return strings.HasPrefix(name, project+"/locations/")
	}
	return strings.HasPrefix(name, parent+"/")
}

// ---- operations ----

// startOp records a running operation in location for target; the caller
// holds mu.
func (s *Server) startOp(location, verb, target, requestID string) (*longrunningpb.Operation, error) {
	now := timestamppb.New(s.now())
	md, err := anypb.New(&alloydbpb.OperationMetadata{CreateTime: now, Target: target, Verb: verb, ApiVersion: "v1"})
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	op := &longrunningpb.Operation{Name: location + "/operations/operation-" + randomHex(12), Metadata: md}
	s.ops[op.Name] = op
	if requestID != "" {
		s.requests[requestID] = op.Name
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(op), nil
}

// finishOp ends operation name with resp, or with err; the caller holds
// mu.
func (s *Server) finishOp(name string, resp proto.Message, err error) {
	op, ok := s.ops[name]
	if !ok {
		return
	}
	var md alloydbpb.OperationMetadata
	if op.GetMetadata().UnmarshalTo(&md) == nil {
		md.EndTime = timestamppb.New(s.now())
		if a, e := anypb.New(&md); e == nil {
			op.Metadata = a
		}
	}
	op.Done = true
	if err != nil {
		op.Result = &longrunningpb.Operation_Error{Error: opStatus(err)}
	} else {
		if resp == nil {
			resp = &alloydbpb.OperationMetadata{}
		}
		a, e := anypb.New(resp)
		if e != nil {
			op.Result = &longrunningpb.Operation_Error{Error: opStatus(e)}
		} else {
			op.Result = &longrunningpb.Operation_Response{Response: a}
		}
	}
	if e := s.save(); e != nil {
		s.logf("alloydb: saving the state: %v", e)
	}
}

// opStatus is err as an operation's google.rpc.Status. A failure with no
// status of its own (a server that did not start, a dump that failed) is
// Internal, and says what failed, as Google's operation errors do, rather
// than a bare "internal error" (#3331, as Database Migration Service's
// jobs do since #2257); every other code keeps its message and details.
func opStatus(err error) *spb.Status {
	e := apierror.From(err)
	st := e.GRPCStatus().Proto()
	if e.Code == codes.Internal && e.Cause != nil {
		if st.Message == internalMessage {
			st.Message = e.Cause.Error()
		} else {
			st.Message += ": " + e.Cause.Error()
		}
	}
	return st
}

// internalMessage is apierror.From's message for an error with no status.
const internalMessage = "internal error"

// replay is the operation an earlier request with requestID returned, so a
// retried request is not applied twice (AIP-155); the caller holds mu.
func (s *Server) replay(requestID string) (*longrunningpb.Operation, bool) {
	if requestID == "" {
		return nil, false
	}
	if name, ok := s.requests[requestID]; ok {
		if op, ok := s.ops[name]; ok {
			return clone(op), true
		}
	}
	return nil, false
}

// background runs work for operation op outside the lock; finish is
// called with the lock held, with work's error, and returns the
// operation's response.
func (s *Server) background(op string, work func(ctx context.Context) error, finish func(err error) (proto.Message, error)) {
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		err := work(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		resp, ferr := finish(err)
		if err == nil {
			err = ferr
		}
		if err != nil {
			s.logf("alloydb: operation %s: %v", op, err)
		}
		s.finishOp(op, resp, err)
	}()
}

// doneOp records an operation that is done at once, with resp; the caller
// holds mu.
func (s *Server) doneOp(location, verb, target, requestID string, resp proto.Message) (*longrunningpb.Operation, error) {
	op, err := s.startOp(location, verb, target, requestID)
	if err != nil {
		return nil, err
	}
	s.finishOp(op.Name, resp, nil)
	return clone(s.ops[op.Name]), nil
}

// validateOnly is the answer to a request with validate_only set: an
// operation that is done, with no response, which is not recorded.
// UNVERIFIED: what Google's operation for a validated request holds.
// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest.)
func (s *Server) validateOnly(location, verb, target string) *longrunningpb.Operation {
	now := timestamppb.New(s.now())
	md, _ := anypb.New(&alloydbpb.OperationMetadata{CreateTime: now, EndTime: now, Target: target, Verb: verb, ApiVersion: "v1"})
	return &longrunningpb.Operation{Name: location + "/operations/operation-" + randomHex(12), Done: true, Metadata: md}
}

// ---- persistence ----

type diskState struct {
	Clusters  []json.RawMessage    `json:"clusters,omitempty"`
	Instances []json.RawMessage    `json:"instances,omitempty"`
	Backups   []json.RawMessage    `json:"backups,omitempty"`
	Users     []json.RawMessage    `json:"users,omitempty"`
	Ops       []json.RawMessage    `json:"ops,omitempty"`
	Requests  map[string]string    `json:"requests,omitempty"`
	Restores  map[string]string    `json:"restores,omitempty"`
	Passwords map[string]string    `json:"passwords,omitempty"`
	Versions  map[string]string    `json:"versions,omitempty"`
	LastAuto  map[string]time.Time `json:"lastAuto,omitempty"`
	Bases     map[string]time.Time `json:"bases,omitempty"`
	Epochs    map[string]int64     `json:"epochs,omitempty"`
	// Omni is read by `cloudburrow status` too (cmd/cloudburrow).
	Omni map[string]*OmniAcceptance `json:"omni,omitempty"`
	// Oracle is read by `cloudburrow status` too (#2316).
	Oracle        map[string]*OracleAcceptance `json:"oracle,omitempty"`
	BackupDR      map[string]*bdrState         `json:"backupdr,omitempty"`
	DataKeys      map[string]*dataKey          `json:"dataKeys,omitempty"`
	KeyDown       map[string]*keyDown          `json:"keyDown,omitempty"`
	VaultRestores map[string]string            `json:"vaultRestores,omitempty"`
	// Autoscale are the read pools' autoscalers (#2278).
	Autoscale map[string]*autoscaleState `json:"autoscale,omitempty"`
	// MLModels are the servers' registered models (#2285).
	MLModels map[string]map[string][]MLModel `json:"mlModels,omitempty"`
	// MLProxies are the servers' proxy models' function types (#2286).
	MLProxies map[string]map[string][]string `json:"mlProxies,omitempty"`
	// ObservabilityBeta are the instances' v1beta-only
	// observability_config fields (track_client_address,
	// assistive_experiences_enabled), which protojson leaves out of
	// Instances: their wire bytes, by instance name (#2353).
	ObservabilityBeta map[string][]byte `json:"observabilityBeta,omitempty"`
	// HostPorts are the instances' ports of their own (#2386).
	HostPorts map[string][]int `json:"hostPorts,omitempty"`
}

func marshalAll[T proto.Message](m map[string]T) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for _, k := range sortedKeys(m, "") {
		b, err := protojson.Marshal(m[k])
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func unmarshalAll[T proto.Message](raw []json.RawMessage, mk func() T, name func(T) string, into map[string]T) error {
	for _, b := range raw {
		m := mk()
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, m); err != nil {
			return err
		}
		into[name(m)] = m
	}
	return nil
}

// save writes the records; the caller holds mu.
func (s *Server) save() error {
	s.syncHostPorts()
	if s.state == "" {
		return nil
	}
	var st diskState
	var err error
	if st.Clusters, err = marshalAll(s.clusters); err != nil {
		return err
	}
	if st.Instances, err = marshalAll(s.instances); err != nil {
		return err
	}
	if st.Backups, err = marshalAll(s.backups); err != nil {
		return err
	}
	if st.Users, err = marshalAll(s.users); err != nil {
		return err
	}
	if st.Ops, err = marshalAll(s.ops); err != nil {
		return err
	}
	st.Requests, st.Restores, st.Passwords, st.Versions, st.LastAuto, st.Bases = s.requests, s.restores, s.passwords, s.versions, s.lastAuto, s.bases
	st.Epochs = s.epochs
	st.Omni = s.omni
	st.Oracle = s.oracle
	st.BackupDR = s.bdr
	st.Autoscale = s.autoscale
	s.pruneMLModelsLocked()
	st.MLModels = s.mlModels
	st.MLProxies = s.mlProxies
	st.DataKeys, st.KeyDown, st.VaultRestores = s.dataKeys, s.down, s.vaultRestores
	for k, in := range s.instances {
		if o := in.GetObservabilityConfig(); o == nil {
			continue
		} else if u := o.ProtoReflect().GetUnknown(); len(u) > 0 {
			if st.ObservabilityBeta == nil {
				st.ObservabilityBeta = map[string][]byte{}
			}
			st.ObservabilityBeta[k] = append([]byte(nil), u...)
		}
	}
	st.HostPorts = s.hostPorts
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.state), 0o700); err != nil {
		return err
	}
	tmp := s.state + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.state)
}

func (s *Server) load() error {
	b, err := os.ReadFile(s.state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st diskState
	if err := json.Unmarshal(b, &st); err != nil {
		return fmt.Errorf("alloydb state %s: %w", s.state, err)
	}
	errs := []error{
		unmarshalAll(st.Clusters, func() *alloydbpb.Cluster { return &alloydbpb.Cluster{} }, (*alloydbpb.Cluster).GetName, s.clusters),
		unmarshalAll(st.Instances, func() *alloydbpb.Instance { return &alloydbpb.Instance{} }, (*alloydbpb.Instance).GetName, s.instances),
		unmarshalAll(st.Backups, func() *alloydbpb.Backup { return &alloydbpb.Backup{} }, (*alloydbpb.Backup).GetName, s.backups),
		unmarshalAll(st.Users, func() *alloydbpb.User { return &alloydbpb.User{} }, (*alloydbpb.User).GetName, s.users),
		unmarshalAll(st.Ops, func() *longrunningpb.Operation { return &longrunningpb.Operation{} }, (*longrunningpb.Operation).GetName, s.ops),
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("alloydb state %s: %w", s.state, err)
	}
	for k, u := range st.ObservabilityBeta {
		if in := s.instances[k]; in != nil && in.GetObservabilityConfig() != nil {
			in.GetObservabilityConfig().ProtoReflect().SetUnknown(u)
		}
	}
	for k, v := range st.Requests {
		s.requests[k] = v
	}
	if len(st.HostPorts) > 0 {
		s.hostPorts = st.HostPorts
	}
	for k, v := range st.Restores {
		s.restores[k] = v
	}
	for k, v := range st.Passwords {
		s.passwords[k] = v
	}
	for k, v := range st.Versions {
		s.versions[k] = v
	}
	for k, v := range st.LastAuto {
		s.lastAuto[k] = v
	}
	for k, v := range st.Bases {
		s.bases[k] = v
	}
	for k, v := range st.Epochs {
		s.epochs[k] = v
	}
	for k, v := range st.Omni {
		s.omni[k] = v
	}
	for k, v := range st.Oracle {
		s.oracle[k] = v
	}
	for k, v := range st.BackupDR {
		s.bdr[k] = v
	}
	if len(st.MLModels) > 0 {
		s.mlModels = st.MLModels
	}
	if len(st.MLProxies) > 0 {
		s.mlProxies = st.MLProxies
	}
	for k, v := range st.Autoscale {
		if s.autoscale == nil {
			s.autoscale = map[string]*autoscaleState{}
		}
		s.autoscale[k] = v
	}
	for k, v := range st.DataKeys {
		s.dataKeys[k] = v
	}
	for k, v := range st.KeyDown {
		s.down[k] = v
	}
	for k, v := range st.VaultRestores {
		s.vaultRestores[k] = v
	}
	// An operation a restart interrupted ends in error, and its resource
	// is left as it was recorded. UNVERIFIED: Google's operations survive
	// its restarts.
	// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest.)
	for name, op := range s.ops {
		if !op.GetDone() {
			s.finishOp(name, nil, apierror.Aborted("the operation was interrupted by a restart of CloudBurrow"))
		}
	}
	return nil
}

// Servers are the servers of every recorded instance, which an `up`
// keeps; the Engine prunes the others.
func (s *Server) Servers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, in := range s.instances {
		out = append(out, serversOf(in)...)
	}
	sort.Strings(out)
	return out
}

// Resume starts the servers of the recorded instances that should run, as
// an `up` of a persistent CloudBurrow instance does.
func (s *Server) Resume(ctx context.Context) {
	s.mu.Lock()
	type job struct {
		name, cluster string
		spec          ServerSpec
	}
	var primaries, secondaries, pools []job
	for _, name := range sortedKeys(s.instances, "") {
		in := s.instances[name]
		cluster := instanceRE.FindStringSubmatch(name)[1]
		if in.GetActivationPolicy() == alloydbpb.Instance_NEVER || s.down[cluster] != nil {
			// A cluster its key stopped starts when the key can be used
			// (CheckKeys).
			continue
		}
		spec, err := s.specOf(in)
		if err != nil {
			s.logf("alloydb: resuming instance %s: %v", name, err)
			continue
		}
		switch in.GetInstanceType() {
		case alloydbpb.Instance_READ_POOL:
			// Each node's server (nodes.go).
			for i, srv := range serversOf(in) {
				sp := spec
				sp.Server = srv
				pools = append(pools, job{fmt.Sprintf("%s (node %d)", name, i), cluster, sp})
			}
		case alloydbpb.Instance_SECONDARY:
			secondaries = append(secondaries, job{name, cluster, spec})
		default:
			primaries = append(primaries, job{name, cluster, spec})
		}
	}
	s.mu.Unlock()
	if s.opts.Engine == nil {
		return
	}
	for _, j := range append(append(primaries, secondaries...), pools...) {
		if err := s.opts.Engine.Start(ctx, j.spec); err != nil {
			s.logf("alloydb: resuming instance %s: %v", j.name, err)
			continue
		}
		if !j.spec.PITR || j.spec.ReplicaOf != "" {
			continue
		}
		if err := s.takeBase(ctx, j.cluster, j.spec.Server, false); err != nil {
			s.logf("alloydb: the continuous backup base of %s: %v", j.name, err)
		}
	}
}

// resetPoll is how often a reset looks whether the operations it waits
// for are done.
var resetPoll = 200 * time.Millisecond

// ResetProject deletes project's records and servers; "" deletes
// everything. An operation still running in the project is waited for
// first, so the nodes it starts are removed too (#2401).
func (s *Server) ResetProject(ctx context.Context, project string) error {
	prefix := "projects/" + project + "/"
	if project == "" {
		prefix = ""
	}
	// An autoscaler resize still running is cancelled and waited for,
	// so it starts no node after the reset; the nodes it was to remove
	// are removed with the others (#2405).
	var extra []string
	s.mu.Lock()
	var scales []*scaleRun
	for r, k := range s.scales {
		if strings.HasPrefix(k, prefix) {
			r.cancel()
			scales = append(scales, r)
			extra = append(extra, r.removed...)
		}
	}
	s.mu.Unlock()
	for _, r := range scales {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.done:
		}
	}
	for {
		s.mu.Lock()
		running := false
		for k, op := range s.ops {
			running = running || strings.HasPrefix(k, prefix) && !op.GetDone()
		}
		if !running {
			break // locked
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(resetPoll):
		}
	}
	servers := extra
	for k := range s.instances {
		if strings.HasPrefix(k, prefix) {
			servers = append(servers, serversOf(s.instances[k])...)
			s.releaseAddress(s.instances[k])
			delete(s.instances, k)
			delete(s.autoscale, k)
		}
	}
	for _, m := range []map[string]*alloydbpb.Cluster{s.clusters} {
		for k := range m {
			if strings.HasPrefix(k, prefix) {
				delete(m, k)
				delete(s.restores, k)
				delete(s.passwords, k)
				delete(s.lastAuto, k)
				delete(s.bases, k)
				delete(s.omni, k)
				delete(s.oracle, k)
				s.forgetKeys(k)
			}
		}
	}
	var dirs []string
	for k := range s.backups {
		if strings.HasPrefix(k, prefix) {
			dirs = append(dirs, s.backupDir(s.backups[k]))
			delete(s.backups, k)
			delete(s.passwords, k)
			delete(s.dataKeys, k)
		}
	}
	for k := range s.users {
		if strings.HasPrefix(k, prefix) {
			delete(s.users, k)
		}
	}
	for k := range s.ops {
		if strings.HasPrefix(k, prefix) {
			delete(s.ops, k)
			delete(s.versions, k)
		}
	}
	err := s.save()
	s.mu.Unlock()
	for _, d := range dirs {
		if d != "" {
			_ = os.RemoveAll(d)
		}
	}
	if s.opts.Engine != nil {
		for _, srv := range servers {
			if e := s.opts.Engine.Remove(ctx, srv); e != nil {
				err = errors.Join(err, e)
			}
		}
	}
	return err
}

// Operation returns a copy of the operation called name, for the console,
// which waits on what it started.
func (s *Server) Operation(name string) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.ops[name]
	if !ok {
		return nil, apierror.NotFound("operation %q was not found", name)
	}
	return clone(op), nil
}
