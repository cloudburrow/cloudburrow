package workstations

import (
	"context"
	"errors"
	"strings"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/workstations/apiv1/workstationspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Documented defaults and limits (the REST reference's WorkstationConfig,
// read 2026-12-23).
const (
	defaultIdleTimeout    = 1200 * time.Second
	defaultRunningTimeout = 43200 * time.Second
	defaultBootDiskGb     = 50
	minBootDiskGb         = 30
	defaultPDSizeGb       = 200
	defaultPDType         = "pd-standard"
	defaultFsType         = "ext4"
	defaultHome           = "/home"
)

// pdSizes are a gcePd's allowed sizes: "Valid values are 10, 50, 100, 200,
// 500, or 1000".
var pdSizes = map[int32]bool{10: true, 50: true, 100: true, 200: true, 500: true, 1000: true}

// pdTypes are the persistent disk types; hyperdisks are gceHd's.
var pdTypes = map[string]bool{"pd-standard": true, "pd-balanced": true, "pd-ssd": true}

// PredefinedImage is the Code OSS image of a location, as gcloud's
// --container-predefined-image=codeoss names it
// (googlecloudsdk/api_lib/workstations/configs.py IMAGE_URL_MAP): the image
// a configuration that names none runs (UNVERIFIED, re-read 2026-12-23:
// https://docs.cloud.google.com/workstations/docs/reference/rest/v1/projects.locations.workstationClusters.workstationConfigs
// names no default image for container.image; the console's is Code OSS).
func PredefinedImage(location string) string {
	return location + "-docker.pkg.dev/cloud-workstations-images/predefined/code-oss:latest"
}

var (
	configMutable = []string{"display_name", "annotations", "labels", "idle_timeout", "running_timeout", "max_usable_workstations",
		"host", "persistent_directories", "ephemeral_directories", "container", "readiness_checks", "enable_audit_agent",
		"disable_tcp_connections", "allowed_ports", "grant_workstation_admin_role_on_create"}
	configImmutable = map[string]bool{"encryption_key": true, "replica_zones": true, "name": true, "uid": true, "create_time": true}
)

// configLocked is the configuration named name; the caller holds mu.
func (s *Server) configLocked(name string) (*pb.WorkstationConfig, error) {
	if !configRE.MatchString(name) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}/workstationConfigs/{workstation_config}", name)
	}
	c, ok := s.configs[name]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	return c, nil
}

func gce(c *pb.WorkstationConfig) *pb.WorkstationConfig_Host_GceInstance {
	if c.GetHost() == nil {
		c.Host = &pb.WorkstationConfig_Host{}
	}
	g := c.GetHost().GetGceInstance()
	if g == nil {
		g = &pb.WorkstationConfig_Host_GceInstance{}
		c.Host.Config = &pb.WorkstationConfig_Host_GceInstance_{GceInstance: g}
	}
	return g
}

// defaults fills a configuration's documented defaults, as Google's are
// returned on create.
func defaults(c *pb.WorkstationConfig, location string) {
	if c.IdleTimeout == nil {
		c.IdleTimeout = durationpb.New(defaultIdleTimeout)
	}
	if c.RunningTimeout == nil {
		c.RunningTimeout = durationpb.New(defaultRunningTimeout)
	}
	g := gce(c)
	if g.MachineType == "" {
		g.MachineType = DefaultMachineType
	}
	if g.BootDiskSizeGb == 0 {
		g.BootDiskSizeGb = defaultBootDiskGb
	}
	for _, b := range g.GetBoostConfigs() {
		if b.MachineType == "" {
			b.MachineType = DefaultMachineType
		}
		if b.BootDiskSizeGb == 0 {
			b.BootDiskSizeGb = defaultBootDiskGb
		}
	}
	if c.Container == nil {
		c.Container = &pb.WorkstationConfig_Container{}
	}
	if c.Container.Image == "" {
		c.Container.Image = PredefinedImage(location)
	}
	for _, d := range c.GetPersistentDirectories() {
		if d.MountPath == "" {
			d.MountPath = defaultHome
		}
		if pd := d.GetGcePd(); pd != nil {
			if pd.SourceSnapshot == "" {
				if pd.SizeGb == 0 {
					pd.SizeGb = defaultPDSizeGb
				}
				if pd.FsType == "" {
					pd.FsType = defaultFsType
				}
			}
			if pd.DiskType == "" {
				pd.DiskType = defaultPDType
			}
			if pd.ReclaimPolicy == pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk_RECLAIM_POLICY_UNSPECIFIED {
				pd.ReclaimPolicy = pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk_DELETE
			}
		}
		if hd := d.GetGceHd(); hd != nil && hd.SourceSnapshot == "" && hd.SizeGb == 0 {
			hd.SizeGb = defaultPDSizeGb
		}
	}
	if len(c.AllowedPorts) == 0 {
		// "If not specified defaults to ports 22, 80, and ports 1024-65535."
		c.AllowedPorts = []*pb.WorkstationConfig_PortRange{{First: 22, Last: 22}, {First: 80, Last: 80}, {First: 1024, Last: 65535}}
	}
	if len(c.ReplicaZones) == 0 {
		// "If this field is empty, two default zones within the region are
		// used."
		z := locations.Zones(location)
		if len(z) >= 2 {
			c.ReplicaZones = z[:2]
		}
	}
}

// validateConfig checks a configuration against the reference's rules.
func validateConfig(c *pb.WorkstationConfig, location string) error {
	if d := c.GetIdleTimeout(); d != nil && (d.CheckValid() != nil || d.AsDuration() < 0) {
		return apierror.InvalidArgument("idle_timeout must be a non-negative duration")
	}
	if d := c.GetRunningTimeout(); d != nil && (d.CheckValid() != nil || d.AsDuration() < 0) {
		return apierror.InvalidArgument("running_timeout must be a non-negative duration")
	}
	if c.GetEncryptionKey().GetKmsKey() != "" {
		// "If encryption_key is set, it must be greater than "0s" and less
		// than "86400s" (24 hours)."
		if d := c.GetRunningTimeout().AsDuration(); d <= 0 || d >= 24*time.Hour {
			return apierror.InvalidArgument("running_timeout must be greater than 0s and less than 86400s when encryption_key is set")
		}
		if !strings.Contains(c.GetEncryptionKey().GetKmsKey(), "/locations/"+location+"/") {
			return apierror.InvalidArgument("encryption_key.kms_key %q must be in the configuration's region, %s", c.GetEncryptionKey().GetKmsKey(), location)
		}
	}
	if c.GetMaxUsableWorkstations() < 0 {
		return apierror.InvalidArgument("max_usable_workstations must not be negative")
	}
	g := c.GetHost().GetGceInstance()
	if g != nil {
		if _, ok := LookupMachineType(g.GetMachineType()); !ok {
			return apierror.InvalidArgument("host.gce_instance.machine_type %q is not a machine type Cloud Workstations supports", g.GetMachineType())
		}
		if g.GetBootDiskSizeGb() < minBootDiskGb {
			return apierror.InvalidArgument("host.gce_instance.boot_disk_size_gb must be at least %d", minBootDiskGb)
		}
		if g.GetPoolSize() < 0 {
			return apierror.InvalidArgument("host.gce_instance.pool_size must not be negative")
		}
		if g.GetEnableNestedVirtualization() && !nestedOK(g.GetMachineType()) {
			return apierror.InvalidArgument("host.gce_instance.enable_nested_virtualization requires an N1 or N2 machine type")
		}
		for _, a := range g.GetAccelerators() {
			if a.GetType() == "" || a.GetCount() <= 0 {
				return apierror.InvalidArgument("host.gce_instance.accelerators need a type and a positive count")
			}
		}
		ids := map[string]bool{}
		for _, b := range g.GetBoostConfigs() {
			if b.GetId() == "" {
				return apierror.InvalidArgument("host.gce_instance.boost_configs[].id is required")
			}
			if ids[b.GetId()] {
				return apierror.InvalidArgument("host.gce_instance.boost_configs id %q is repeated", b.GetId())
			}
			ids[b.GetId()] = true
			if _, ok := LookupMachineType(b.GetMachineType()); !ok {
				return apierror.InvalidArgument("host.gce_instance.boost_configs %q machine_type %q is not a machine type Cloud Workstations supports", b.GetId(), b.GetMachineType())
			}
			if b.GetBootDiskSizeGb() < minBootDiskGb {
				return apierror.InvalidArgument("host.gce_instance.boost_configs %q boot_disk_size_gb must be at least %d", b.GetId(), minBootDiskGb)
			}
			if b.GetEnableNestedVirtualization() && !nestedOK(b.GetMachineType()) {
				return apierror.InvalidArgument("boost_configs %q enable_nested_virtualization requires an N1 or N2 machine type", b.GetId())
			}
		}
	}
	if len(c.GetPersistentDirectories()) > 1 {
		return apierror.InvalidArgument("persistent_directories may have at most one entry")
	}
	for _, d := range c.GetPersistentDirectories() {
		if !strings.HasPrefix(d.GetMountPath(), "/") {
			return apierror.InvalidArgument("persistent_directories.mount_path %q must be an absolute path", d.GetMountPath())
		}
		if pd := d.GetGcePd(); pd != nil {
			if pd.GetSourceSnapshot() != "" {
				// "Must be empty if source_snapshot is set."
				if pd.GetSizeGb() != 0 || pd.GetFsType() != "" {
					return apierror.InvalidArgument("persistent_directories.gce_pd.size_gb and fs_type must be empty when source_snapshot is set")
				}
			} else {
				if !pdSizes[pd.GetSizeGb()] {
					return apierror.InvalidArgument("persistent_directories.gce_pd.size_gb %d must be one of 10, 50, 100, 200, 500 or 1000", pd.GetSizeGb())
				}
				// "If less than 200 GB, the disk_type must be "pd-balanced" or
				// "pd-ssd"."
				if pd.GetSizeGb() < 200 && pd.GetDiskType() != "pd-balanced" && pd.GetDiskType() != "pd-ssd" {
					return apierror.InvalidArgument("persistent_directories.gce_pd.disk_type must be pd-balanced or pd-ssd when size_gb is less than 200")
				}
				if pd.GetFsType() != "ext4" {
					return apierror.InvalidArgument("persistent_directories.gce_pd.fs_type %q is not supported: ext4 is", pd.GetFsType())
				}
			}
			if !pdTypes[pd.GetDiskType()] {
				return apierror.InvalidArgument("persistent_directories.gce_pd.disk_type %q must be pd-standard, pd-balanced or pd-ssd", pd.GetDiskType())
			}
			if pd.GetMaxSizeGb() < 0 {
				return apierror.InvalidArgument("persistent_directories.gce_pd.max_size_gb must not be negative")
			}
		}
		if hd := d.GetGceHd(); hd != nil && hd.GetSourceSnapshot() == "" && !pdSizes[hd.GetSizeGb()] {
			return apierror.InvalidArgument("persistent_directories.gce_hd.size_gb %d must be one of 10, 50, 100, 200, 500 or 1000", hd.GetSizeGb())
		}
	}
	for _, d := range c.GetEphemeralDirectories() {
		if !strings.HasPrefix(d.GetMountPath(), "/") {
			return apierror.InvalidArgument("ephemeral_directories.mount_path is required and must be an absolute path")
		}
		if pd := d.GetGcePd(); pd != nil {
			if pd.GetSourceSnapshot() != "" && pd.GetSourceImage() != "" {
				return apierror.InvalidArgument("ephemeral_directories.gce_pd.source_snapshot and source_image are mutually exclusive")
			}
			if pd.GetSourceSnapshot() != "" && !pd.GetReadOnly() {
				return apierror.InvalidArgument("ephemeral_directories.gce_pd.source_snapshot must be empty unless read_only is true")
			}
			if pd.GetReadOnly() && pd.GetSourceSnapshot() == "" {
				return apierror.InvalidArgument("ephemeral_directories.gce_pd.source_snapshot must be set when read_only is true")
			}
		}
	}
	for _, p := range c.GetAllowedPorts() {
		for _, v := range []int32{p.GetFirst(), p.GetLast()} {
			if v != 22 && v != 80 && (v < 1024 || v > 65535) {
				return apierror.InvalidArgument("allowed_ports: %d is not allowed; ports must be 22, 80 or within 1024-65535", v)
			}
		}
		if p.GetFirst() > p.GetLast() {
			return apierror.InvalidArgument("allowed_ports: first %d is greater than last %d", p.GetFirst(), p.GetLast())
		}
	}
	if z := c.GetReplicaZones(); len(z) > 0 {
		if len(z) != 2 || z[0] == z[1] {
			return apierror.InvalidArgument("replica_zones must be exactly two zones within the region")
		}
		for _, zone := range z {
			if !strings.HasPrefix(zone, location+"-") {
				return apierror.InvalidArgument("replica_zones: %q is not a zone of %s", zone, location)
			}
		}
	}
	for _, r := range c.GetReadinessChecks() {
		if r.GetPort() < 0 || r.GetPort() > 65535 {
			return apierror.InvalidArgument("readiness_checks.port %d is out of range", r.GetPort())
		}
	}
	return nil
}

func nestedOK(machine string) bool {
	return strings.HasPrefix(machine, "n1-") || strings.HasPrefix(machine, "n2-")
}

func (s *Server) fillConfig(c *pb.WorkstationConfig) {
	if g := c.GetHost().GetGceInstance(); g != nil {
		// Instances are started when asked for, not kept warm.
		g.PooledInstances = 0
	}
	c.Reconciling, c.Degraded, c.Conditions = false, false, nil
	c.Etag = ""
	c.Etag = etagOf(c)
}

func (s *Server) CreateWorkstationConfig(_ context.Context, req *pb.CreateWorkstationConfigRequest) (*longrunningpb.Operation, error) {
	m := clusterRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}", req.GetParent())
	}
	if err := checkID("workstation_config_id", req.GetWorkstationConfigId()); err != nil {
		return nil, err
	}
	in := req.GetWorkstationConfig()
	if in == nil {
		return nil, apierror.InvalidArgument("workstation_config is required")
	}
	c := clone(in)
	defaults(c, m[2])
	if err := validateConfig(c, m[2]); err != nil {
		return nil, err
	}
	name := req.GetParent() + "/workstationConfigs/" + req.GetWorkstationConfigId()
	c.Name, c.Uid = name, newUUID()
	now := ts(s.now())
	c.CreateTime, c.UpdateTime, c.DeleteTime = now, now, nil
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.clusterLocked(req.GetParent()); err != nil {
		return nil, err
	}
	if _, ok := s.configs[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	s.fillConfig(c)
	if req.GetValidateOnly() {
		return s.previewOp(m[1], m[2], "create", name, c), nil
	}
	s.configs[name] = c
	return s.doneOp(m[1], m[2], "create", name, clone(c))
}

func (s *Server) GetWorkstationConfig(_ context.Context, req *pb.GetWorkstationConfigRequest) (*pb.WorkstationConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.configLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	return clone(c), nil
}

// configsUnder are the configurations of parent, a cluster or, with "-",
// every cluster of a location; the caller holds mu.
func (s *Server) configsUnder(parent string) ([]*pb.WorkstationConfig, error) {
	prefix := parent + "/workstationConfigs/"
	if m := wildConfig.FindStringSubmatch(parent); m != nil {
		prefix = "projects/" + m[1] + "/locations/" + m[2] + "/workstationClusters/"
	} else if _, err := s.clusterLocked(parent); err != nil {
		if apierror.From(err).Code == codes.InvalidArgument {
			return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}", parent)
		}
		return nil, err
	}
	var all []*pb.WorkstationConfig
	for _, k := range sortedKeys(s.configs, prefix) {
		all = append(all, clone(s.configs[k]))
	}
	return all, nil
}

func (s *Server) ListWorkstationConfigs(_ context.Context, req *pb.ListWorkstationConfigsRequest) (*pb.ListWorkstationConfigsResponse, error) {
	s.mu.Lock()
	all, err := s.configsUnder(req.GetParent())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out, next, err := listPage("ws-configs:"+req.GetParent(), req.GetFilter(), all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.ListWorkstationConfigsResponse{WorkstationConfigs: out, NextPageToken: next}, nil
}

// ListUsableWorkstationConfigs lists the configurations the caller may
// create workstations in: IAM enforcement (cmd/cloudburrow) filters them by
// workstations.workstations.create; without it every one is usable.
func (s *Server) ListUsableWorkstationConfigs(_ context.Context, req *pb.ListUsableWorkstationConfigsRequest) (*pb.ListUsableWorkstationConfigsResponse, error) {
	s.mu.Lock()
	all, err := s.configsUnder(req.GetParent())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out, next, err := listPage("ws-usable-configs:"+req.GetParent(), "", all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.ListUsableWorkstationConfigsResponse{WorkstationConfigs: out, NextPageToken: next}, nil
}

func (s *Server) UpdateWorkstationConfig(ctx context.Context, req *pb.UpdateWorkstationConfigRequest) (*longrunningpb.Operation, error) {
	in := req.GetWorkstationConfig()
	if in == nil {
		return nil, apierror.InvalidArgument("workstation_config is required")
	}
	m := configRE.FindStringSubmatch(in.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("workstation_config.name %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}/workstationConfigs/{workstation_config}", in.GetName())
	}
	s.mu.Lock()
	_, ok := s.configs[in.GetName()]
	s.mu.Unlock()
	if !ok && req.GetAllowMissing() {
		parent := in.GetName()[:strings.LastIndex(in.GetName(), "/workstationConfigs/")]
		return s.CreateWorkstationConfig(ctx, &pb.CreateWorkstationConfigRequest{Parent: parent, WorkstationConfigId: m[4],
			WorkstationConfig: in, ValidateOnly: req.GetValidateOnly()})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.configLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	if err := checkEtag(in.GetEtag(), cur.GetEtag()); err != nil {
		return nil, err
	}
	next := clone(cur)
	if err := applyMask(next, in, req.GetUpdateMask().GetPaths(), configMutable, configImmutable); err != nil {
		return nil, err
	}
	defaults(next, m[2])
	if err := validateConfig(next, m[2]); err != nil {
		return nil, err
	}
	next.UpdateTime = ts(s.now())
	s.fillConfig(next)
	if req.GetValidateOnly() {
		return s.previewOp(m[1], m[2], "update", next.Name, next), nil
	}
	s.configs[next.Name] = next
	return s.doneOp(m[1], m[2], "update", next.Name, clone(next))
}

func (s *Server) DeleteWorkstationConfig(_ context.Context, req *pb.DeleteWorkstationConfigRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	c, err := s.configLocked(req.GetName())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	m := configRE.FindStringSubmatch(req.GetName())
	if err := checkEtag(req.GetEtag(), c.GetEtag()); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if len(sortedKeys(s.workstations, req.GetName()+"/workstations/")) > 0 && !req.GetForce() {
		s.mu.Unlock()
		return nil, failedPrecondition("Workstation configuration %s has workstations; delete them first or set force", req.GetName())
	}
	if req.GetValidateOnly() {
		defer s.mu.Unlock()
		return s.previewOp(m[1], m[2], "delete", req.GetName(), c), nil
	}
	done := clone(c)
	done.DeleteTime = ts(s.now())
	op := s.startOp(m[1], m[2], "delete", req.GetName())
	out := clone(op)
	s.mu.Unlock()
	s.background(func() {
		err := s.deleteConfigNow(context.Background(), req.GetName())
		s.mu.Lock()
		defer s.mu.Unlock()
		s.finishOp(op.Name, done, err)
		_ = s.save()
	})
	return out, nil
}

// deleteConfigNow deletes a configuration and its workstations.
func (s *Server) deleteConfigNow(ctx context.Context, name string) error {
	s.mu.Lock()
	children := sortedKeys(s.workstations, name+"/workstations/")
	s.mu.Unlock()
	var errs error
	for _, w := range children {
		errs = joinErr(errs, s.deleteWorkstationNow(ctx, w))
	}
	if errs != nil {
		return errs
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.configs, name)
	s.dropPolicies(name)
	return s.save()
}

func joinErr(a, b error) error {
	if b == nil {
		return a
	}
	if a == nil {
		return b
	}
	return errors.Join(a, b)
}

// dropPolicies forgets the IAM policies of name and everything under it;
// the caller holds mu.
func (s *Server) dropPolicies(name string) {
	delete(s.policies, name)
	deletePrefix(s.policies, name+"/")
}
