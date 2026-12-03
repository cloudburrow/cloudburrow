// Package spannerfront answers the Spanner instance updates the Spanner
// emulator refuses (#1461), in the call front beside it (internal/callfront).
//
// The emulator keeps its instances, but answers UpdateInstance
// UNIMPLEMENTED, so the Terraform provider cannot change a
// google_spanner_instance and gcloud cannot run `spanner instances update`.
// The front serves UpdateInstance itself, over gRPC and over the admin REST
// API, for the fields an emulator instance can carry faithfully: its display
// name, its compute capacity (node_count or processing_units) and its
// labels. The emulator's capacity was never more than a number on the
// instance: it serves every instance the same. The front keeps those
// changes, in memory as the emulator keeps its instances, and lays them over
// the emulator's own answer to GetInstance and ListInstances; DeleteInstance
// passes to the emulator and drops them.
//
// The edition, the default backup schedule type and the autoscaling
// configuration are kept the same way, and checked as Google documents
// them (editions.go, #1949). A move to another configuration is
// MoveInstance (configs.go).
//
// Since #1498 the front also serves what the emulator does not keep:
// backups and restores (backups.go), backup schedules (schedules.go),
// Google's and custom instance configurations and partition updates
// (configs.go), database roles and the operation listings (roles.go), over
// gRPC and REST (restroutes.go).
package spannerfront

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/frontstate"
	"github.com/cloudburrow/cloudburrow/internal/grpchttp"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
)

const instanceService = "/google.spanner.admin.instance.v1.InstanceAdmin/"

// claimed are the InstanceAdmin methods the front answers.
var claimed = map[string]bool{"GetInstance": true, "ListInstances": true, "UpdateInstance": true, "DeleteInstance": true, "CreateInstance": true,
	"GetInstanceConfig": true, "ListInstanceConfigs": true, "CreateInstanceConfig": true, "UpdateInstanceConfig": true,
	"DeleteInstanceConfig": true, "ListInstanceConfigOperations": true, "MoveInstance": true,
	"CreateInstancePartition": true, "GetInstancePartition": true, "ListInstancePartitions": true, "UpdateInstancePartition": true, "DeleteInstancePartition": true}

var instanceNameRe = regexp.MustCompile(`^projects/[^/]+/instances/[^/]+$`)

// Instances answers the instance calls Claims claims, over gRPC and REST.
type Instances struct {
	instancepb.UnimplementedInstanceAdminServer
	longrunningpb.UnimplementedOperationsServer

	emu    instancepb.InstanceAdminClient
	emuDB  databasepb.DatabaseAdminClient
	emuOps longrunningpb.OperationsClient
	data   spannerpb.SpannerClient
	grpc   *grpc.Server
	now    func() time.Time

	mu sync.Mutex
	// changes are the fields an update set, per instance name: the
	// instance carries the values, and paths the fields they are.
	changes map[string]*change
	// ops are the update operations, done, for GetOperation: gcloud
	// polls one even when it is returned done. Their names, oldest first.
	ops     map[string]*longrunningpb.Operation
	opOrder []string
	// protected are the databases with drop protection on, by name.
	protected map[string]bool
	// policies are the IAM policies of instances and databases (iam.go).
	policies map[string]*iampolicy.Stored
	// backups are the backups taken (backups.go), by name; restored the
	// restore information of the databases restored from them.
	backups  map[string]*backup
	restored map[string]*databasepb.RestoreInfo
	// schedules are the backup schedules (schedules.go), by name.
	schedules map[string]*schedule
	// roleStmts are each database's role statements (roles.go).
	roleStmts map[string][]string
	// sessionRoles are the database roles sessions were created with
	// (creator_role), by session name (fgac.go, #2343).
	sessionRoles map[string]string
	// optimizers are each database's optimizer options and statistics
	// packages (optimizer2369.go).
	optimizers map[string]*dbOptimizer
	// stats are the query, read and transaction statistics, txns the
	// read-write transactions they follow, and schemas the schemas that
	// name the columns a transaction reads (#2388, sysstats2388.go)
	stats    *sysStats
	txns     *txnTracker
	schemaMu sync.Mutex
	schemas  map[string]cachedPlanSchema
	// leases are each database's placements' read_lease_regions, by
	// placement name in lower case (placements2346.go).
	leases map[string]map[string]string
	// placeTxns are the read-write transactions' placement statements
	// (placementdml2346.go); placementTables each database's placement
	// tables, cached.
	placeTxns       placementTxns
	placementTables placementTableCache
	// emuOpNames are the emulator's database operations, for listing.
	emuOpNames []string
	// configs are the custom instance configurations (configs.go), and
	// partitions the changes UpdateInstancePartition made.
	configs    map[string]*instancepb.InstanceConfig
	partitions map[string]*partitionChange
	// splitPoints are each database's unexpired split points
	// (splitpoints.go).
	splitPoints map[string][]*databasepb.SplitPoints
	// keys are the customer-managed keys (cmek.go, #1950), nil without
	// Cloud KMS; dbKeys the customer-managed databases' keys, by name.
	keys   *cmek.Keys
	dbKeys map[string]*dbKey

	// state is the front's state directory (state.go, #1514); nil keeps
	// the state in memory alone.
	state *frontstate.Store
	logf  func(string, ...any)
}

type change struct {
	inst  *instancepb.Instance
	paths map[string]bool
	at    time.Time
}

// New returns the front for the emulator whose gRPC port is at emulator.
func New(emulator string) (*Instances, error) { return newWith(emulator) }

// newWith is New with extra gRPC server options (tests). The server is
// served through ServeHTTP: grpchttp's, so Stop waits for every call's
// handler (#1804).
func newWith(emulator string, opts ...grpc.ServerOption) (*Instances, error) {
	// the emulator's lock waits come back with its answers
	// (sysstatslocks2388.go): read off every data call
	var s *Instances
	conn, err := grpc.NewClient(emulator, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return s.lockUnary(ctx, method, req, reply, cc, invoker, opts...)
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			return s.lockStream(ctx, desc, cc, method, streamer, opts...)
		}))
	if err != nil {
		return nil, err
	}
	s = &Instances{emu: instancepb.NewInstanceAdminClient(conn), emuDB: databasepb.NewDatabaseAdminClient(conn),
		emuOps: longrunningpb.NewOperationsClient(conn), data: spannerpb.NewSpannerClient(conn), now: func() time.Time { return time.Now().UTC() },
		changes: map[string]*change{}, ops: map[string]*longrunningpb.Operation{}, protected: map[string]bool{}, policies: map[string]*iampolicy.Stored{},
		backups: map[string]*backup{}, restored: map[string]*databasepb.RestoreInfo{}, schedules: map[string]*schedule{},
		roleStmts: map[string][]string{}, sessionRoles: map[string]string{}, optimizers: map[string]*dbOptimizer{}, leases: map[string]map[string]string{}, configs: map[string]*instancepb.InstanceConfig{}, partitions: map[string]*partitionChange{},
		splitPoints: map[string][]*databasepb.SplitPoints{}, dbKeys: map[string]*dbKey{},
		stats: newSysStats(), txns: newTxnTracker(), schemas: map[string]cachedPlanSchema{}}
	s.grpc = grpchttp.NewServer(append([]grpc.ServerOption{grpc.ChainUnaryInterceptor(s.persistAfter)}, opts...)...)
	instancepb.RegisterInstanceAdminServer(s.grpc, s)
	databasepb.RegisterDatabaseAdminServer(s.grpc, databases{s: s})
	longrunningpb.RegisterOperationsServer(s.grpc, s)
	spannerpb.RegisterSpannerServer(s.grpc, cacheData{s: s})
	go s.scheduleLoop()
	return s, nil
}

const getOperation = "/google.longrunning.Operations/GetOperation"

// GetOperation answers for the front's own operations, and passes any
// other to the emulator.
func (s *Instances) GetOperation(ctx context.Context, req *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	op, ok := s.ops[req.GetName()]
	s.mu.Unlock()
	if ok {
		return proto.Clone(op).(*longrunningpb.Operation), nil
	}
	return s.emuOps.GetOperation(ctx, req)
}

// ownOperation reports whether name is one of the front's operations.
func (s *Instances) ownOperation(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.ops[name]
	return ok
}

// Claims reports whether r is one of the instance calls the front answers.
func (s *Instances) Claims(r *http.Request) bool {
	if r.URL.Path == frontstate.ResetPath || r.URL.Path == iampolicy.RewriteMemberPath {
		return true
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
		if r.URL.Path == getOperation || r.URL.Path == fetchCacheUpdate {
			return true
		}
		if m, ok := strings.CutPrefix(r.URL.Path, dataService); ok && (m == "ExecuteSql" || m == "ExecuteStreamingSql" || m == "ExecuteBatchDml" || m == "PartitionQuery" ||
			m == "Read" || m == "StreamingRead" || m == "BeginTransaction" || m == "Commit" || m == "Rollback") {
			// For the query mode (querymode.go), the optimizer hints
			// (sysstatsdata2388.go) and the placement table rules
			// (placementdml2346.go): Read and StreamingRead for their
			// inline begin too.
			return true
		}
		if m, ok := strings.CutPrefix(r.URL.Path, dataService); ok && (m == "CreateSession" || m == "BatchCreateSessions") {
			// For the session's database role (fgac.go), once a database
			// has a role: one without can have no session with a role.
			return s.hasRoles() || s.hasDatabaseKeys()
		}
		if m, ok := strings.CutPrefix(r.URL.Path, dataService); ok && keyedDataMethods[m] {
			return s.hasDatabaseKeys() || s.fgacOn()
		}
		if m, ok := strings.CutPrefix(r.URL.Path, databaseService); ok {
			return databaseClaimed[m] || iamMethods[m]
		}
		m, ok := strings.CutPrefix(r.URL.Path, instanceService)
		return ok && (claimed[m] || iamMethods[m])
	}
	if r.URL.Path == SysStatsPath || claimsRESTQuery(r) || claimsRESTHinted(r) || claimsRESTData(r) || s.claimsRESTPlacement(r) {
		return true
	}
	if s.claimsRESTFGAC(r) {
		return true
	}
	if restDataDatabase(r) != "" {
		return s.restDataRefusal(r) != nil
	}
	if r.Method == http.MethodPost && restCacheUpdate.MatchString(r.URL.Path) {
		return true
	}
	if r.Method == http.MethodGet && s.ownOperation(strings.TrimPrefix(r.URL.Path, "/v1/")) {
		return true
	}
	if rt, _ := matchRoute(r); rt != nil {
		return true
	}
	if r.Method == http.MethodPost && restIAM.MatchString(r.URL.Path) {
		return true
	}
	_, ok := restCall(r)
	return ok
}

// Stop stops the gRPC server, once the HTTP server the front is served by
// has shut down, waiting for every call's handler, and the state it
// persists, until ctx ends (#1804).
func (s *Instances) Stop(ctx context.Context) error { return grpchttp.Stop(ctx, s.grpc) }

// ServeHTTP answers a call Claims claimed.
func (s *Instances) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == iampolicy.RewriteMemberPath {
		iampolicy.ServeRewriteMember(w, r, s.RewriteIAMMember)
		return
	}
	if r.URL.Path == frontstate.ResetPath {
		frontstate.ServeReset(w, r, func(project string) error {
			if project == "" {
				return s.ResetState()
			}
			return s.ResetProject(r.Context(), project)
		})
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
		s.grpc.ServeHTTP(w, r)
		return
	}
	// a refused data call is refused before its body is read
	if restDataDatabase(r) != "" && s.restDataRefusal(r) != nil {
		s.serveRESTDataRefusal(w, r)
		return
	}
	if restExecuteSQL.MatchString(r.URL.Path) && (claimsRESTQuery(r) || s.claimsRESTPlacement(r)) {
		s.serveRESTQuery(w, r)
		return
	}
	if claimsRESTHinted(r) || s.claimsRESTPlacement(r) {
		s.serveRESTHinted(w, r)
		return
	}
	if r.URL.Path == SysStatsPath {
		s.serveSysStats(w, r)
		return
	}
	if s.claimsRESTFGAC(r) {
		// a CMEK refusal first, as for any REST data call (cmekrest.go)
		if s.restDataRefusal(r) != nil {
			s.serveRESTDataRefusal(w, r)
			return
		}
		s.serveRESTFGAC(w, r)
		return
	}
	if claimsRESTData(r) {
		s.serveRESTData(w, r)
		return
	}
	if restDataDatabase(r) != "" {
		s.serveRESTDataRefusal(w, r)
		return
	}
	// The state is written as the call returns (state.go); a gRPC call's
	// before it is answered, by the server's interceptor.
	defer s.persist()
	if m := restCacheUpdate.FindStringSubmatch(r.URL.Path); m != nil && r.Method == http.MethodPost {
		s.serveRESTCacheUpdate(w, r, m[1])
		return
	}
	if r.Method == http.MethodPost && restIAM.MatchString(r.URL.Path) {
		s.serveRESTIAM(w, r)
		return
	}
	if rt, m := matchRoute(r); rt != nil {
		s.serveRoute(w, r, rt, m)
		return
	}
	s.serveREST(w, r)
}

// overlay lays the changes kept for inst over it. s.mu is held.
func (s *Instances) overlay(inst *instancepb.Instance) {
	c, ok := s.changes[inst.GetName()]
	if !ok {
		return
	}
	apply(inst, c.inst, c.paths)
	inst.UpdateTime = timestamppb.New(c.at)
}

func apply(dst, src *instancepb.Instance, paths map[string]bool) {
	if paths["display_name"] {
		dst.DisplayName = src.DisplayName
	}
	if paths["node_count"] || paths["processing_units"] {
		dst.NodeCount, dst.ProcessingUnits = src.NodeCount, src.ProcessingUnits
	}
	if paths["labels"] {
		dst.Labels = src.Labels
	}
	if paths["config"] {
		dst.Config = src.Config
	}
	applyEditions(dst, src, paths)
}

func (s *Instances) GetInstance(ctx context.Context, req *instancepb.GetInstanceRequest) (*instancepb.Instance, error) {
	inst, err := s.emu.GetInstance(ctx, req)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.overlay(inst)
	return inst, nil
}

func (s *Instances) ListInstances(ctx context.Context, req *instancepb.ListInstancesRequest) (*instancepb.ListInstancesResponse, error) {
	resp, err := s.emu.ListInstances(ctx, req)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, inst := range resp.Instances {
		s.overlay(inst)
	}
	return resp, nil
}

func (s *Instances) DeleteInstance(ctx context.Context, req *instancepb.DeleteInstanceRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	db := s.protectedIn(req.GetName())
	s.mu.Unlock()
	if db != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s holds %s, which has drop protection enabled: disable it before deleting the instance.", req.GetName(), db)
	}
	resp, err := s.emu.DeleteInstance(ctx, req)
	if err != nil {
		return nil, err
	}
	s.dropPolicies(req.GetName())
	s.dropRoles(req.GetName())
	s.dropSchedules(req.GetName())
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.changes, req.GetName())
	// Google deletes an instance's backups with it.
	for name := range s.backups {
		if strings.HasPrefix(name, req.GetName()+"/") {
			delete(s.backups, name)
		}
	}
	for name := range s.restored {
		if strings.HasPrefix(name, req.GetName()+"/") {
			delete(s.restored, name)
		}
	}
	for name := range s.partitions {
		if strings.HasPrefix(name, req.GetName()+"/") {
			delete(s.partitions, name)
		}
	}
	return resp, nil
}

// refused are the update paths an emulator instance cannot carry.
var refused = map[string]string{
	"config":        "a move to another instance configuration is MoveInstance",
	"instance_type": "an instance's type cannot change",
}

// UpdateInstance changes the display name, compute capacity and labels of
// an instance the emulator keeps, as Google does, and returns the done
// operation.
func (s *Instances) UpdateInstance(ctx context.Context, req *instancepb.UpdateInstanceRequest) (*longrunningpb.Operation, error) {
	in := req.GetInstance()
	if in == nil || !instanceNameRe.MatchString(in.GetName()) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid UpdateInstance request: instance.name %q is not projects/{project}/instances/{instance}.", in.GetName())
	}
	paths := map[string]bool{}
	named := len(req.GetFieldMask().GetPaths()) > 0
	var autoscalingSub []string
	for _, p := range req.GetFieldMask().GetPaths() {
		p = snake(p)
		if strings.HasPrefix(p, pathAutoscaling+".") {
			// A field of the configuration, as Terraform names them.
			paths[pathAutoscaling] = true
			autoscalingSub = append(autoscalingSub, p)
			continue
		}
		if why, ok := refused[p]; ok {
			// Clearing what the emulator never has is no change: gcloud
			// clears autoscaling_config when it sets a node count.
			if unset(in, p) {
				continue
			}
			return nil, status.Errorf(codes.Unimplemented, "UpdateInstance of %s is not served here: %s", p, why)
		}
		switch p {
		case "display_name", "node_count", "processing_units", "labels":
			paths[p] = true
		case pathEdition, pathDefaultBkup:
			// Clearing them is no change (editions.go, #1949).
			if !unset(in, p) {
				paths[p] = true
			}
		case pathAutoscaling:
			paths[p] = true
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Invalid UpdateInstance request: field_mask path %q is not a field of Instance that can be updated.", p)
		}
	}
	if !named {
		return nil, status.Error(codes.InvalidArgument, "Invalid UpdateInstance request: field_mask must name at least one field.")
	}
	if paths["display_name"] {
		if n := utf8.RuneCountInString(in.GetDisplayName()); n < 4 || n > 30 {
			return nil, status.Error(codes.InvalidArgument, "Invalid UpdateInstance request: display_name must be 4 to 30 characters long.")
		}
	}
	want := proto.Clone(in).(*instancepb.Instance)
	switch {
	case paths["node_count"] && paths["processing_units"]:
		if in.GetProcessingUnits() != in.GetNodeCount()*1000 {
			return nil, status.Error(codes.InvalidArgument, "Invalid UpdateInstance request: node_count and processing_units are both set and do not agree: a node is 1000 processing units.")
		}
	case paths["node_count"]:
		want.ProcessingUnits = in.GetNodeCount() * 1000
	case paths["processing_units"]:
		want.NodeCount = in.GetProcessingUnits() / 1000
	}
	if paths["node_count"] && in.GetNodeCount() <= 0 && !paths["processing_units"] {
		return nil, status.Error(codes.InvalidArgument, "Invalid UpdateInstance request: node_count must be positive.")
	}
	if paths["node_count"] || paths["processing_units"] {
		pu := want.GetProcessingUnits()
		if pu <= 0 || (pu < 1000 && pu%100 != 0) || (pu >= 1000 && pu%1000 != 0) {
			return nil, status.Error(codes.InvalidArgument, "Invalid UpdateInstance request: processing_units must be a positive multiple of 100 below 1000, and a multiple of 1000 from 1000.")
		}
	}

	cur, err := s.emu.GetInstance(ctx, &instancepb.GetInstanceRequest{Name: in.GetName()})
	if err != nil {
		return nil, err
	}
	if paths[pathEdition] || paths[pathAutoscaling] || paths[pathDefaultBkup] || paths["node_count"] || paths["processing_units"] {
		now := proto.Clone(cur).(*instancepb.Instance)
		s.mu.Lock()
		s.overlay(now)
		s.mu.Unlock()
		if len(autoscalingSub) > 0 {
			if want.AutoscalingConfig, err = mergeAutoscaling(now.GetAutoscalingConfig(), in.GetAutoscalingConfig(), autoscalingSub); err != nil {
				return nil, err
			}
		}
		if err := s.checkEditionUpdate(ctx, now, want, paths); err != nil {
			return nil, err
		}
	}
	if orgpolicy.SourceSet() {
		next := proto.Clone(cur).(*instancepb.Instance)
		s.mu.Lock()
		s.overlay(next)
		apply(next, want, paths)
		s.mu.Unlock()
		if err := checkCustom(ctx, in.GetName(), orgpolicy.TypeSpannerInstance, orgpolicy.MethodUpdate, next); err != nil {
			return nil, err
		}
	}
	start := s.now()
	s.mu.Lock()
	c, ok := s.changes[in.GetName()]
	if !ok {
		c = &change{inst: &instancepb.Instance{}, paths: map[string]bool{}}
		s.changes[in.GetName()] = c
	}
	apply(c.inst, want, paths)
	for p := range paths {
		c.paths[p] = true
	}
	c.at = s.now()
	s.overlay(cur)
	s.mu.Unlock()

	meta, err := anypb.New(&instancepb.UpdateInstanceMetadata{Instance: cur, StartTime: timestamppb.New(start), EndTime: timestamppb.New(s.now())})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "operation metadata: %v", err)
	}
	resp, err := anypb.New(cur)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "operation response: %v", err)
	}
	return s.record(&longrunningpb.Operation{Name: in.GetName() + "/operations/" + opID(), Metadata: meta, Done: true,
		Result: &longrunningpb.Operation_Response{Response: resp}}), nil
}

// unset reports whether in leaves the refused field p at its zero value,
// which is what an emulator instance has.
func unset(in *instancepb.Instance, p string) bool {
	switch p {
	case "autoscaling_config":
		return in.GetAutoscalingConfig() == nil
	case "edition":
		return in.GetEdition() == instancepb.Instance_EDITION_UNSPECIFIED
	case "default_backup_schedule_type":
		return in.GetDefaultBackupScheduleType() == instancepb.Instance_DEFAULT_BACKUP_SCHEDULE_TYPE_UNSPECIFIED
	}
	return false
}

func opID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "_auto_" + strings.ToLower(base64.RawURLEncoding.EncodeToString(b))
}

// snake turns a REST mask path (camelCase) into the proto field name.
func snake(p string) string {
	var b strings.Builder
	for _, r := range p {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// RewriteIAMMember replaces the member from with to (dropping it when to
// is empty) in every instance's, database's and backup's policy kept
// here: a deleted service account's bindings (#1751), which the host
// sends to iampolicy.RewriteMemberPath.
func (s *Instances) RewriteIAMMember(from, to string) error {
	s.mu.Lock()
	changed := iampolicy.RewriteMemberIn(s.policies, from, to)
	s.mu.Unlock()
	if changed {
		return s.save()
	}
	return nil
}
