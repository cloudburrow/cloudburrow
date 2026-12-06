package alloydb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/type/dayofweek"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// DefaultVersion is a new cluster's database version when the request
// names none: PostgreSQL 18, which Google's version policy names the
// default for new clusters ("PostgreSQL 18 (default)",
// docs.cloud.google.com/alloydb/docs/db-version-policies, re-read
// 2026-11-29, #2291). The API reference says only that "a default database
// version will be used", and gcloud's --database-version names no default
// (docs.cloud.google.com/sdk/gcloud/reference/alloydb/clusters/create,
// re-read 2026-11-29), so gcloud, Terraform (database_version is optional
// and computed) and the console all take this one. A request that asks
// for the AlloyDB Omni engine and names no version takes OmniDefaultVersion
// instead (omni.go).
const DefaultVersion = alloydbpb.DatabaseVersion_POSTGRES_18

// supportedVersions are the major versions a new cluster may have: those
// Google lists for new clusters
// (docs.cloud.google.com/alloydb/docs/db-version-policies, read
// 2026-11-23; re-read 2026-11-29, which lists PostgreSQL 18 too, #2286),
// each served by the PostgreSQL image of that version.
var supportedVersions = map[alloydbpb.DatabaseVersion]bool{
	alloydbpb.DatabaseVersion_POSTGRES_14: true,
	alloydbpb.DatabaseVersion_POSTGRES_15: true,
	alloydbpb.DatabaseVersion_POSTGRES_16: true,
	alloydbpb.DatabaseVersion_POSTGRES_17: true,
	alloydbpb.DatabaseVersion_POSTGRES_18: true,
}

// defaultRecoveryWindowDays is continuous backup's default window.
const defaultRecoveryWindowDays = 14

// allDays is continuous backup's schedule: every day.
var allDays = []dayofweek.DayOfWeek{dayofweek.DayOfWeek_MONDAY, dayofweek.DayOfWeek_TUESDAY, dayofweek.DayOfWeek_WEDNESDAY,
	dayofweek.DayOfWeek_THURSDAY, dayofweek.DayOfWeek_FRIDAY, dayofweek.DayOfWeek_SATURDAY, dayofweek.DayOfWeek_SUNDAY}

// builtinUser is a cluster's initial user when the request names none.
const builtinUser = "postgres"

// SuperuserRole is the role AlloyDB's built-in users are granted.
const SuperuserRole = "alloydbsuperuser"

func (s *Server) CreateCluster(ctx context.Context, req *alloydbpb.CreateClusterRequest) (*longrunningpb.Operation, error) {
	project, location, err := checkParent("parent", req.GetParent(), false)
	if err != nil {
		return nil, err
	}
	if err := checkID("cluster", req.GetClusterId()); err != nil {
		return nil, err
	}
	c := clone(req.GetCluster())
	if c == nil {
		c = &alloydbpb.Cluster{}
	}
	if c.GetDatabaseVersion() == alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED && explicitOmni(ctx) {
		c.DatabaseVersion = OmniDefaultVersion
	}
	if err := s.prepareCluster(project, c); err != nil {
		return nil, err
	}
	name := req.GetParent() + "/clusters/" + req.GetClusterId()
	// The customer-managed keys (#2313): checked, and the cluster's data
	// key sealed with its key's primary version, before it is recorded.
	own, continuous, err := s.sealConfig(ctx, project, location, name, c)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	if _, ok := s.clusters[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	omni, err := s.omniFor(ctx, c.GetDatabaseVersion())
	if err != nil {
		return nil, err
	}
	// oracle_fdw, under the user's acceptance of Oracle Instant Client's
	// terms (#2316).
	oracle, err := s.oracleFor(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetValidateOnly() {
		return s.validateOnly(req.GetParent(), "create", name), nil
	}
	s.recordOmni(name, omni)
	s.recordOracle(name, oracle)
	s.setClusterKeys(name, own, continuous)
	password := c.GetInitialUser().GetPassword()
	user := c.GetInitialUser().GetUser()
	s.stampCluster(name, c, location)
	s.clusters[name] = c
	s.passwords[name] = password
	s.addBuiltinUser(name, user)
	op, err := s.startOp(req.GetParent(), "create", name, req.GetRequestId())
	if err != nil {
		return nil, err
	}
	// A cluster has no server of its own: it is ready once recorded.
	c.State = alloydbpb.Cluster_READY
	c.Reconciling = false
	s.finishOp(op.Name, clone(c), nil)
	return clone(s.ops[op.Name]), nil
}

// prepareCluster checks a new cluster's fields and fills their defaults.
func (s *Server) prepareCluster(project string, c *alloydbpb.Cluster) error {
	if c.GetDatabaseVersion() == alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED {
		c.DatabaseVersion = DefaultVersion
	}
	if !supportedVersions[c.GetDatabaseVersion()] {
		return apierror.InvalidArgument("database version %s is not supported for new clusters", c.GetDatabaseVersion())
	}
	if err := checkMaintenance(c.GetMaintenanceUpdatePolicy()); err != nil {
		return err
	}
	network := c.GetNetworkConfig().GetNetwork()
	if network == "" {
		network = c.GetNetwork()
	}
	if network == "" && !c.GetPscConfig().GetPscEnabled() {
		// UNVERIFIED: Google's message. A cluster needs a VPC network
		// for private services access, or Private Service Connect.
		// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest.)
		return apierror.InvalidArgument("cluster.network_config.network is required unless Private Service Connect is enabled (cluster.psc_config.psc_enabled)")
	}
	if network != "" && !strings.Contains(network, "/") {
		// A bare name is the project's network, as gcloud's --network
		// default sends it; Google answers it as a full resource name.
		// UNVERIFIED: Google writes the project's number there; this
		// instance writes the ID it was given.
		// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest/v1/projects.locations.clusters.)
		network = "projects/" + project + "/global/networks/" + network
	}
	if network != "" {
		if c.NetworkConfig == nil {
			c.NetworkConfig = &alloydbpb.Cluster_NetworkConfig{}
		}
		c.NetworkConfig.Network = network
		c.Network = network
	}
	if cb := c.GetContinuousBackupConfig(); cb != nil && cb.RecoveryWindowDays != 0 &&
		(cb.RecoveryWindowDays < 1 || cb.RecoveryWindowDays > 35) {
		return apierror.InvalidArgument("continuous_backup_config.recovery_window_days must be between 1 and 35")
	}
	if k := c.GetEncryptionConfig().GetKmsKeyName(); k != "" && !kmsKeyRE.MatchString(k) {
		return apierror.InvalidArgument("encryption_config.kms_key_name %q must be projects/{project}/locations/{location}/keyRings/{key_ring}/cryptoKeys/{key}", k)
	}
	// Private services access on the network (#2455).
	return s.checkPeered(c)
}

// stampCluster gives a new cluster its output fields; the caller holds mu.
func (s *Server) stampCluster(name string, c *alloydbpb.Cluster, location string) {
	now := timestamppb.New(s.now())
	c.Name = name
	c.Uid = newUID()
	c.CreateTime, c.UpdateTime = now, now
	c.State = alloydbpb.Cluster_CREATING
	c.Reconciling = true
	if c.ClusterType == alloydbpb.Cluster_CLUSTER_TYPE_UNSPECIFIED {
		c.ClusterType = alloydbpb.Cluster_PRIMARY
	}
	if c.SubscriptionType == alloydbpb.SubscriptionType_SUBSCRIPTION_TYPE_UNSPECIFIED {
		c.SubscriptionType = alloydbpb.SubscriptionType_STANDARD
	}
	c.InitialUser = nil // INPUT_ONLY
	cb := c.GetContinuousBackupConfig()
	if cb == nil {
		cb = &alloydbpb.ContinuousBackupConfig{}
		c.ContinuousBackupConfig = cb
	}
	if cb.Enabled == nil {
		cb.Enabled = proto.Bool(true)
	}
	if cb.RecoveryWindowDays == 0 {
		cb.RecoveryWindowDays = defaultRecoveryWindowDays
	}
	s.stampContinuous(c)
	c.EncryptionInfo = encryptionInfo(s.dataKeys[name])
	if p := c.GetAutomatedBackupPolicy(); p != nil {
		if p.Location == "" {
			p.Location = location
		}
	}
	if c.GetPscConfig().GetPscEnabled() {
		c.PscConfig.ServiceOwnedProjectNumber = projectNumber(c.Uid)
	}
	// No etag: Google's clusters carry none (Terraform's
	// google_alloydb_cluster keeps etag as an input only, and plans a
	// change for one the server sets). UNVERIFIED.
	// (re-read 2026-11-23: registry.terraform.io/providers/hashicorp/google/latest/docs/resources/alloydb_cluster.)
}

// stampContinuous sets continuous_backup_info from the configuration; the
// caller holds mu.
func (s *Server) stampContinuous(c *alloydbpb.Cluster) {
	if !c.GetContinuousBackupConfig().GetEnabled() {
		c.ContinuousBackupInfo = nil
		return
	}
	info := c.GetContinuousBackupInfo()
	if info == nil || info.EnabledTime == nil {
		info = &alloydbpb.ContinuousBackupInfo{EnabledTime: timestamppb.New(s.now()), Schedule: allDays}
	}
	info.EncryptionInfo = encryptionInfo(s.dataKeys[continuousKeyName(c.GetName())])
	c.ContinuousBackupInfo = info
}

// continuousKeyOf is the key c's continuous backup is encrypted with, ""
// for Google's default or continuous backup off.
func continuousKeyOf(c *alloydbpb.Cluster) string {
	if cb := c.GetContinuousBackupConfig(); cb != nil && cb.Enabled != nil && !cb.GetEnabled() {
		return ""
	}
	if k := c.GetContinuousBackupConfig().GetEncryptionConfig().GetKmsKeyName(); k != "" {
		return k
	}
	return c.GetEncryptionConfig().GetKmsKeyName()
}

// setClusterKeys records a new cluster's data keys; the caller holds mu.
func (s *Server) setClusterKeys(name string, own, continuous *dataKey) {
	s.forgetKeys(name)
	if own != nil {
		s.dataKeys[name] = own
	}
	if continuous != nil {
		s.dataKeys[continuousKeyName(name)] = continuous
	}
}

// projectNumber is a stable 12-digit number derived from uid, for the
// service-owned project Private Service Connect names.
func projectNumber(uid string) int64 {
	var n int64
	for _, c := range uid {
		if c >= '0' && c <= '9' {
			n = (n*10 + int64(c-'0')) % 1_000_000_000_000
		} else {
			n = (n*7 + int64(c)) % 1_000_000_000_000
		}
	}
	return 100_000_000_000 + n%900_000_000_000
}

// addBuiltinUser records a cluster's initial user; the caller holds mu.
func (s *Server) addBuiltinUser(cluster, user string) {
	if user == "" {
		user = builtinUser
	}
	s.users[cluster+"/users/"+user] = &alloydbpb.User{Name: cluster + "/users/" + user,
		UserType: alloydbpb.User_ALLOYDB_BUILT_IN, DatabaseRoles: []string{SuperuserRole}}
}

func (s *Server) GetCluster(_ context.Context, req *alloydbpb.GetClusterRequest) (*alloydbpb.Cluster, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.cluster(req.GetName())
	if err != nil {
		return nil, err
	}
	return s.clusterView(c), nil
}

// cluster is the named cluster; the caller holds mu.
func (s *Server) cluster(name string) (*alloydbpb.Cluster, error) {
	m := clusterRE.FindStringSubmatch(name)
	if m == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/clusters/{cluster}", name)
	}
	c, ok := s.clusters[name]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	return c, nil
}

// clusterView is what a read of c answers; the caller holds mu.
func (s *Server) clusterView(c *alloydbpb.Cluster) *alloydbpb.Cluster {
	out := clone(c)
	if info := out.GetContinuousBackupInfo(); info != nil {
		if t, ok := s.earliestRestorable(c.GetName()); ok {
			info.EarliestRestorableTime = timestamppb.New(t)
		}
	}
	s.bdrView(out)
	return out
}

func (s *Server) ListClusters(_ context.Context, req *alloydbpb.ListClustersRequest) (*alloydbpb.ListClustersResponse, error) {
	if _, _, err := checkParent("parent", req.GetParent(), true); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var all []*alloydbpb.Cluster
	for _, k := range sortedKeys(s.clusters, "") {
		if inLocation(k, req.GetParent()) {
			all = append(all, s.clusterView(s.clusters[k]))
		}
	}
	s.mu.Unlock()
	out, next, err := listPage("alloydb-clusters:"+req.GetParent(), req.GetFilter(), req.GetOrderBy(), all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &alloydbpb.ListClustersResponse{Clusters: out, NextPageToken: next}, nil
}

// clusterPaths are the fields UpdateCluster changes, by mask path.
var clusterPaths = map[string]func(dst, src *alloydbpb.Cluster){
	"display_name": func(d, s *alloydbpb.Cluster) { d.DisplayName = s.DisplayName },
	// etag is a freshness check, not a change (Terraform sends it).
	"etag":                     func(d, s *alloydbpb.Cluster) {},
	"labels":                   func(d, s *alloydbpb.Cluster) { d.Labels = s.Labels },
	"annotations":              func(d, s *alloydbpb.Cluster) { d.Annotations = s.Annotations },
	"automated_backup_policy":  func(d, s *alloydbpb.Cluster) { d.AutomatedBackupPolicy = s.AutomatedBackupPolicy },
	"continuous_backup_config": func(d, s *alloydbpb.Cluster) { d.ContinuousBackupConfig = s.ContinuousBackupConfig },
	"maintenance_update_policy": func(d, s *alloydbpb.Cluster) {
		d.MaintenanceUpdatePolicy = s.MaintenanceUpdatePolicy
	},
	"subscription_type": func(d, s *alloydbpb.Cluster) { d.SubscriptionType = s.SubscriptionType },
	"tags":              func(d, s *alloydbpb.Cluster) { d.Tags = s.Tags },
	"network_config.allocated_ip_range": func(d, s *alloydbpb.Cluster) {
		if d.NetworkConfig == nil {
			d.NetworkConfig = &alloydbpb.Cluster_NetworkConfig{}
		}
		d.NetworkConfig.AllocatedIpRange = s.GetNetworkConfig().GetAllocatedIpRange()
	},
}

// maskPaths are the paths of an update mask, snake_case; an empty mask is
// every path in all.
func maskPaths(paths []string, all []string) []string {
	if len(paths) == 0 {
		return all
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, toSnake(p))
	}
	return out
}

func toSnake(p string) string {
	var b strings.Builder
	for _, r := range p {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
			b.WriteRune(r - 'A' + 'a')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func keys[V any](m map[string]V) []string { return sortedKeys(m, "") }

func (s *Server) UpdateCluster(ctx context.Context, req *alloydbpb.UpdateClusterRequest) (*longrunningpb.Operation, error) {
	in := req.GetCluster()
	m := clusterRE.FindStringSubmatch(in.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("cluster.name %q must be projects/{project}/locations/{location}/clusters/{cluster}", in.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	c, ok := s.clusters[in.GetName()]
	if !ok {
		if req.GetAllowMissing() {
			s.mu.Unlock()
			op, err := s.CreateCluster(context.Background(), &alloydbpb.CreateClusterRequest{Parent: "projects/" + m[1] + "/locations/" + m[2],
				ClusterId: m[3], Cluster: in, RequestId: req.GetRequestId(), ValidateOnly: req.GetValidateOnly()})
			s.mu.Lock()
			return op, err
		}
		return nil, apierror.NotFound("Resource '%s' was not found", in.GetName())
	}
	if c.GetEtag() != "" && in.GetEtag() != "" && in.GetEtag() != c.GetEtag() {
		return nil, apierror.Aborted("etag %q does not match the cluster's", in.GetEtag())
	}
	next := clone(c)
	var password string
	for _, p := range maskPaths(req.GetUpdateMask().GetPaths(), keys(clusterPaths)) {
		switch {
		case p == "initial_user" || strings.HasPrefix(p, "initial_user."):
			password = in.GetInitialUser().GetPassword()
			continue
		case strings.HasPrefix(p, "automated_backup_policy."):
			p = "automated_backup_policy"
		case strings.HasPrefix(p, "continuous_backup_config."):
			p = "continuous_backup_config"
		case strings.HasPrefix(p, "maintenance_update_policy."):
			p = "maintenance_update_policy"
		}
		f, ok := clusterPaths[p]
		if !ok {
			return nil, apierror.InvalidArgument("update_mask path %q is not a field UpdateCluster can change", p)
		}
		f(next, in)
	}
	if cb := next.GetContinuousBackupConfig(); cb != nil && cb.RecoveryWindowDays != 0 &&
		(cb.RecoveryWindowDays < 1 || cb.RecoveryWindowDays > 35) {
		return nil, apierror.InvalidArgument("continuous_backup_config.recovery_window_days must be between 1 and 35")
	}
	if err := checkMaintenance(next.GetMaintenanceUpdatePolicy()); err != nil {
		return nil, err
	}
	// A changed continuous backup key gets a data key of its own, and a
	// changed automated backup key is checked (#2313).
	reseal := continuousKeyOf(next) != continuousKeyOf(c)
	var continuous *dataKey
	if reseal {
		probe := clone(next)
		if cb := probe.GetContinuousBackupConfig(); cb != nil && cb.Enabled == nil {
			cb.Enabled = proto.Bool(true)
		}
		var err error
		if continuous, err = s.continuousKey(ctx, m[1], m[2], c.GetName(), probe); err != nil {
			return nil, err
		}
	}
	if k := next.GetAutomatedBackupPolicy().GetEncryptionConfig().GetKmsKeyName(); k != "" && k != c.GetAutomatedBackupPolicy().GetEncryptionConfig().GetKmsKeyName() {
		if err := s.checkKey(ctx, m[1], m[2], "cluster.automated_backup_policy.encryption_config.kms_key_name", k); err != nil {
			return nil, err
		}
	}
	if req.GetValidateOnly() {
		return s.validateOnly(locationOf(c.GetName()), "update", c.GetName()), nil
	}
	if reseal {
		if continuous != nil {
			s.dataKeys[continuousKeyName(c.GetName())] = continuous
		} else {
			delete(s.dataKeys, continuousKeyName(c.GetName()))
		}
	}
	if cb := next.GetContinuousBackupConfig(); cb != nil {
		if cb.Enabled == nil {
			cb.Enabled = proto.Bool(true)
		}
		if cb.RecoveryWindowDays == 0 {
			cb.RecoveryWindowDays = defaultRecoveryWindowDays
		}
	}
	wasPITR := s.pitrOn(c)
	s.stampContinuous(next)
	if p := next.GetAutomatedBackupPolicy(); p != nil && p.Location == "" {
		p.Location = m[2]
	}
	next.UpdateTime = timestamppb.New(s.now())
	s.clusters[c.GetName()] = next
	if password != "" {
		s.passwords[c.GetName()] = password
	}
	op, err := s.startOp(locationOf(c.GetName()), "update", c.GetName(), req.GetRequestId())
	if err != nil {
		return nil, err
	}
	// Turning continuous backup on or off changes the primary's WAL
	// archiving, which a restart applies.
	primary := s.primaryOf(c.GetName())
	if primary != nil && wasPITR != s.pitrOn(next) && s.opts.Engine != nil {
		spec, _ := s.specOf(primary)
		pitr := spec.PITR
		s.background(op.Name, func(ctx context.Context) error {
			if err := s.opts.Engine.Start(ctx, spec); err != nil {
				return err
			}
			if pitr {
				return s.takeBase(ctx, c.GetName(), spec.Server, true)
			}
			return nil
		}, func(err error) (proto.Message, error) { return s.clusterView(s.clusters[c.GetName()]), nil })
		return op, nil
	}
	s.finishOp(op.Name, s.clusterView(next), nil)
	return clone(s.ops[op.Name]), nil
}

func locationOf(name string) string {
	parts := strings.SplitN(name, "/", 5)
	if len(parts) < 4 {
		return name
	}
	return strings.Join(parts[:4], "/")
}

// primaryOf is cluster's primary instance, or a secondary cluster's
// secondary instance (the instance its read pools replicate), or nil; the
// caller holds mu.
func (s *Server) primaryOf(cluster string) *alloydbpb.Instance {
	for _, k := range sortedKeys(s.instances, cluster+"/instances/") {
		if t := s.instances[k].GetInstanceType(); t == alloydbpb.Instance_PRIMARY || t == alloydbpb.Instance_SECONDARY {
			in := s.instances[k]
			return in
		}
	}
	return nil
}

func (s *Server) DeleteCluster(_ context.Context, req *alloydbpb.DeleteClusterRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	c, err := s.cluster(req.GetName())
	if err != nil {
		return nil, err
	}
	if c.GetEtag() != "" && req.GetEtag() != "" && req.GetEtag() != c.GetEtag() {
		return nil, apierror.Aborted("etag %q does not match the cluster's", req.GetEtag())
	}
	if n := c.GetPrimaryConfig().GetSecondaryClusterNames(); len(n) > 0 {
		// UNVERIFIED: Google's message; the docs do not say what deleting
		// a primary cluster with secondaries does.
		// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/cross-region-replication/work-with-cross-region-replication.)
		return nil, apierror.FailedPrecondition("cluster %s has secondary clusters (%s); delete or promote them first", c.GetName(), strings.Join(n, ", "))
	}
	insts := sortedKeys(s.instances, c.GetName()+"/instances/")
	if len(insts) > 0 && !req.GetForce() {
		// UNVERIFIED: Google's message.
		// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest.)
		return nil, apierror.FailedPrecondition("Cluster %s has instances; delete them first, or set force to delete them with the cluster", c.GetName())
	}
	if req.GetValidateOnly() {
		return s.validateOnly(locationOf(c.GetName()), "delete", c.GetName()), nil
	}
	c.State = alloydbpb.Cluster_DELETING
	for _, k := range insts {
		s.instances[k].State = alloydbpb.Instance_DELETING
	}
	running := s.runningOn(c.GetName())
	op, err := s.startOp(locationOf(c.GetName()), "delete", c.GetName(), req.GetRequestId())
	if err != nil {
		return nil, err
	}
	var servers []string
	for _, k := range insts {
		servers = append(servers, serversOf(s.instances[k])...)
	}
	name := c.GetName()
	s.background(op.Name, func(ctx context.Context) error {
		if s.opts.Engine == nil {
			return nil
		}
		// An instance still being created is removed once its create
		// ends (runningOn).
		s.waitDeleting(ctx, running, insts)
		for _, srv := range servers {
			if err := s.opts.Engine.Remove(ctx, srv); err != nil {
				return err
			}
		}
		return nil
	}, func(err error) (proto.Message, error) {
		if err != nil {
			if c, ok := s.clusters[name]; ok {
				c.State = alloydbpb.Cluster_READY
			}
			return nil, err
		}
		for _, k := range insts {
			if in, ok := s.instances[k]; ok {
				s.releaseAddress(in)
			}
			delete(s.instances, k)
			delete(s.autoscale, k)
			delete(s.epochs, k)
		}
		if c, ok := s.clusters[name]; ok && c.GetClusterType() == alloydbpb.Cluster_SECONDARY {
			s.unlinkPrimaryOf(c)
		}
		for _, k := range sortedKeys(s.users, name+"/users/") {
			delete(s.users, k)
		}
		delete(s.clusters, name)
		delete(s.passwords, name)
		delete(s.omni, name)
		delete(s.oracle, name)
		delete(s.lastAuto, name)
		s.forgetKeys(name)
		if d := s.restores[name]; d != "" && strings.HasPrefix(d, s.restoreRoot()) {
			_ = os.RemoveAll(d)
		}
		delete(s.restores, name)
		return nil, nil
	})
	return op, nil
}

// restoreRoot is where point-in-time recoveries' dumps are kept.
func (s *Server) restoreRoot() string {
	if s.opts.BackupsDir == "" {
		return ""
	}
	return filepath.Join(s.opts.BackupsDir, "restores")
}

func (s *Server) RestoreCluster(ctx context.Context, req *alloydbpb.RestoreClusterRequest) (*longrunningpb.Operation, error) {
	_, location, err := checkParent("parent", req.GetParent(), false)
	if err != nil {
		return nil, err
	}
	if err := checkID("cluster", req.GetClusterId()); err != nil {
		return nil, err
	}
	c := clone(req.GetCluster())
	if c == nil {
		c = &alloydbpb.Cluster{}
	}
	name := req.GetParent() + "/clusters/" + req.GetClusterId()
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	if _, ok := s.clusters[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	var (
		srcServer string
		at        time.Time
		dir       string
		password  string // the postgres user's, which the restored data keeps
		srcUsers  []*alloydbpb.User
		// srcKey seals the restored data (#2313): the backup's data key,
		// or the source's continuous backup's; dek is it unwrapped.
		srcKey *dataKey
		dek    []byte
	)
	bdr, isBDR, err := s.bdrRestoreSource(req, c)
	if err != nil {
		return nil, err
	}
	switch {
	case isBDR:
		// A Backup and DR backup or data source (#1524): a new cluster,
		// whose primary is created next.
		c.DatabaseVersion = bdr.version
		dir, srcServer, at, dek = bdr.dir, bdr.server, bdr.at, bdr.key
		if srcServer != "" {
			srcUsers = s.usersOf(bdr.fromCluster)
		}
		// Password authentication (#2208): the restored data keeps the
		// source cluster's postgres password.
		password = s.passwords[bdr.fromCluster]
		if c.NetworkConfig == nil && c.Network == "" && !c.GetPscConfig().GetPscEnabled() {
			if src, ok := s.clusters[bdr.fromCluster]; ok {
				c.NetworkConfig = clone(src.GetNetworkConfig())
			}
		}
	case req.GetBackupSource() != nil:
		b, ok := s.backups[req.GetBackupSource().GetBackupName()]
		if !ok {
			return nil, apierror.NotFound("Resource '%s' was not found", req.GetBackupSource().GetBackupName())
		}
		if b.GetState() != alloydbpb.Backup_READY {
			return nil, apierror.FailedPrecondition("backup %s is not ready", b.GetName())
		}
		c.DatabaseVersion = b.GetDatabaseVersion()
		c.Source = &alloydbpb.Cluster_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: b.GetName(), BackupUid: b.GetUid()}}
		dir = s.backupDir(b)
		password = s.passwords[b.GetName()]
		// "To restore a CMEK-enabled backup, both the key and key version
		// that was used to encrypt the backup must be available."
		if srcKey = s.dataKeys[b.GetName()]; srcKey != nil {
			if _, err := s.openNamed(b.GetName()); err != nil {
				return nil, apierror.FailedPrecondition("backup %s cannot be restored: %v", b.GetName(), apierror.From(err).Message)
			}
		}
	case req.GetContinuousBackupSource() != nil:
		src, err := s.cluster(req.GetContinuousBackupSource().GetCluster())
		if err != nil {
			return nil, err
		}
		if !src.GetContinuousBackupConfig().GetEnabled() {
			return nil, apierror.FailedPrecondition("continuous backup is not enabled on cluster %s", src.GetName())
		}
		at = req.GetContinuousBackupSource().GetPointInTime().AsTime()
		earliest, ok := s.earliestRestorable(src.GetName())
		if !ok || at.Before(earliest) || at.After(s.now()) {
			return nil, apierror.InvalidArgument("point_in_time %s is outside cluster %s's recovery window", at.UTC().Format(time.RFC3339Nano), src.GetName())
		}
		p := s.primaryOf(src.GetName())
		if p == nil {
			return nil, apierror.FailedPrecondition("cluster %s has no primary instance to recover", src.GetName())
		}
		srcServer = serverName(p.GetName())
		c.DatabaseVersion = src.GetDatabaseVersion()
		password = s.passwords[src.GetName()]
		if srcKey = s.dataKeys[continuousKeyName(src.GetName())]; srcKey != nil {
			if dek, err = s.openNamed(continuousKeyName(src.GetName())); err != nil {
				return nil, apierror.FailedPrecondition("cluster %s's continuous backup cannot be restored: %v", src.GetName(), apierror.From(err).Message)
			}
		}
		if s.restoreRoot() == "" {
			return nil, apierror.FailedPrecondition("point-in-time recovery is not available: this instance keeps no backups")
		}
		dir = filepath.Join(s.restoreRoot(), randomHex(8))
	default:
		return nil, apierror.InvalidArgument("one of backup_source or continuous_backup_source is required")
	}
	if c.NetworkConfig == nil && c.Network == "" && !c.GetPscConfig().GetPscEnabled() {
		// The source's network, when the request names none. UNVERIFIED.
		// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest.)
		if src, ok := s.clusters[req.GetContinuousBackupSource().GetCluster()]; ok {
			c.NetworkConfig = clone(src.GetNetworkConfig())
		}
	}
	if err := s.prepareCluster(strings.Split(req.GetParent(), "/")[1], c); err != nil {
		return nil, err
	}
	omni, err := s.omniFor(ctx, c.GetDatabaseVersion())
	if err != nil {
		return nil, err
	}
	// oracle_fdw, under the user's acceptance of Oracle Instant Client's
	// terms (#2316).
	oracle, err := s.oracleFor(ctx)
	if err != nil {
		return nil, err
	}
	// "The restored cluster defaults to using Google-managed encryption,
	// but you can specify a CMEK key to use instead" (#2313).
	own, continuous, err := s.sealConfig(ctx, strings.Split(req.GetParent(), "/")[1], location, name, c)
	if err != nil {
		return nil, err
	}
	if req.GetValidateOnly() {
		return s.validateOnly(req.GetParent(), "restore", name), nil
	}
	s.recordOmni(name, omni)
	s.recordOracle(name, oracle)
	s.setClusterKeys(name, own, continuous)
	if srcKey != nil {
		s.dataKeys[restoreKeyName(name)] = srcKey
	}
	if isBDR && bdr.key != nil {
		s.vaultRestores[name] = bdr.source
	}
	s.stampCluster(name, c, location)
	s.clusters[name] = c
	s.addBuiltinUser(name, "")
	if password != "" {
		s.passwords[name] = password
	}
	op, err := s.startOp(req.GetParent(), "restore", name, req.GetRequestId())
	if err != nil {
		return nil, err
	}
	bdrDone := func(error) {}
	if srcServer != "" && !isBDR {
		srcUsers = s.usersOf(req.GetContinuousBackupSource().GetCluster())
	}
	if isBDR {
		if bdr.category == "RESTORE" {
			if err := setOverlayJSON(c, fieldBDRBackupSource, map[string]any{"backup": bdr.source}); err != nil {
				return nil, err
			}
		}
		job := s.bdrAPI.RestoreStarted(bdr.category, bdr.source, strings.Split(name, "/")[1], name, bdr.recoveryPoint)
		api := s.bdrAPI
		bdrDone = func(err error) { api.RestoreFinished(job, err) }
	}
	s.background(op.Name, func(ctx context.Context) error {
		if srcServer == "" {
			return nil
		}
		if s.opts.Engine == nil {
			return apierror.FailedPrecondition("no engine runs AlloyDB instances here")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := writeUsers(dir, srcUsers, dek); err != nil {
			return err
		}
		return s.recoverTo(ctx, srcServer, at, dir, dek)
	}, func(err error) (proto.Message, error) {
		bdrDone(err)
		c, ok := s.clusters[name]
		if !ok {
			return nil, err
		}
		if err != nil {
			c.State = alloydbpb.Cluster_FAILED
			c.Reconciling = false
			return nil, err
		}
		s.restores[name] = dir
		// The source's users, which the restored data's grants name.
		restored, _ := s.restoreKey(name)
		for _, u := range readUsers(dir, restored) {
			id := u.GetName()[strings.LastIndex(u.GetName(), "/")+1:]
			if _, ok := s.users[name+"/users/"+id]; ok {
				continue
			}
			u.Name = name + "/users/" + id
			s.users[u.Name] = u
		}
		c.State = alloydbpb.Cluster_READY
		c.Reconciling = false
		return s.clusterView(c), nil
	})
	return op, nil
}

func (s *Server) UpgradeCluster(_ context.Context, req *alloydbpb.UpgradeClusterRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	c, err := s.cluster(req.GetName())
	if err != nil {
		return nil, err
	}
	if c.GetEtag() != "" && req.GetEtag() != "" && req.GetEtag() != c.GetEtag() {
		return nil, apierror.Aborted("etag %q does not match the cluster's", req.GetEtag())
	}
	// In-place major version upgrades (#2291), as Google documents them
	// (docs.cloud.google.com/alloydb/docs/upgrade-db-inplace-major-version,
	// re-read 2026-11-29): from any supported version to any later one
	// (14 to 15-18, 15 to 16-18, 16 to 17 or 18, 17 to 18), never on a
	// secondary cluster ("You can't perform an in-place major version
	// upgrade on a secondary cluster") nor on a primary with cross-region
	// replicas ("you must drop or promote them first"). UNVERIFIED: the
	// codes and wording of the two refusals, which Google does not show.
	if c.GetClusterType() == alloydbpb.Cluster_SECONDARY {
		return nil, apierror.FailedPrecondition("You can't perform an in-place major version upgrade on a secondary cluster: promote %s first", c.GetName())
	}
	if n := c.GetPrimaryConfig().GetSecondaryClusterNames(); len(n) > 0 {
		return nil, apierror.FailedPrecondition("in-place major version upgrades don't support cross-region replicas: delete or promote the secondary clusters %s first",
			strings.Join(n, ", "))
	}
	if !supportedVersions[req.GetVersion()] {
		return nil, apierror.InvalidArgument("version %s is not a supported database version", req.GetVersion())
	}
	if req.GetVersion() <= c.GetDatabaseVersion() {
		return nil, apierror.InvalidArgument("version %s is not newer than the cluster's %s", req.GetVersion(), c.GetDatabaseVersion())
	}
	if err := s.keyBlocks(c.GetName()); err != nil {
		return nil, err
	}
	// The upgrade's copy of a cluster with a key is sealed with its data
	// key (#2313).
	dek, err := s.openNamed(c.GetName())
	if err != nil {
		return nil, err
	}
	if req.GetValidateOnly() {
		return s.validateOnly(locationOf(c.GetName()), "upgrade", c.GetName()), nil
	}
	op, err := s.startOp(locationOf(c.GetName()), "upgrade", c.GetName(), req.GetRequestId())
	if err != nil {
		return nil, err
	}
	name, from := c.GetName(), c.GetDatabaseVersion()
	primary := s.primaryOf(name)
	var pools []*alloydbpb.Instance
	for _, k := range sortedKeys(s.instances, name+"/instances/") {
		if s.instances[k].GetInstanceType() == alloydbpb.Instance_READ_POOL {
			pools = append(pools, s.instances[k])
		}
	}
	c.DatabaseVersion = req.GetVersion()
	c.Reconciling = true
	var primarySpec ServerSpec
	var poolSpecs []ServerSpec
	if primary != nil {
		primarySpec, _ = s.specOf(primary)
		primary.State = alloydbpb.Instance_MAINTENANCE
	}
	for _, p := range pools {
		sp, _ := s.specOf(p)
		poolSpecs = append(poolSpecs, sp)
		p.State = alloydbpb.Instance_MAINTENANCE
	}
	dir := ""
	if s.opts.BackupsDir != "" {
		dir = filepath.Join(s.opts.BackupsDir, "upgrades", randomHex(8))
	}
	// precheck is whether the upgrade failed its pre-upgrade check, before
	// any server was touched: the instances are then left running.
	precheck := false
	s.background(op.Name, func(ctx context.Context) error {
		if primary == nil || s.opts.Engine == nil {
			return nil
		}
		if dir == "" {
			return apierror.FailedPrecondition("this instance keeps no backups, which an upgrade's copy needs")
		}
		defer os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		// "AlloyDB doesn't support upgrading clusters that use
		// pg_largeobject_metadata": the upgrade fails, the cluster left as
		// it was (the in-place upgrade page's limitations).
		if err := s.checkLargeObjects(ctx, primarySpec.Server); err != nil {
			precheck = true
			return err
		}
		// pg_upgrade's outcome, by a dump of the old server loaded into a
		// new one of the new version: the read pools are rebuilt from it.
		e := s.opts.Engine
		if err := s.dump(ctx, primarySpec.Server, dir, dek); err != nil {
			return err
		}
		for _, sp := range poolSpecs {
			if err := e.Remove(ctx, sp.Server); err != nil {
				return err
			}
		}
		if err := e.Remove(ctx, primarySpec.Server); err != nil {
			return err
		}
		if err := e.Start(ctx, primarySpec); err != nil {
			return err
		}
		if err := s.loadDump(ctx, primarySpec.Server, dir, dek); err != nil {
			return err
		}
		if err := s.setupPrimary(ctx, name, primarySpec.Server); err != nil {
			return err
		}
		if primarySpec.PITR {
			if err := s.takeBase(ctx, name, primarySpec.Server, true); err != nil {
				return err
			}
		}
		for _, sp := range poolSpecs {
			if err := e.Start(ctx, sp); err != nil {
				return err
			}
		}
		return nil
	}, func(err error) (proto.Message, error) {
		c, ok := s.clusters[name]
		if !ok {
			return nil, err
		}
		c.Reconciling = false
		if err != nil {
			c.DatabaseVersion = from
		}
		for _, k := range sortedKeys(s.instances, name+"/instances/") {
			if err != nil && !precheck {
				s.instances[k].State = alloydbpb.Instance_FAILED
			} else {
				s.instances[k].State = alloydbpb.Instance_READY
			}
		}
		c.UpdateTime = timestamppb.New(s.now())
		if err != nil {
			return nil, err
		}
		return &alloydbpb.UpgradeClusterResponse{Status: alloydbpb.UpgradeClusterResponse_SUCCESS,
			Message: "Cluster upgraded from " + from.String() + " to " + c.GetDatabaseVersion().String()}, nil
	})
	return op, nil
}

// checkLargeObjects refuses an upgrade of a server whose databases have
// large objects (pg_largeobject_metadata is per database), as Google's
// pre-upgrade check does. UNVERIFIED (re-read 2026-11-29): Google's
// wording (docs.cloud.google.com/alloydb/docs/upgrade-db-inplace-major-version).
func (s *Server) checkLargeObjects(ctx context.Context, server string) error {
	conn, err := s.pgConn(ctx, server, "", "")
	if err != nil {
		return err
	}
	rows, err := conn.Query(ctx, "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname")
	if err != nil {
		conn.Close(ctx)
		return pgError(err)
	}
	var dbs []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			rows.Close()
			conn.Close(ctx)
			return pgError(err)
		}
		dbs = append(dbs, d)
	}
	rows.Close()
	conn.Close(ctx)
	for _, d := range dbs {
		dc, err := s.pgConn(ctx, server, "", d)
		if err != nil {
			return err
		}
		var n int64
		err = dc.QueryRow(ctx, "SELECT count(*) FROM pg_largeobject_metadata").Scan(&n)
		dc.Close(ctx)
		if err != nil {
			return pgError(err)
		}
		if n > 0 {
			return apierror.FailedPrecondition("AlloyDB doesn't support upgrading clusters that use pg_largeobject_metadata: database %q has %d large objects", d, n)
		}
	}
	return nil
}

// checkMaintenance holds a maintenance update policy to the proto's
// limits: at most one maintenance window, on a day of the week, starting
// at an hour 0 to 23 (gcloud's --maintenance-window-hour; Google's
// maintenance-windows page), and at most one deny period, of one to 30
// days. UNVERIFIED: Google's messages.
// (re-read 2026-11-25: docs.cloud.google.com/alloydb/docs/maintenance-windows.)
func checkMaintenance(p *alloydbpb.MaintenanceUpdatePolicy) error {
	if p == nil {
		return nil
	}
	if len(p.GetMaintenanceWindows()) > 1 {
		return apierror.InvalidArgument("maintenance_update_policy.maintenance_windows is limited to 1 window")
	}
	for _, w := range p.GetMaintenanceWindows() {
		if w.GetDay() == dayofweek.DayOfWeek_DAY_OF_WEEK_UNSPECIFIED {
			return apierror.InvalidArgument("maintenance_update_policy.maintenance_windows.day must be a day of the week")
		}
		t := w.GetStartTime()
		if t.GetHours() < 0 || t.GetHours() > 23 || t.GetMinutes() < 0 || t.GetMinutes() > 59 || t.GetSeconds() != 0 || t.GetNanos() != 0 {
			return apierror.InvalidArgument("maintenance_update_policy.maintenance_windows.start_time must be an hour of the day, 0 to 23")
		}
	}
	if len(p.GetDenyMaintenancePeriods()) > 1 {
		return apierror.InvalidArgument("maintenance_update_policy.deny_maintenance_periods is limited to 1 period")
	}
	for _, d := range p.GetDenyMaintenancePeriods() {
		start, end := d.GetStartDate(), d.GetEndDate()
		if start.GetMonth() == 0 || end.GetMonth() == 0 {
			continue // a recurring period without months is Google's to check
		}
		if start.GetYear() != 0 && end.GetYear() != 0 {
			from := time.Date(int(start.GetYear()), time.Month(start.GetMonth()), int(start.GetDay()), 0, 0, 0, 0, time.UTC)
			to := time.Date(int(end.GetYear()), time.Month(end.GetMonth()), int(end.GetDay()), 0, 0, 0, 0, time.UTC)
			if days := to.Sub(from).Hours()/24 + 1; days < 1 || days > 30 {
				return apierror.InvalidArgument("a deny maintenance period spans 1 to 30 days")
			}
		}
	}
	return nil
}
