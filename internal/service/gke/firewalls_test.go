package gke

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// fwNetworks is Compute Engine as cmd/cloudburrow's adapter gives it.
type fwNetworks struct{ *compute.Server }

func (n fwNetworks) UsableSubnetworks(project string) []UsableSubnet {
	var out []UsableSubnet
	for _, sn := range n.ListSubnetworks(project) {
		out = append(out, UsableSubnet{Subnetwork: sn.Name, Network: sn.Network, IPCIDRRange: sn.IPCIDRRange, Secondary: sn.Secondary,
			StackType: sn.StackType, IPv6CIDRRange: sn.IPv6CIDRRange})
	}
	return out
}

func (n fwNetworks) SetClusterFirewalls(f FirewallSpec) error {
	_, err := n.SetGKEClusterFirewalls(compute.GKEClusterFirewalls{Network: f.Network, Subnetwork: f.Subnetwork, Prefix: f.Prefix,
		NodeTag: f.NodeTag, PodRange: f.PodRange, ExtraPodRanges: f.ExtraPodRanges, MasterRange: f.MasterRange, IPv6Range: f.IPv6Range})
	return err
}

func (n fwNetworks) DeleteClusterFirewalls(network, prefix string) error {
	return n.DeleteGKEClusterFirewalls(network, prefix)
}

// TestClusterFirewallsAndPrivateClusters (#2365): a cluster's automatic
// firewall rules are made with it and removed with it; a private
// cluster's control plane range is checked, gets the -master rule, and
// its private endpoint is an address of the range.
func TestClusterFirewallsAndPrivateClusters(t *testing.T) {
	ctx := context.Background()
	cs, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, body string }{
		{"global/networks", "vpc"},
		{"regions/us-central1/subnetworks", "nodes"},
	} {
		b := map[string]any{"name": c.body, "autoCreateSubnetworks": false}
		if c.body == "nodes" {
			b = map[string]any{"name": "nodes", "network": "global/networks/vpc", "ipCidrRange": "10.1.0.0/24"}
		}
		if _, err := cs.Call("POST", "p", c.path, nil, b); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := newTestServer(t, "")
	s.opts.Networks = func() Networks { return fwNetworks{cs} }
	parent := "projects/p/locations/us-central1-a"
	create := func(name string, pc *containerpb.PrivateClusterConfig) (*containerpb.Operation, error) {
		return s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
			Name: name, InitialNodeCount: 1, Network: "vpc", Subnetwork: "nodes", PrivateClusterConfig: pc}})
	}
	for _, c := range []struct {
		what string
		pc   *containerpb.PrivateClusterConfig
	}{
		{"a range without private nodes", &containerpb.PrivateClusterConfig{MasterIpv4CidrBlock: "172.16.0.0/28"}},
		{"a private endpoint without private nodes", &containerpb.PrivateClusterConfig{EnablePrivateEndpoint: true}},
		{"a /24", &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: "172.16.0.0/24"}},
		{"not a network address", &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: "172.16.0.1/28"}},
		{"IPv6", &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: "fd00::/28"}},
		{"the subnet's range", &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: "10.1.0.16/28"}},
	} {
		_, err := create("bad", c.pc)
		wantCode(t, c.what, err, codes.InvalidArgument)
	}
	op, err := create("priv", &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: "172.16.0.32/28"})
	if err != nil {
		t.Fatal(err)
	}
	if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
		t.Fatalf("create: %v", done.Error)
	}
	c, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/priv"})
	if err != nil {
		t.Fatal(err)
	}
	pc := c.GetPrivateClusterConfig()
	if pc.GetPrivateEndpoint() != "172.16.0.34" || pc.GetPublicEndpoint() != c.GetEndpoint() {
		t.Errorf("privateClusterConfig %v", pc)
	}
	if ip := c.GetControlPlaneEndpointsConfig().GetIpEndpointsConfig(); !ip.GetEnabled() || !ip.GetEnablePublicEndpoint() ||
		ip.GetPrivateEndpoint() != "172.16.0.34" || ip.GetPublicEndpoint() != c.GetEndpoint() {
		t.Errorf("ipEndpointsConfig %v", ip)
	}
	// A network and subnetwork given as relative names, as Terraform
	// sends them, are the cluster's networkConfig as they are.
	op, err = s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{Name: "paths", InitialNodeCount: 1,
		Network: "projects/p/global/networks/vpc", Subnetwork: "projects/p/regions/us-central1/subnetworks/nodes"}})
	if err != nil {
		t.Fatal(err)
	}
	wait(t, s, "p", "us-central1-a", op)
	pc2, _ := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/paths"})
	if nc := pc2.GetNetworkConfig(); nc.GetNetwork() != "projects/p/global/networks/vpc" || nc.GetSubnetwork() != "projects/p/regions/us-central1/subnetworks/nodes" {
		t.Errorf("networkConfig from relative names: %v", nc)
	}
	op, _ = s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: parent + "/clusters/paths"})
	wait(t, s, "p", "us-central1-a", op)
	_, err = create("again", &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: "172.16.0.32/28"})
	wantCode(t, "another cluster's range", err, codes.InvalidArgument)

	prefix := "gke-priv-" + c.GetId()[:8]
	names := func() []string {
		out, err := cs.Call("GET", "p", "global/firewalls", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var l []string
		items, _ := out["items"].([]any)
		for _, it := range items {
			if n, _ := it.(map[string]any)["name"].(string); strings.HasPrefix(n, "gke-") {
				l = append(l, n)
			}
		}
		return l
	}
	if got := strings.Join(names(), ","); got != strings.Join([]string{prefix + "-all", prefix + "-exkubelet", prefix + "-inkubelet", prefix + "-master", prefix + "-vms"}, ",") {
		t.Errorf("the cluster's rules: %s", got)
	}
	m, err := cs.Call("GET", "p", "global/firewalls/"+prefix+"-master", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if src := fmt.Sprint(m["sourceRanges"]); src != "[172.16.0.32/28]" {
		t.Errorf("-master: %v", m)
	}
	op, err = s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: parent + "/clusters/priv"})
	if err != nil {
		t.Fatal(err)
	}
	if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
		t.Fatalf("delete: %v", done.Error)
	}
	if got := names(); len(got) != 0 {
		t.Errorf("after the delete: %v", got)
	}
}

// TestDualStackClusterIPv6AllRule (#2365, round 3): a cluster of stack
// type IPV4_IPV6 needs a dual-stack subnet, reports its IPv6 range as
// subnetIpv6CidrBlock and gets GKE's -ipv6-all rule from it, removed with
// the cluster.
func TestDualStackClusterIPv6AllRule(t *testing.T) {
	ctx := context.Background()
	cs, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"global/networks", map[string]any{"name": "v6", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true}},
		{"regions/us-central1/subnetworks", map[string]any{"name": "ds", "network": "global/networks/v6", "ipCidrRange": "10.2.0.0/24",
			"stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"}},
		{"regions/us-central1/subnetworks", map[string]any{"name": "v4", "network": "global/networks/v6", "ipCidrRange": "10.3.0.0/24"}},
	} {
		if _, err := cs.Call("POST", "p", c.path, nil, c.body); err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
	}
	s, _ := newTestServer(t, "")
	s.opts.Networks = func() Networks { return fwNetworks{cs} }
	parent := "projects/p/locations/us-central1-a"
	create := func(name, sub string) (*containerpb.Operation, error) {
		return s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
			Name: name, InitialNodeCount: 1, Network: "v6", Subnetwork: sub,
			IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, StackType: containerpb.StackType_IPV4_IPV6}}})
	}
	_, err = create("bad", "v4")
	wantCode(t, "an IPv4 subnet", err, codes.InvalidArgument)
	op, err := create("ds", "ds")
	if err != nil {
		t.Fatal(err)
	}
	if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
		t.Fatalf("create: %v", done.Error)
	}
	c, _ := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/ds"})
	sub, _ := cs.Call("GET", "p", "regions/us-central1/subnetworks/ds", nil, nil)
	v6, _ := sub["ipv6CidrRange"].(string)
	if v6 == "" || c.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock() != v6 || c.GetIpAllocationPolicy().GetStackType() != containerpb.StackType_IPV4_IPV6 {
		t.Fatalf("ipAllocationPolicy %v (subnet's IPv6 range %q)", c.GetIpAllocationPolicy(), v6)
	}
	name := "gke-ds-" + c.GetId()[:8] + "-ipv6-all"
	r, err := cs.Call("GET", "p", "global/firewalls/"+name, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(r["sourceRanges"]) != "["+v6+"]" || !strings.Contains(fmt.Sprint(r["allowed"]), "IPProtocol:58") || fmt.Sprint(r["targetTags"]) != "[gke-ds-"+c.GetId()[:8]+"-node]" {
		t.Errorf("-ipv6-all: %v", r)
	}
	op, _ = s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: parent + "/clusters/ds"})
	wait(t, s, "p", "us-central1-a", op)
	if _, err := cs.Call("GET", "p", "global/firewalls/"+name, nil, nil); err == nil {
		t.Errorf("-ipv6-all is left after the cluster's deletion")
	}
}
