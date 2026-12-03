package gke

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// TestClusterFleetRegistration2357: fleet.project at creation registers
// the cluster as a regional membership named after it; desired_fleet
// registers, clears, refuses another project and must be alone; two
// clusters cannot share a membership.
func TestClusterFleetRegistration2357(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestServer(t, "")
	create := func(project, location, name string, f *containerpb.Fleet) error {
		op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: "projects/" + project + "/locations/" + location,
			Cluster: &containerpb.Cluster{Name: name, InitialNodeCount: 1, Fleet: f}})
		if err != nil {
			return err
		}
		wait(t, s, project, location, op)
		return nil
	}
	if err := create("p1", "us-central1-a", "c1", &containerpb.Fleet{Project: "fleet-host"}); err != nil {
		t.Fatal(err)
	}
	c, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: "projects/p1/locations/us-central1-a/clusters/c1"})
	if err != nil {
		t.Fatal(err)
	}
	num := strconv.FormatInt(resource.ProjectNumber("fleet-host"), 10)
	if want := "//gkehub.googleapis.com/projects/" + num + "/locations/us-central1/memberships/c1"; c.GetFleet().GetMembership() != want ||
		c.GetFleet().GetProject() != "fleet-host" {
		t.Errorf("fleet = %v, want membership %s", c.GetFleet(), want)
	}
	ms := s.FleetMembers()
	if len(ms) != 1 || ms[0].Membership != "projects/fleet-host/locations/us-central1/memberships/c1" || ms[0].Region != "us-central1" ||
		!ms[0].Running || ms[0].Cluster != "projects/p1/locations/us-central1-a/clusters/c1" || ms[0].Created == "" {
		t.Errorf("members = %+v", ms)
	}
	// The same membership from another project's cluster.
	err = create("p2", "us-central1-b", "c1", &containerpb.Fleet{Project: num})
	wantCode(t, "shared membership", err, codes.AlreadyExists)
	err = create("p2", "us-central1-b", "c3", &containerpb.Fleet{Project: "fleet-host", MembershipType: containerpb.Fleet_MembershipType(9)})
	wantCode(t, "bad membership type", err, codes.InvalidArgument)

	// An unregistered cluster, registered by an update.
	if err := create("p1", "europe-west1", "c2", nil); err != nil {
		t.Fatal(err)
	}
	name := "projects/p1/locations/europe-west1/clusters/c2"
	upd := func(u *containerpb.ClusterUpdate) error {
		op, err := s.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: u})
		if err != nil {
			return err
		}
		wait(t, s, "p1", "europe-west1", op)
		return nil
	}
	if err := upd(&containerpb.ClusterUpdate{DesiredFleet: &containerpb.Fleet{Project: "p1"}}); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if !strings.HasSuffix(c.GetFleet().GetMembership(), "/locations/europe-west1/memberships/c2") {
		t.Errorf("updated fleet = %v", c.GetFleet())
	}
	wantCode(t, "another fleet", upd(&containerpb.ClusterUpdate{DesiredFleet: &containerpb.Fleet{Project: "other"}}), codes.FailedPrecondition)
	wantCode(t, "not alone", upd(&containerpb.ClusterUpdate{DesiredFleet: &containerpb.Fleet{Project: "p1"},
		DesiredReleaseChannel: &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_STABLE}}), codes.InvalidArgument)
	if len(s.FleetMembers()) != 2 {
		t.Errorf("members = %+v", s.FleetMembers())
	}
	// --clear-fleet-project.
	if err := upd(&containerpb.ClusterUpdate{DesiredFleet: &containerpb.Fleet{}}); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if c.GetFleet() != nil || len(s.FleetMembers()) != 1 {
		t.Errorf("cleared fleet = %v, members %+v", c.GetFleet(), s.FleetMembers())
	}
}
