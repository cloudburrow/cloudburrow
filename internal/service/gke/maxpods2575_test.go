package gke

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxPodsBackend records what the API asks of a backend whose nodes take
// ranges of their pools' sizes (#2575).
type maxPodsBackend struct {
	Backend
	mu     sync.Mutex
	old    bool
	pools  map[string][2]int // kind/pool -> maxPods, bits
	cpPods map[string]string
}

func (b *maxPodsBackend) ConfigurePodsPerNode(_ context.Context, kind, pool string, maxPods, bits int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pools[kind+"/"+pool] = [2]int{maxPods, bits}
	return nil
}

func (b *maxPodsBackend) AssignsPodRanges(string) bool { return !b.old }

func (b *maxPodsBackend) SetControlPlanePodRange(kind, cidr string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cpPods[kind] = cidr
}

// TestPodRangeBits2575: a node's range for Q pods is
// /(31 - ceil(log2(Q))), flexible-pod-cidr's table.
func TestPodRangeBits2575(t *testing.T) {
	for _, c := range []struct {
		lo, hi int64
		bits   int
	}{{8, 8, 28}, {9, 16, 27}, {17, 32, 26}, {33, 64, 25}, {65, 128, 24}, {129, 256, 23}, {257, 512, 22}} {
		for q := c.lo; q <= c.hi; q++ {
			if got := podRangeBits(q); got != c.bits {
				t.Errorf("%d pods: /%d, want /%d", q, got, c.bits)
			}
		}
	}
}

// TestMaxPodsPerNode2575: a cluster's default maximum pods per node is 110
// when not given and its node pools take it unless they give their own;
// each pool reports its nodes' range size; the backend is told both; a
// pod range holds as many nodes as their ranges fit, down to a /28 of one
// node of 8 pods; a Standard control plane takes a range outside the
// cluster's; the documented refusals; additional pod ranges stay 501.
func TestMaxPodsPerNode2575(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestServer(t, "")
	be := &maxPodsBackend{Backend: s.backend, pools: map[string][2]int{}, cpPods: map[string]string{}}
	s.backend = be
	parent := "projects/p/locations/us-central1-a"
	try := func(c *containerpb.Cluster) (*containerpb.Cluster, error) {
		t.Helper()
		op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: c})
		if err != nil {
			return nil, err
		}
		if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
			t.Fatalf("create %s: %v", c.Name, done.Error)
		}
		return s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/" + c.Name})
	}
	pool := func(name string, n int32, q int64) *containerpb.NodePool {
		np := &containerpb.NodePool{Name: name, InitialNodeCount: n}
		if q != 0 {
			np.MaxPodsConstraint = &containerpb.MaxPodsConstraint{MaxPodsPerNode: q}
		}
		return np
	}
	pods := func(r string) *containerpb.IPAllocationPolicy {
		return &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterIpv4CidrBlock: r}
	}
	refused := func(what string, code codes.Code, err error) {
		t.Helper()
		if status.Code(err) != code {
			t.Errorf("%s: %v, want %v", what, err, code)
		}
	}
	poolOf := func(c *containerpb.Cluster, name string) *containerpb.NodePool {
		t.Helper()
		np := findPool(c, name)
		if np == nil {
			t.Fatalf("%s has no pool %s", c.GetName(), name)
		}
		return np
	}
	want := func(c *containerpb.Cluster, name string, q int64, bits int32) {
		t.Helper()
		np := poolOf(c, name)
		if np.GetMaxPodsConstraint().GetMaxPodsPerNode() != q || np.GetPodIpv4CidrSize() != bits {
			t.Errorf("%s/%s: max pods %v, podIpv4CidrSize %d; want %d, /%d", c.GetName(), name, np.GetMaxPodsConstraint(), np.GetPodIpv4CidrSize(), q, bits)
		}
		be.mu.Lock()
		got := be.pools[KindName(s.opts.Instance, parent+"/clusters/"+c.GetName())+"/"+name]
		be.mu.Unlock()
		if got != [2]int{int(q), int(bits)} {
			t.Errorf("%s/%s: the backend was told %v", c.GetName(), name, got)
		}
	}

	// GKE's default: 110 pods, a /24 per node.
	def, err := try(&containerpb.Cluster{Name: "def", InitialNodeCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	if def.GetDefaultMaxPodsConstraint().GetMaxPodsPerNode() != 110 {
		t.Errorf("default max pods %v", def.GetDefaultMaxPodsConstraint())
	}
	want(def, "default-pool", 110, 24)
	cp := be.cpPods[KindName(s.opts.Instance, parent+"/clusters/def")]
	if p, err := netip.ParsePrefix(cp); err != nil || p.Bits() != 24 || p.Overlaps(netip.MustParsePrefix(def.GetClusterIpv4Cidr())) ||
		!netip.MustParsePrefix("10.96.0.0/12").Contains(p.Addr()) || netip.MustParsePrefix("10.96.0.0/16").Contains(p.Addr()) {
		t.Errorf("the control plane's pod range %q (the cluster's %s)", cp, def.GetClusterIpv4Cidr())
	}

	// The smallest: a /28 for one node of 8 pods.
	tiny, err := try(&containerpb.Cluster{Name: "tiny", InitialNodeCount: 1, IpAllocationPolicy: pods("10.61.0.0/28"),
		DefaultMaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: 8}})
	if err != nil {
		t.Fatalf("a /28 of one node of 8 pods: %v", err)
	}
	if tiny.GetClusterIpv4Cidr() != "10.61.0.0/28" || tiny.GetDefaultMaxPodsConstraint().GetMaxPodsPerNode() != 8 {
		t.Errorf("tiny: %s, %v", tiny.GetClusterIpv4Cidr(), tiny.GetDefaultMaxPodsConstraint())
	}
	want(tiny, "default-pool", 8, 28)
	cpTiny := be.cpPods[KindName(s.opts.Instance, parent+"/clusters/tiny")]
	if cpTiny == "" || netip.MustParsePrefix(cpTiny).Overlaps(netip.MustParsePrefix("10.61.0.0/28")) {
		t.Errorf("tiny's control plane's pod range %q", cpTiny)
	}

	// Pools: their own maximum, or the cluster's default. A /24 (256
	// addresses) holds two nodes of 32 pods (/26s, 128), four of 8 (/28s,
	// 64) and one of 16 (a /27, 32): 224.
	mixed, err := try(&containerpb.Cluster{Name: "mixed", IpAllocationPolicy: pods("10.62.0.0/24"),
		DefaultMaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: 32},
		NodePools:                []*containerpb.NodePool{pool("a", 2, 0), pool("b", 4, 8), pool("c", 1, 16)}})
	if err != nil {
		t.Fatalf("a /24 of two /26s, four /28s and a /27: %v", err)
	}
	want(mixed, "a", 32, 26)
	want(mixed, "b", 8, 28)
	want(mixed, "c", 16, 27)
	addPool := func(np *containerpb.NodePool) error {
		t.Helper()
		op, err := s.CreateNodePool(ctx, &containerpb.CreateNodePoolRequest{Parent: parent + "/clusters/mixed", NodePool: np})
		if err != nil {
			return err
		}
		if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
			t.Fatalf("create pool %s: %v", np.Name, done.Error)
		}
		return nil
	}
	// 32 addresses left: a node of 32 pods (a /26) does not fit, nor one
	// of the cluster's default; one of 9 to 16 pods (a /27) does.
	refused("a pool of a /26 node in 32 addresses", codes.ResourceExhausted, addPool(pool("d", 1, 32)))
	refused("a pool of the cluster's default in 32 addresses", codes.ResourceExhausted, addPool(pool("d", 1, 0)))
	if err := addPool(pool("e", 1, 9)); err != nil {
		t.Fatalf("a pool of a /27 node in 32 addresses: %v", err)
	}
	got, _ := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/mixed"})
	want(got, "e", 9, 27)
	// Full: no pool grows.
	_, err = s.SetNodePoolSize(ctx, &containerpb.SetNodePoolSizeRequest{Name: parent + "/clusters/mixed/nodePools/b", NodeCount: 5})
	refused("growing a pool of a full range", codes.ResourceExhausted, err)
	// A pool of the cluster's default inherits it.
	op, err := s.CreateNodePool(ctx, &containerpb.CreateNodePoolRequest{Parent: parent + "/clusters/def", NodePool: pool("more", 1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	wait(t, s, "p", "us-central1-a", op)
	got, _ = s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/def"})
	want(got, "more", 110, 24)

	// The refusals.
	_, err = try(&containerpb.Cluster{Name: "r", InitialNodeCount: 2, IpAllocationPolicy: pods("10.63.0.0/28"),
		DefaultMaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: 8}})
	refused("a /28 of two nodes of 8 pods", codes.ResourceExhausted, err)
	_, err = try(&containerpb.Cluster{Name: "r", InitialNodeCount: 1, IpAllocationPolicy: pods("10.63.0.0/26")})
	refused("a /26 of a node of 110 pods", codes.ResourceExhausted, err)
	_, err = try(&containerpb.Cluster{Name: "r", InitialNodeCount: 1, IpAllocationPolicy: pods("10.63.0.0/29"),
		DefaultMaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: 8}})
	refused("a /29 pod range", codes.InvalidArgument, err)
	for _, q := range []int64{7, 513, -1} {
		_, err = try(&containerpb.Cluster{Name: "r", InitialNodeCount: 1, DefaultMaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: q}})
		refused(fmt.Sprintf("a default of %d pods", q), codes.InvalidArgument, err)
		_, err = try(&containerpb.Cluster{Name: "r", NodePools: []*containerpb.NodePool{pool("p", 1, q)}})
		refused(fmt.Sprintf("a pool's maximum of %d pods", q), codes.InvalidArgument, err)
	}
	_, err = try(&containerpb.Cluster{Name: "r", InitialNodeCount: 1, IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseRoutes: true},
		DefaultMaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: 64}})
	refused("a routes-based cluster's default", codes.InvalidArgument, err)
	_, err = try(&containerpb.Cluster{Name: "r", IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseRoutes: true},
		NodePools: []*containerpb.NodePool{pool("p", 1, 64)}})
	refused("a routes-based cluster's pool's", codes.InvalidArgument, err)
	op, err = s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", Cluster: &containerpb.Cluster{
		Name: "r", Autopilot: &containerpb.Autopilot{Enabled: true}, DefaultMaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: 64}}})
	refused("an Autopilot cluster's default", codes.InvalidArgument, err)
	// Additional pod ranges and a pool's own (#2665, podranges2665_test.go)
	// need ranges of the cluster's subnet, which this test's has none of.
	_, err = try(&containerpb.Cluster{Name: "r", InitialNodeCount: 1, IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true,
		AdditionalPodRangesConfig: &containerpb.AdditionalPodRangesConfig{PodRangeNames: []string{"more-pods"}}}})
	refused("additional pod ranges of no subnet", codes.InvalidArgument, err)
	np := pool("own", 1, 0)
	np.NetworkConfig = &containerpb.NodeNetworkConfig{CreatePodRange: true, PodIpv4CidrBlock: "10.64.0.0/20"}
	refused("a node pool's own pod range of no subnet", codes.InvalidArgument, addPool(np))

	// A cluster made before #2575 gives every node a /24: a pool of
	// another size is not served there.
	be.mu.Lock()
	be.old = true
	be.mu.Unlock()
	op, err = s.CreateNodePool(ctx, &containerpb.CreateNodePoolRequest{Parent: parent + "/clusters/def", NodePool: pool("small", 1, 8)})
	refused("a pool of 8 pods on a cluster made before #2575", codes.Unimplemented, err)
	if op, err = s.CreateNodePool(ctx, &containerpb.CreateNodePoolRequest{Parent: parent + "/clusters/def", NodePool: pool("dflt", 1, 110)}); err != nil {
		t.Errorf("a pool of 110 pods on a cluster made before #2575: %v", err)
	} else {
		wait(t, s, "p", "us-central1-a", op)
	}
}
