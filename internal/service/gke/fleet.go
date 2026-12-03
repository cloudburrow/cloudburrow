package gke

import (
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// A cluster's fleet registration (#2357 round 5): Cluster.fleet, as
// "Register a GKE cluster to your fleet" describes it (read 2026-12-02:
// https://docs.cloud.google.com/kubernetes-engine/fleet-management/docs/register/gke):
//
//   - fleet.project, set at creation (gcloud's --enable-fleet or
//     --fleet-project, Terraform's fleet { project }) or by an update's
//     desired_fleet, registers the cluster to that project's fleet. "This
//     will also become the cluster's membership name", and "Registering a
//     cluster by using the Google Cloud CLI gives your cluster a regional
//     membership location by default": the membership is
//     projects/FLEET/locations/REGION/memberships/CLUSTER, REGION the
//     cluster's region.
//   - fleet.membership is output only, in the format
//     //gkehub.googleapis.com/projects/*/locations/*/memberships/*
//     (the Cluster reference). It names the fleet project by number here,
//     as the GKE Hub API's own keys do (UNVERIFIED, re-read 2026-12-02: the
//     reference does not say which).
//   - The project "cannot be changed after the cluster has been
//     registered" (the field's reference); desired_fleet with an empty
//     project (gcloud's --clear-fleet-project) unregisters it.
//
// The memberships are the GKE Hub API's (internal/service/gkehub), read
// from here through FleetMembers.

// FleetMember is a cluster registered to a fleet.
type FleetMember struct {
	// Membership is projects/FLEET/locations/REGION/memberships/CLUSTER.
	Membership string
	// FleetProject is the fleet host project as given (an ID or a number).
	FleetProject string
	// Region is the membership's location, the cluster's region.
	Region string
	// Cluster is projects/P/locations/L/clusters/C.
	Cluster string
	// ClusterID is the cluster's id, the membership's unique ID.
	ClusterID string
	// Kind is the kind cluster's name.
	Kind string
	// Network is the cluster's network, projects/P/global/networks/N.
	Network string
	// Running is whether the cluster is RUNNING (or DEGRADED).
	Running bool
	// Created is when the cluster was registered (RFC 3339).
	Created string
	// Lightweight is fleet.membership_type LIGHTWEIGHT.
	Lightweight bool
}

// membershipID is the membership's name under its fleet project.
func membershipName(fleetProject, clusterLocation, cluster string) string {
	return "projects/" + fleetProject + "/locations/" + regionOf(clusterLocation) + "/memberships/" + cluster
}

// projectNumber is project's number, as the membership names its fleet.
func projectNumber(project string) string {
	if _, err := strconv.ParseInt(project, 10, 64); err == nil {
		return project
	}
	return strconv.FormatInt(resource.ProjectNumber(project), 10)
}

// checkFleet checks a fleet registration as given.
func checkFleet(f *containerpb.Fleet) error {
	if f == nil {
		return nil
	}
	switch f.GetMembershipType() {
	case containerpb.Fleet_MEMBERSHIP_TYPE_UNSPECIFIED, containerpb.Fleet_LIGHTWEIGHT:
	default:
		return status.Errorf(codes.InvalidArgument, "Fleet membership type %v is not supported.", f.GetMembershipType())
	}
	return nil
}

// sameFleet is whether two fleet project names are the same project (an
// ID and its number are).
func sameFleet(a, b string) bool { return a == b || projectNumber(a) == projectNumber(b) }

// registerFleetLocked sets c's fleet from f (its project, membership type
// and the output membership), refusing a membership another cluster
// already has.
func (s *Server) registerFleetLocked(c *containerpb.Cluster, self, location string, f *containerpb.Fleet) error {
	if f == nil || f.GetProject() == "" {
		c.Fleet = nil
		return nil
	}
	if err := checkFleet(f); err != nil {
		return err
	}
	want := membershipName(projectNumber(f.GetProject()), location, c.GetName())
	for name, e := range s.clusters {
		if name == self || e.cluster.GetFleet().GetProject() == "" {
			continue
		}
		if membershipName(projectNumber(e.cluster.GetFleet().GetProject()), e.cluster.GetLocation(), e.cluster.GetName()) == want {
			return status.Errorf(codes.AlreadyExists, "The fleet of project %q already has a membership %q in %s: cluster %s is registered as it.",
				f.GetProject(), c.GetName(), regionOf(location), name)
		}
	}
	c.Fleet = &containerpb.Fleet{Project: f.GetProject(), MembershipType: f.GetMembershipType(),
		Membership: "//gkehub.googleapis.com/" + want}
	return nil
}

// updateFleetLocked applies an update's desired_fleet.
func (s *Server) updateFleetLocked(e *entry, name string, f *containerpb.Fleet) error {
	c := e.cluster
	cur := c.GetFleet().GetProject()
	switch {
	case f.GetProject() == "":
		c.Fleet = nil
		return nil
	case cur != "" && !sameFleet(cur, f.GetProject()):
		return status.Errorf(codes.FailedPrecondition,
			"The cluster is registered to the fleet of project %q: its fleet project cannot be changed after the cluster has been registered. Clear it first.", cur)
	}
	if err := checkFleet(f); err != nil {
		return err
	}
	keep := c.GetFleet()
	if err := s.registerFleetLocked(c, name, c.GetLocation(), f); err != nil {
		return err
	}
	if keep != nil && sameFleet(keep.GetProject(), f.GetProject()) {
		c.Fleet.Project = keep.GetProject()
	}
	return nil
}

// FleetMembers are the clusters registered to a fleet, by membership.
func (s *Server) FleetMembers() []FleetMember {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []FleetMember
	for name, e := range s.clusters {
		f := e.cluster.GetFleet()
		if f.GetProject() == "" || e.cluster.GetStatus() == containerpb.Cluster_STOPPING {
			continue
		}
		created := e.extra.FleetRegistered
		if created == "" {
			created = e.cluster.GetCreateTime()
		}
		out = append(out, FleetMember{
			Membership:   membershipName(f.GetProject(), e.cluster.GetLocation(), e.cluster.GetName()),
			FleetProject: f.GetProject(),
			Region:       regionOf(e.cluster.GetLocation()),
			Cluster:      name,
			ClusterID:    e.cluster.GetId(),
			Kind:         e.kind,
			Network:      e.cluster.GetNetworkConfig().GetNetwork(),
			Running: e.cluster.GetStatus() == containerpb.Cluster_RUNNING ||
				e.cluster.GetStatus() == containerpb.Cluster_DEGRADED,
			Created:     created,
			Lightweight: f.GetMembershipType() == containerpb.Fleet_LIGHTWEIGHT,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Membership < out[j].Membership })
	return out
}

// fleetUpdate answers an update whose only change is desired_fleet.
func (s *Server) fleetUpdate(p parsed, u *containerpb.ClusterUpdate) (*containerpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.readyLocked(p)
	if err != nil {
		return nil, err
	}
	name := resourceName(p.project, p.location, p.cluster)
	before := proto.Clone(e.cluster).(*containerpb.Cluster).GetFleet()
	if err := s.updateFleetLocked(e, name, u.GetDesiredFleet()); err != nil {
		return nil, err
	}
	if before.GetProject() == "" && e.cluster.GetFleet().GetProject() != "" {
		e.extra.FleetRegistered = s.stamp()
	}
	if e.cluster.GetFleet().GetProject() == "" {
		e.extra.FleetRegistered = ""
	}
	op := s.doneOpLocked(p, containerpb.Operation_UPDATE_CLUSTER, e.cluster.SelfLink)
	return op, nil
}

// isFleetOnly is whether an update sets desired_fleet and nothing else.
func isFleetOnly(set []string) bool {
	return len(set) == 1 && strings.TrimSpace(set[0]) == "desired_fleet"
}
