package gke

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// poolRangeBackend records each pool's range and each cluster's ranges
// (PoolPodRanger).
type poolRangeBackend struct {
	Backend
	mu     sync.Mutex
	pools  map[string]string
	ranges map[string][]string
}

func (b *poolRangeBackend) ConfigurePoolPodRange(_ context.Context, kind, pool, cidr string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pools[kind+"/"+pool] = cidr
	return nil
}

func (b *poolRangeBackend) SetClusterPodRanges(_ context.Context, kind string, ranges []string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ranges[kind] = append([]string(nil), ranges...)
	return nil
}

// TestPodRanges2665: additional pod ranges (discontiguous multi-Pod CIDR)
// at creation and through UpdateCluster, node pools on a named range or a
// range GKE makes, their nodes' ranges of it, the -all firewall rule's
// sources, utilization, every documented refusal, and a user-managed pod
// range shared by two clusters.
func TestPodRanges2665(t *testing.T) {
	ctx := context.Background()
	var s *Server
	cs, err := compute.New(compute.Options{SecondaryRangeUsers: func(subnet, name string) []string { return s.SecondaryRangeUsers(subnet, name) }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Call("POST", "p", "global/networks", nil, map[string]any{"name": "vpc", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Call("POST", "p", "regions/us-central1/subnetworks", nil, map[string]any{"name": "nodes", "network": "global/networks/vpc",
		"ipCidrRange": "10.1.0.0/24", "secondaryIpRanges": []any{
			map[string]any{"rangeName": "pods", "ipCidrRange": "10.200.0.0/23"},
			map[string]any{"rangeName": "more", "ipCidrRange": "10.202.0.0/22"},
			map[string]any{"rangeName": "extra", "ipCidrRange": "10.204.0.0/20"},
			map[string]any{"rangeName": "small", "ipCidrRange": "10.205.0.0/25"},
			map[string]any{"rangeName": "svc", "ipCidrRange": "10.201.0.0/20"},
			map[string]any{"rangeName": "shared", "ipCidrRange": "10.206.0.0/20"},
		}}); err != nil {
		t.Fatal(err)
	}
	s, _ = newTestServer(t, "")
	be := &poolRangeBackend{Backend: s.backend, pools: map[string]string{}, ranges: map[string][]string{}}
	s.backend = be
	s.opts.Networks = func() Networks { return podNetworks{fwNetworks{cs}} }
	parent := "projects/p/locations/us-central1-a"
	cname := parent + "/clusters/multi"
	kind := KindName(s.opts.Instance, cname)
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
	done := func(what string, op *containerpb.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if d := wait(t, s, "p", "us-central1-a", op); d.Error != nil {
			t.Fatalf("%s: %v", what, d.Error)
		}
	}
	refused := func(what string, code codes.Code, err error) {
		t.Helper()
		if status.Code(err) != code {
			t.Errorf("%s: %v, want %v", what, err, code)
		}
	}
	get := func() *containerpb.Cluster {
		t.Helper()
		c, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: cname})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	pool := func(name string, nodes int32, maxPods int64, nc *containerpb.NodeNetworkConfig) *containerpb.NodePool {
		return &containerpb.NodePool{Name: name, InitialNodeCount: nodes, NetworkConfig: nc,
			MaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: maxPods}}
	}
	addPool := func(np *containerpb.NodePool) error {
		t.Helper()
		op, err := s.CreateNodePool(ctx, &containerpb.CreateNodePoolRequest{Parent: cname, NodePool: np})
		if err != nil {
			return err
		}
		if d := wait(t, s, "p", "us-central1-a", op); d.Error != nil {
			return fmt.Errorf("%s", d.Error.GetMessage())
		}
		return nil
	}
	update := func(add, remove []string) error {
		t.Helper()
		u := &containerpb.ClusterUpdate{}
		if add != nil {
			u.AdditionalPodRangesConfig = &containerpb.AdditionalPodRangesConfig{PodRangeNames: add}
		}
		if remove != nil {
			u.RemovedAdditionalPodRangesConfig = &containerpb.AdditionalPodRangesConfig{PodRangeNames: remove}
		}
		op, err := s.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: cname, Update: u})
		if err != nil {
			return err
		}
		if d := wait(t, s, "p", "us-central1-a", op); d.Error != nil {
			return fmt.Errorf("%s", d.Error.GetMessage())
		}
		return nil
	}
	allRule := func() []string {
		t.Helper()
		c := get()
		o, err := cs.Call("GET", "p", "global/firewalls/"+firewallPrefix(c)+"-all", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range o["sourceRanges"].([]any) {
			out = append(out, fmt.Sprint(r))
		}
		return out
	}

	// A cluster on "pods" (a /23: two nodes of 110 pods), with "more" as
	// an additional range from the start.
	op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: "multi", Network: "vpc", Subnetwork: "nodes", NodePools: []*containerpb.NodePool{pool("default-pool", 1, 0, nil)},
		IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterSecondaryRangeName: "pods", ServicesSecondaryRangeName: "svc",
			AdditionalPodRangesConfig: &containerpb.AdditionalPodRangesConfig{PodRangeNames: []string{"more"}}}}})
	done("create", op, err)
	c := get()
	ip := c.GetIpAllocationPolicy()
	if got := ip.GetAdditionalPodRangesConfig().GetPodRangeNames(); len(got) != 1 || got[0] != "more" {
		t.Fatalf("additional ranges %v", got)
	}
	if ip.GetDefaultPodIpv4RangeUtilization() != 0.5 {
		t.Errorf("default range utilization %v, want 0.5 (one /24 of a /23)", ip.GetDefaultPodIpv4RangeUtilization())
	}
	if nc := c.GetNodePools()[0].GetNetworkConfig(); nc.GetPodRange() != "pods" || nc.GetPodIpv4CidrBlock() != "10.200.0.0/23" || nc.GetPodIpv4RangeUtilization() != 0.5 {
		t.Errorf("default pool's range %v", nc)
	}
	if got := strings.Join(allRule(), ","); got != "10.200.0.0/23,10.202.0.0/22" {
		t.Errorf("-all rule sources %s", got)
	}

	// A pool of no range of its own that no longer fits the default range
	// takes the additional one.
	if err := addPool(pool("auto", 2, 0, nil)); err != nil {
		t.Fatal(err)
	}
	c = get()
	auto := findPool(c, "auto")
	if nc := auto.GetNetworkConfig(); nc.GetPodRange() != "more" || nc.GetPodIpv4CidrBlock() != "10.202.0.0/22" || nc.GetPodIpv4RangeUtilization() != 0.5 {
		t.Errorf("auto pool's range %v", nc)
	}
	if ri := c.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeInfo(); len(ri) != 1 || ri[0].GetRangeName() != "more" || ri[0].GetUtilization() != 0.5 {
		t.Errorf("podRangeInfo %v", ri)
	}
	// GetNodePool and ListNodePools report the pool's range and
	// utilization as GetCluster does.
	if np, err := s.GetNodePool(ctx, &containerpb.GetNodePoolRequest{Name: cname + "/nodePools/auto"}); err != nil ||
		np.GetNetworkConfig().GetPodRange() != "more" || np.GetNetworkConfig().GetPodIpv4RangeUtilization() != 0.5 {
		t.Errorf("GetNodePool: %v %v", np.GetNetworkConfig(), err)
	}
	if l, err := s.ListNodePools(ctx, &containerpb.ListNodePoolsRequest{Parent: cname}); err != nil || findPool(&containerpb.Cluster{NodePools: l.GetNodePools()}, "auto").GetNetworkConfig().GetPodIpv4RangeUtilization() != 0.5 {
		t.Errorf("ListNodePools: %v %v", l, err)
	}
	if be.pools[kind+"/auto"] != "10.202.0.0/22" {
		t.Errorf("backend pool range %v", be.pools)
	}

	// A pool on a named range (gcloud --pod-ipv4-range): its nodes' ranges
	// sized by its maximum pods (/26 for 32).
	if err := addPool(pool("named", 3, 32, &containerpb.NodeNetworkConfig{PodRange: "extra"})); err != nil {
		t.Fatal(err)
	}
	c = get()
	if nc := findPool(c, "named").GetNetworkConfig(); nc.GetPodRange() != "extra" || nc.GetPodIpv4CidrBlock() != "10.204.0.0/20" ||
		math.Abs(nc.GetPodIpv4RangeUtilization()-3.0*64/4096) > 1e-9 {
		t.Errorf("named pool's range %v", nc)
	}
	if got := strings.Join(be.ranges[kind], ","); got != "10.200.0.0/23,10.202.0.0/22,10.204.0.0/20" {
		t.Errorf("cluster ranges %s", got)
	}
	if got := strings.Join(allRule(), ","); got != "10.200.0.0/23,10.202.0.0/22,10.204.0.0/20" {
		t.Errorf("-all rule sources after the named pool %s", got)
	}

	// A pool on a range GKE makes (gcloud --create-pod-ipv4-range).
	if err := addPool(pool("made", 1, 0, &containerpb.NodeNetworkConfig{CreatePodRange: true, PodIpv4CidrBlock: "10.210.0.0/21"})); err != nil {
		t.Fatal(err)
	}
	made := findPool(get(), "made").GetNetworkConfig()
	if !strings.HasPrefix(made.GetPodRange(), "gke-multi-made-pods-") || secondary()[made.GetPodRange()] != "10.210.0.0/21" {
		t.Errorf("made pool's range %v, subnet %v", made, secondary())
	}
	if err := addPool(pool("sized", 1, 0, &containerpb.NodeNetworkConfig{CreatePodRange: true, PodRange: "sized-pods", PodIpv4CidrBlock: "/22"})); err != nil {
		t.Fatal(err)
	}
	if r := secondary()["sized-pods"]; !strings.HasSuffix(r, "/22") {
		t.Errorf("a /22 made range is %q", r)
	}

	// The documented refusals.
	refused("a range too small for a node pool", codes.InvalidArgument, addPool(pool("x", 1, 8, &containerpb.NodeNetworkConfig{PodRange: "small"})))
	refused("a missing range", codes.InvalidArgument, addPool(pool("x", 1, 0, &containerpb.NodeNetworkConfig{PodRange: "nope"})))
	refused("the Services range", codes.InvalidArgument, addPool(pool("x", 1, 0, &containerpb.NodeNetworkConfig{PodRange: "svc"})))
	refused("a made range over the subnet's", codes.InvalidArgument, addPool(pool("x", 1, 0, &containerpb.NodeNetworkConfig{CreatePodRange: true, PodIpv4CidrBlock: "10.204.0.0/21"})))
	refused("a made /25", codes.InvalidArgument, addPool(pool("x", 1, 0, &containerpb.NodeNetworkConfig{CreatePodRange: true, PodIpv4CidrBlock: "10.220.0.0/25"})))
	refused("a made range of an existing name", codes.AlreadyExists, addPool(pool("x", 1, 0, &containerpb.NodeNetworkConfig{CreatePodRange: true, PodRange: "extra"})))
	refused("a block without create_pod_range", codes.InvalidArgument, addPool(pool("x", 1, 0, &containerpb.NodeNetworkConfig{PodIpv4CidrBlock: "10.220.0.0/22"})))
	refused("nodes that do not fit their range", codes.ResourceExhausted, addPool(pool("x", 5, 0, &containerpb.NodeNetworkConfig{CreatePodRange: true, PodIpv4CidrBlock: "10.220.0.0/22"})))

	// UpdateCluster: add, refuse, remove.
	refused("adding a range already added", codes.InvalidArgument, update([]string{"more"}, nil))
	refused("adding the default range", codes.InvalidArgument, update([]string{"pods"}, nil))
	refused("adding a missing range", codes.InvalidArgument, update([]string{"nope"}, nil))
	refused("adding the Services range", codes.InvalidArgument, update([]string{"svc"}, nil))
	refused("removing a range a pool uses", codes.FailedPrecondition, update(nil, []string{"more"}))
	refused("removing a range not added", codes.InvalidArgument, update(nil, []string{"small"}))
	if _, err := s.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: cname, Update: &containerpb.ClusterUpdate{
		AdditionalPodRangesConfig: &containerpb.AdditionalPodRangesConfig{PodRangeNames: []string{"small"}}, DesiredLoggingService: "none"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("additional ranges with another change: %v", err)
	}
	if err := update([]string{"small"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := get().GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames(); strings.Join(got, ",") != "more,small" {
		t.Errorf("after adding small: %v", got)
	}
	if !strings.Contains(strings.Join(allRule(), ","), "10.205.0.0/25") {
		t.Errorf("-all rule lacks the added range: %v", allRule())
	}
	// A range a cluster uses cannot leave the subnet.
	if users := s.SecondaryRangeUsers("projects/p/regions/us-central1/subnetworks/nodes", "small"); len(users) != 1 {
		t.Errorf("users of small %v", users)
	}
	if err := update(nil, []string{"small"}); err != nil {
		t.Fatal(err)
	}
	if got := get().GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames(); strings.Join(got, ",") != "more" {
		t.Errorf("after removing small: %v", got)
	}

	// ListUsableSubnetworks reports the ranges in use.
	us, err := s.ListUsableSubnetworks(ctx, &containerpb.ListUsableSubnetworksRequest{Parent: "projects/p"})
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]containerpb.UsableSubnetworkSecondaryRange_Status{}
	for _, sn := range us.GetSubnetworks() {
		for _, r := range sn.GetSecondaryIpRanges() {
			st[r.GetRangeName()] = r.GetStatus()
		}
	}
	if st["more"] != containerpb.UsableSubnetworkSecondaryRange_IN_USE_SHAREABLE_POD || st["extra"] != containerpb.UsableSubnetworkSecondaryRange_IN_USE_SHAREABLE_POD ||
		st[made.GetPodRange()] != containerpb.UsableSubnetworkSecondaryRange_IN_USE_MANAGED_POD || st["small"] != containerpb.UsableSubnetworkSecondaryRange_UNUSED {
		t.Errorf("usable subnetwork statuses %v", st)
	}

	// Deleting the made pool removes its range.
	op, err = s.DeleteNodePool(ctx, &containerpb.DeleteNodePoolRequest{Name: cname + "/nodePools/made"})
	done("delete made", op, err)
	if _, ok := secondary()[made.GetPodRange()]; ok {
		t.Errorf("made range left behind: %v", secondary())
	}

	// Another cluster: an additional or pool range is not shareable; a
	// user-managed default range is, and shows IN_USE_SHAREABLE_POD.
	try := func(name string, ip *containerpb.IPAllocationPolicy, pools ...*containerpb.NodePool) error {
		t.Helper()
		if pools == nil {
			pools = []*containerpb.NodePool{pool("default-pool", 1, 0, nil)}
		}
		op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
			Name: name, Network: "vpc", Subnetwork: "nodes", IpAllocationPolicy: ip, NodePools: pools}})
		if err != nil {
			return err
		}
		if d := wait(t, s, "p", "us-central1-a", op); d.Error != nil {
			return fmt.Errorf("%s", d.Error.GetMessage())
		}
		return nil
	}
	refused("another cluster's additional range as a default", codes.InvalidArgument, try("o1", &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterSecondaryRangeName: "more"}))
	refused("another cluster's pool range as additional", codes.InvalidArgument, try("o2", &containerpb.IPAllocationPolicy{UseIpAliases: true,
		AdditionalPodRangesConfig: &containerpb.AdditionalPodRangesConfig{PodRangeNames: []string{"extra"}}}))
	refused("additional ranges on a routes-based cluster", codes.InvalidArgument, try("o3", &containerpb.IPAllocationPolicy{UseRoutes: true,
		AdditionalPodRangesConfig: &containerpb.AdditionalPodRangesConfig{PodRangeNames: []string{"small"}}}))
	if err := try("share1", &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterSecondaryRangeName: "shared"}); err != nil {
		t.Fatal(err)
	}
	if err := try("share2", &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterSecondaryRangeName: "shared"}); err != nil {
		t.Fatalf("a shared pod range: %v", err)
	}
	if users := s.SecondaryRangeUsers("projects/p/regions/us-central1/subnetworks/nodes", "shared"); len(users) != 2 {
		t.Errorf("users of shared %v", users)
	}
}
