package gke

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestParseMasqConfig2444: the ip-masq-agent ConfigMap's config is
// decoded over the defaults, as the agent decodes it, and refused whole
// when a CIDR is bad or there are more than 64.
func TestParseMasqConfig2444(t *testing.T) {
	def := strings.Join(DefaultNonMasqueradeCIDRs, ",")
	many := "nonMasqueradeCIDRs:\n"
	for i := 0; i < 65; i++ {
		many += fmt.Sprintf("  - 10.%d.0.0/16\n", i)
	}
	for _, c := range []struct {
		what, data string
		cidrs      string
		linkLocal  bool
		resync     time.Duration
		bad        bool
	}{
		{what: "empty", data: "", cidrs: def, resync: 60 * time.Second},
		{what: "only masqLinkLocal", data: "masqLinkLocal: true\n", cidrs: def, linkLocal: true, resync: 60 * time.Second},
		{what: "a list replaces the defaults", data: "nonMasqueradeCIDRs:\n  - 10.4.0.0/14\n  - 10.67.0.0/24\nresyncInterval: 5s\n",
			cidrs: "10.4.0.0/14,10.67.0.0/24", resync: 5 * time.Second},
		{what: "an empty list", data: "nonMasqueradeCIDRs: []\n", cidrs: "", resync: 60 * time.Second},
		{what: "milliseconds", data: "resyncInterval: 500ms\n", cidrs: def, resync: 500 * time.Millisecond},
		{what: "a bare number of seconds", data: "resyncInterval: 30\n", cidrs: def, resync: 30 * time.Second},
		{what: "a bad CIDR", data: "nonMasqueradeCIDRs:\n  - 10.4.0.0/33\n", bad: true},
		{what: "not a network address", data: "nonMasqueradeCIDRs:\n  - 10.4.0.1/14\n", bad: true},
		{what: "65 CIDRs", data: many, bad: true},
		{what: "a bad interval", data: "resyncInterval: soon\n", bad: true},
		{what: "not YAML", data: "nonMasqueradeCIDRs: [", bad: true},
	} {
		got, err := ParseMasqConfig(c.data)
		if c.bad {
			if err == nil {
				t.Errorf("%s: accepted %+v", c.what, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.what, err)
			continue
		}
		if strings.Join(got.NonMasqueradeCIDRs, ",") != c.cidrs || got.MasqLinkLocal != c.linkLocal || got.Resync() != c.resync {
			t.Errorf("%s: %+v (resync %v)", c.what, got, got.Resync())
		}
	}
	// The IPv4 destinations: link-local unless masqLinkLocal, IPv6 left out.
	c, _ := ParseMasqConfig("nonMasqueradeCIDRs: [10.4.0.0/14, 'fd00::/8']\n")
	if got := strings.Join(c.IPv4Destinations(), ","); got != "10.4.0.0/14,169.254.0.0/16" {
		t.Errorf("destinations %s", got)
	}
	c, _ = ParseMasqConfig("nonMasqueradeCIDRs: []\nmasqLinkLocal: true\n")
	if got := c.IPv4Destinations(); len(got) != 0 {
		t.Errorf("destinations %v", got)
	}
	if got := strings.Join(DefaultMasqConfig().IPv4Destinations(), ","); got != strings.Join(compute.GKENonMasqueradeCIDRs, ",") {
		t.Errorf("the defaults %s are not compute's %v", got, compute.GKENonMasqueradeCIDRs)
	}
}

// TestMasqAgentAuto2444: GKE deploys the agent in a Standard cluster
// that enforces network policy without GKE Dataplane V2.
func TestMasqAgentAuto2444(t *testing.T) {
	np := &containerpb.NetworkPolicy{Enabled: true}
	for _, c := range []struct {
		what string
		c    *containerpb.Cluster
		want bool
	}{
		{"plain", &containerpb.Cluster{}, false},
		{"network policy", &containerpb.Cluster{NetworkPolicy: np}, true},
		{"Dataplane V2", &containerpb.Cluster{NetworkPolicy: np,
			NetworkConfig: &containerpb.NetworkConfig{DatapathProvider: containerpb.DatapathProvider_ADVANCED_DATAPATH}}, false},
		{"Autopilot", &containerpb.Cluster{NetworkPolicy: np, Autopilot: &containerpb.Autopilot{Enabled: true}}, false},
	} {
		if got := MasqAgentAuto(c.c); got != c.want {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
	}
}

// podNetworks is fwNetworks that also keeps pod ranges, as cmd/
// cloudburrow's adapter does.
type podNetworks struct{ fwNetworks }

func (n podNetworks) AddPodRange(subnet, name, cidr string) error {
	return n.AddGKEPodRange(subnet, name, cidr)
}

func (n podNetworks) RemovePodRange(subnet, name string) error {
	return n.RemoveGKEPodRange(subnet, name)
}

// TestPodRangeIsASubnetSecondaryRange2444: a VPC-native cluster's pod
// range is added to its subnet as gke-CLUSTER-pods-HASH, named by its
// ipAllocationPolicy, listed IN_USE_MANAGED_POD by
// listUsableSubnetworks, and removed with the cluster; a routes-based
// cluster and one naming its own range get none.
func TestPodRangeIsASubnetSecondaryRange2444(t *testing.T) {
	ctx := context.Background()
	cs, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Call("POST", "p", "global/networks", nil, map[string]any{"name": "vpc", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Call("POST", "p", "regions/us-central1/subnetworks", nil, map[string]any{"name": "nodes", "network": "global/networks/vpc",
		"ipCidrRange": "10.1.0.0/24", "secondaryIpRanges": []any{map[string]any{"rangeName": "mine", "ipCidrRange": "10.200.0.0/16"}}}); err != nil {
		t.Fatal(err)
	}
	s, _ := newTestServer(t, "")
	s.opts.Networks = func() Networks { return podNetworks{fwNetworks{cs}} }
	parent := "projects/p/locations/us-central1-a"
	secondary := func() map[string]string {
		o, err := cs.Call("GET", "p", "regions/us-central1/subnetworks/nodes", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		l, _ := o["secondaryIpRanges"].([]any)
		for _, e := range l {
			r := e.(map[string]any)
			m[fmt.Sprint(r["rangeName"])] = fmt.Sprint(r["ipCidrRange"])
		}
		return m
	}
	create := func(name string, ip *containerpb.IPAllocationPolicy) *containerpb.Cluster {
		t.Helper()
		op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
			Name: name, InitialNodeCount: 1, Network: "vpc", Subnetwork: "nodes", IpAllocationPolicy: ip}})
		if err != nil {
			t.Fatal(err)
		}
		if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
			t.Fatalf("create %s: %v", name, done.Error)
		}
		c, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/" + name})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := create("vpcnative", &containerpb.IPAllocationPolicy{UseIpAliases: true})
	want := "gke-vpcnative-pods-" + c.GetId()[:8]
	ip := c.GetIpAllocationPolicy()
	if ip.GetClusterSecondaryRangeName() != want || ip.GetClusterIpv4CidrBlock() != c.GetClusterIpv4Cidr() || !ip.GetUseIpAliases() {
		t.Errorf("ipAllocationPolicy %v", ip)
	}
	if got := secondary(); got[want] != c.GetClusterIpv4Cidr() || got["mine"] != "10.200.0.0/16" || len(got) != 2 {
		t.Errorf("the subnet's secondary ranges %v", got)
	}
	// Without an ipAllocationPolicy too (VPC-native is the default).
	d := create("plain", nil)
	if got := secondary(); got[d.GetIpAllocationPolicy().GetClusterSecondaryRangeName()] != d.GetClusterIpv4Cidr() || len(got) != 3 {
		t.Errorf("the subnet's secondary ranges %v", got)
	}
	routes := create("routes", &containerpb.IPAllocationPolicy{UseRoutes: true})
	own := create("own", &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterSecondaryRangeName: "mine"})
	if got := secondary(); len(got) != 3 || routes.GetIpAllocationPolicy().GetClusterSecondaryRangeName() != "" ||
		own.GetIpAllocationPolicy().GetClusterSecondaryRangeName() != "mine" {
		t.Errorf("a routes-based cluster or one with its own range made a range: %v", got)
	}
	resp, err := s.ListUsableSubnetworks(ctx, &containerpb.ListUsableSubnetworksRequest{Parent: "projects/p"})
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]containerpb.UsableSubnetworkSecondaryRange_Status{}
	for _, u := range resp.GetSubnetworks() {
		for _, r := range u.GetSecondaryIpRanges() {
			st[r.GetRangeName()] = r.GetStatus()
		}
	}
	if st[want] != containerpb.UsableSubnetworkSecondaryRange_IN_USE_MANAGED_POD || st["mine"] != containerpb.UsableSubnetworkSecondaryRange_IN_USE_SHAREABLE_POD {
		t.Errorf("listUsableSubnetworks statuses %v", st)
	}
	for _, name := range []string{"vpcnative", "plain"} {
		op, err := s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: parent + "/clusters/" + name})
		if err != nil {
			t.Fatal(err)
		}
		if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
			t.Fatalf("delete %s: %v", name, done.Error)
		}
	}
	if got := secondary(); len(got) != 1 || got["mine"] == "" {
		t.Errorf("after the deletes: %v", got)
	}
}
