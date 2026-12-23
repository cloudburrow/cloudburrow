package workstations

import (
	"context"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/workstations/apiv1/workstationspb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// clusterMutable are the update_mask paths of a cluster; clusterImmutable
// are those the reference marks Immutable.
var (
	clusterMutable = []string{"display_name", "annotations", "labels", "private_cluster_config.allowed_projects",
		"gateway_config", "workstation_authorization_url", "workstation_launch_url"}
	clusterImmutable = map[string]bool{"network": true, "subnetwork": true, "private_cluster_config.enable_private_endpoint": true,
		"domain_config": true, "tags": true, "name": true, "uid": true, "create_time": true}
)

// clusterLocked is the cluster named name; the caller holds mu.
func (s *Server) clusterLocked(name string) (*pb.WorkstationCluster, error) {
	if !clusterRE.MatchString(name) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}", name)
	}
	c, ok := s.clusters[name]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	return c, nil
}

// fillCluster sets a cluster's output fields; the caller holds mu.
func (s *Server) fillCluster(c *pb.WorkstationCluster) {
	if pc := c.GetPrivateClusterConfig(); pc != nil {
		pc.ClusterHostname, pc.ServiceAttachmentUri = "", ""
		if pc.GetEnablePrivateEndpoint() {
			// The name the cluster's workstations are served under; there is
			// no Private Service Connect attachment here.
			pc.ClusterHostname = clusterLabel(c) + "." + HostDomain
		}
	}
	c.Reconciling, c.Degraded, c.Conditions = false, false, nil
	c.Etag = ""
	c.Etag = etagOf(c)
}

func (s *Server) checkNetwork(ctx context.Context, project string, c *pb.WorkstationCluster) error {
	if s.opts.Network == nil || (c.GetNetwork() == "" && c.GetSubnetwork() == "") {
		return nil
	}
	if err := s.opts.Network(ctx, project, c.GetNetwork(), c.GetSubnetwork()); err != nil {
		return apierror.InvalidArgument("%v", err)
	}
	return nil
}

func (s *Server) CreateWorkstationCluster(ctx context.Context, req *pb.CreateWorkstationClusterRequest) (*longrunningpb.Operation, error) {
	project, location, err := checkParent(req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("workstation_cluster_id", req.GetWorkstationClusterId()); err != nil {
		return nil, err
	}
	in := req.GetWorkstationCluster()
	if in == nil {
		return nil, apierror.InvalidArgument("workstation_cluster is required")
	}
	if err := s.checkNetwork(ctx, project, in); err != nil {
		return nil, err
	}
	name := req.GetParent() + "/workstationClusters/" + req.GetWorkstationClusterId()
	c := clone(in)
	c.Name, c.Uid = name, newUUID()
	now := ts(s.now())
	c.CreateTime, c.UpdateTime, c.DeleteTime = now, now, nil
	c.ControlPlaneIp = ""
	// Tags are input only.
	c.Tags = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.clusters[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	s.fillCluster(c)
	if req.GetValidateOnly() {
		return s.previewOp(project, location, "create", name, c), nil
	}
	s.clusters[name] = c
	return s.doneOp(project, location, "create", name, clone(c))
}

func (s *Server) GetWorkstationCluster(_ context.Context, req *pb.GetWorkstationClusterRequest) (*pb.WorkstationCluster, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.clusterLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	return clone(c), nil
}

func (s *Server) ListWorkstationClusters(_ context.Context, req *pb.ListWorkstationClustersRequest) (*pb.ListWorkstationClustersResponse, error) {
	if _, _, err := checkParent(req.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var all []*pb.WorkstationCluster
	for _, k := range sortedKeys(s.clusters, req.GetParent()+"/workstationClusters/") {
		all = append(all, clone(s.clusters[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("ws-clusters:"+req.GetParent(), req.GetFilter(), all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.ListWorkstationClustersResponse{WorkstationClusters: out, NextPageToken: next}, nil
}

func (s *Server) UpdateWorkstationCluster(ctx context.Context, req *pb.UpdateWorkstationClusterRequest) (*longrunningpb.Operation, error) {
	in := req.GetWorkstationCluster()
	if in == nil {
		return nil, apierror.InvalidArgument("workstation_cluster is required")
	}
	m := clusterRE.FindStringSubmatch(in.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("workstation_cluster.name %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}", in.GetName())
	}
	s.mu.Lock()
	cur, ok := s.clusters[in.GetName()]
	s.mu.Unlock()
	if !ok && req.GetAllowMissing() {
		parent := "projects/" + m[1] + "/locations/" + m[2]
		return s.CreateWorkstationCluster(ctx, &pb.CreateWorkstationClusterRequest{Parent: parent, WorkstationClusterId: m[3],
			WorkstationCluster: in, ValidateOnly: req.GetValidateOnly()})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.clusterLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	if err := checkEtag(in.GetEtag(), cur.GetEtag()); err != nil {
		return nil, err
	}
	next := clone(cur)
	if err := applyMask(next, in, req.GetUpdateMask().GetPaths(), clusterMutable, clusterImmutable); err != nil {
		return nil, err
	}
	next.UpdateTime = ts(s.now())
	s.fillCluster(next)
	if req.GetValidateOnly() {
		return s.previewOp(m[1], m[2], "update", next.Name, next), nil
	}
	s.clusters[next.Name] = next
	return s.doneOp(m[1], m[2], "update", next.Name, clone(next))
}

func (s *Server) DeleteWorkstationCluster(ctx context.Context, req *pb.DeleteWorkstationClusterRequest) (*longrunningpb.Operation, error) {
	m := clusterRE.FindStringSubmatch(req.GetName())
	s.mu.Lock()
	c, err := s.clusterLocked(req.GetName())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := checkEtag(req.GetEtag(), c.GetEtag()); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	children := sortedKeys(s.configs, req.GetName()+"/workstationConfigs/")
	if len(children) > 0 && !req.GetForce() {
		s.mu.Unlock()
		return nil, failedPrecondition("Workstation cluster %s has workstation configurations; delete them first or set force", req.GetName())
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
		var errs error
		for _, cfg := range children {
			errs = joinErr(errs, s.deleteConfigNow(context.Background(), cfg))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if errs == nil {
			delete(s.clusters, req.GetName())
			s.dropPolicies(req.GetName())
		}
		s.finishOp(op.Name, done, errs)
		_ = s.save()
	})
	return out, nil
}
