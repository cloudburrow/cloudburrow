package gke

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestControlPlaneAccess (#2365, round 3): a peering private cluster gets
// its peering's name and a private endpoint of its /28; a Private Service
// Connect one an address of its subnet, freed with it; authorized
// networks are checked (IPv4 ranges, at most 100) and kept in both of
// their places; global access is for private clusters only; updates
// change authorized networks, global access and the private endpoint,
// which becomes the cluster's endpoint; NodeNetworks reports it all.
func TestControlPlaneAccess(t *testing.T) {
	ctx := context.Background()
	cs, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"global/networks", map[string]any{"name": "vpc", "autoCreateSubnetworks": false}},
		{"regions/us-central1/subnetworks", map[string]any{"name": "sub", "network": "global/networks/vpc", "ipCidrRange": "10.10.0.0/24"}},
	} {
		if _, err := cs.Call("POST", "p", c.path, nil, c.body); err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
	}
	s, _ := newTestServer(t, "")
	s.opts.Networks = func() Networks { return fwNetworks{cs} }
	parent := "projects/p/locations/us-central1-a"
	blocks := func(cidrs ...string) []*containerpb.MasterAuthorizedNetworksConfig_CidrBlock {
		var out []*containerpb.MasterAuthorizedNetworksConfig_CidrBlock
		for _, c := range cidrs {
			out = append(out, &containerpb.MasterAuthorizedNetworksConfig_CidrBlock{CidrBlock: c, DisplayName: "n"})
		}
		return out
	}
	create := func(c *containerpb.Cluster) (*containerpb.Cluster, error) {
		t.Helper()
		c.InitialNodeCount, c.Network, c.Subnetwork = 1, "vpc", "sub"
		c.IpAllocationPolicy = &containerpb.IPAllocationPolicy{UseIpAliases: true}
		op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: c})
		if err != nil {
			return nil, err
		}
		if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
			t.Fatalf("create %s: %v", c.Name, done.Error)
		}
		return s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/" + c.Name})
	}
	// Checks.
	many := make([]string, 101)
	for i := range many {
		many[i] = fmt.Sprintf("10.20.%d.0/24", i)
	}
	_, err = create(&containerpb.Cluster{Name: "many", MasterAuthorizedNetworksConfig: &containerpb.MasterAuthorizedNetworksConfig{Enabled: true, CidrBlocks: blocks(many...)}})
	wantCode(t, "101 authorized networks", err, codes.InvalidArgument)
	_, err = create(&containerpb.Cluster{Name: "host", MasterAuthorizedNetworksConfig: &containerpb.MasterAuthorizedNetworksConfig{Enabled: true, CidrBlocks: blocks("10.0.0.1/8")}})
	wantCode(t, "a range with host bits", err, codes.InvalidArgument)
	_, err = create(&containerpb.Cluster{Name: "pub", PrivateClusterConfig: &containerpb.PrivateClusterConfig{
		MasterGlobalAccessConfig: &containerpb.PrivateClusterMasterGlobalAccessConfig{Enabled: true}}})
	wantCode(t, "global access on a public cluster", err, codes.InvalidArgument)

	// VPC Network Peering.
	c, err := create(&containerpb.Cluster{Name: "peer", PrivateClusterConfig: &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: "172.16.0.32/28"},
		ControlPlaneEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig{IpEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig{
			AuthorizedNetworksConfig: &containerpb.MasterAuthorizedNetworksConfig{Enabled: true, CidrBlocks: blocks("192.0.2.0/24"), PrivateEndpointEnforcementEnabled: proto.Bool(true)}}}})
	if err != nil {
		t.Fatal(err)
	}
	pc := c.GetPrivateClusterConfig()
	_, r, _ := net.ParseCIDR("172.16.0.32/28")
	if !strings.HasPrefix(pc.GetPeeringName(), "gke-n") || !strings.HasSuffix(pc.GetPeeringName(), "-peer") || !r.Contains(net.ParseIP(pc.GetPrivateEndpoint())) {
		t.Errorf("privateClusterConfig %v", pc)
	}
	if a := c.GetMasterAuthorizedNetworksConfig(); !a.GetEnabled() || len(a.GetCidrBlocks()) != 1 || !a.GetPrivateEndpointEnforcementEnabled() {
		t.Errorf("masterAuthorizedNetworksConfig not mirrored: %v", a)
	}
	if c.GetEndpoint() == pc.GetPrivateEndpoint() || pc.GetPublicEndpoint() == "" {
		t.Errorf("endpoint %q, public %q", c.GetEndpoint(), pc.GetPublicEndpoint())
	}
	var nn NodeNetwork
	for _, n := range s.NodeNetworks() {
		if n.Cluster == parent+"/clusters/peer" {
			nn = n
		}
	}
	cp := nn.ControlPlane
	if cp.PrivateEndpoint != pc.GetPrivateEndpoint() || cp.Range != "172.16.0.32/28" || cp.Peering != pc.GetPeeringName() || !cp.Enforce ||
		fmt.Sprint(cp.Authorized) != "[192.0.2.0/24]" || cp.PublicHost || len(cp.ClusterRanges) != 2 || cp.ClusterRanges[0] != "10.10.0.0/24" || cp.Region != "us-central1" {
		t.Errorf("control plane %+v", cp)
	}

	update := func(u *containerpb.ClusterUpdate) *containerpb.Cluster {
		t.Helper()
		op, err := s.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: parent + "/clusters/peer", Update: u})
		if err != nil {
			t.Fatalf("update %v: %v", u, err)
		}
		wait(t, s, "p", "us-central1-a", op)
		c, _ := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/peer"})
		return c
	}
	c = update(&containerpb.ClusterUpdate{DesiredMasterAuthorizedNetworksConfig: &containerpb.MasterAuthorizedNetworksConfig{Enabled: true, CidrBlocks: blocks("127.0.0.1/32", "10.30.0.0/16")}})
	if got := c.GetControlPlaneEndpointsConfig().GetIpEndpointsConfig().GetAuthorizedNetworksConfig().GetCidrBlocks(); len(got) != 2 {
		t.Errorf("authorized networks after update: %v", got)
	}
	c = update(&containerpb.ClusterUpdate{DesiredPrivateClusterConfig: &containerpb.PrivateClusterConfig{
		MasterGlobalAccessConfig: &containerpb.PrivateClusterMasterGlobalAccessConfig{Enabled: true}}})
	if !c.GetPrivateClusterConfig().GetMasterGlobalAccessConfig().GetEnabled() || !c.GetControlPlaneEndpointsConfig().GetIpEndpointsConfig().GetGlobalAccess() {
		t.Errorf("global access: %v", c.GetPrivateClusterConfig())
	}
	public := c.GetEndpoint()
	c = update(&containerpb.ClusterUpdate{DesiredEnablePrivateEndpoint: proto.Bool(true)})
	if c.GetEndpoint() != c.GetPrivateClusterConfig().GetPrivateEndpoint() || c.GetControlPlaneEndpointsConfig().GetIpEndpointsConfig().GetEnablePublicEndpoint() {
		t.Errorf("with the private endpoint on, endpoint %q (%v)", c.GetEndpoint(), c.GetControlPlaneEndpointsConfig())
	}
	for _, n := range s.NodeNetworks() {
		if n.Cluster == parent+"/clusters/peer" && (n.ControlPlane.PublicHost || !n.ControlPlane.GlobalAccess) {
			t.Errorf("control plane with the private endpoint on: %+v", n.ControlPlane)
		}
	}
	c = update(&containerpb.ClusterUpdate{DesiredControlPlaneEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig{
		IpEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig{EnablePublicEndpoint: proto.Bool(true)}}})
	if c.GetEndpoint() != public || c.GetPrivateClusterConfig().GetEnablePrivateEndpoint() {
		t.Errorf("public endpoint back: %q, want %q", c.GetEndpoint(), public)
	}

	// Private Service Connect.
	c, err = create(&containerpb.Cluster{Name: "psc", PrivateClusterConfig: &containerpb.PrivateClusterConfig{EnablePrivateNodes: true}})
	if err != nil {
		t.Fatal(err)
	}
	pc = c.GetPrivateClusterConfig()
	_, sub, _ := net.ParseCIDR("10.10.0.0/24")
	if pc.GetPeeringName() != "" || !sub.Contains(net.ParseIP(pc.GetPrivateEndpoint())) {
		t.Errorf("a Private Service Connect cluster: %v", pc)
	}
	if ip, _ := cs.ReserveControlPlaneAddress("other", "projects/p/regions/us-central1/subnetworks/sub"); ip == pc.GetPrivateEndpoint() {
		t.Errorf("the endpoint's address %s was given again", ip)
	}
	cs.ReleaseControlPlaneAddress("other")
	op, _ := s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: parent + "/clusters/psc"})
	wait(t, s, "p", "us-central1-a", op)
	if ip, _ := cs.ReserveControlPlaneAddress("again", "projects/p/regions/us-central1/subnetworks/sub"); ip != pc.GetPrivateEndpoint() {
		t.Errorf("the deleted cluster's endpoint %s was not freed (got %s)", pc.GetPrivateEndpoint(), ip)
	}
}
