package gke

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// svcRangeBackend is the fake backend that records each kind cluster's
// Services range (ServiceRangeSetter).
type svcRangeBackend struct {
	Backend
	mu  sync.Mutex
	got map[string]string
}

func (b *svcRangeBackend) SetServiceRange(kind, cidr string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.got[kind] = cidr
}

// TestServicesAndPodRanges2546: a cluster's Services take GKE's managed
// 34.118.224.0/20 by default, a /N of it for a size, a GKE-managed
// gke-CLUSTER-services-HASH secondary range for a range, or a named
// secondary range of the subnet; its pods a given range, a free range of
// a given size or a named secondary range; refusals as documented (and
// CloudBurrow's own limits as 501; a range too small for the nodes of
// its pools' sizes, #2575, as GKE's exhausted IP space); a range a cluster uses cannot be
// removed or changed by subnetworks.patch; a cluster made before #2444
// gets its pod range back as a secondary range.
func TestServicesAndPodRanges2546(t *testing.T) {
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
			map[string]any{"rangeName": "pods", "ipCidrRange": "10.200.0.0/16"},
			map[string]any{"rangeName": "svc", "ipCidrRange": "10.201.0.0/20"},
			map[string]any{"rangeName": "huge", "ipCidrRange": "10.128.0.0/15"},
			map[string]any{"rangeName": "tiny", "ipCidrRange": "10.202.0.0/26"},
			map[string]any{"rangeName": "spare", "ipCidrRange": "10.203.0.0/20"},
		}}); err != nil {
		t.Fatal(err)
	}
	s, _ = newTestServer(t, "")
	be := &svcRangeBackend{Backend: s.backend, got: map[string]string{}}
	s.backend = be
	s.opts.Networks = func() Networks { return podNetworks{fwNetworks{cs}} }
	parent := "projects/p/locations/us-central1-a"
	subnet := "projects/p/regions/us-central1/subnetworks/nodes"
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
	try := func(name string, ip *containerpb.IPAllocationPolicy) (*containerpb.Cluster, error) {
		t.Helper()
		op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
			Name: name, InitialNodeCount: 1, Network: "vpc", Subnetwork: "nodes", IpAllocationPolicy: ip}})
		if err != nil {
			return nil, err
		}
		if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
			t.Fatalf("create %s: %v", name, done.Error)
		}
		return s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/" + name})
	}
	create := func(name string, ip *containerpb.IPAllocationPolicy) *containerpb.Cluster {
		t.Helper()
		c, err := try(name, ip)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return c
	}
	refused := func(what string, code codes.Code, ip *containerpb.IPAllocationPolicy) {
		t.Helper()
		if _, err := try("refused", ip); status.Code(err) != code {
			t.Errorf("%s: %v, want %v", what, err, code)
		}
	}
	del := func(name string) {
		t.Helper()
		op, err := s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: parent + "/clusters/" + name})
		if err != nil {
			t.Fatal(err)
		}
		if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
			t.Fatalf("delete %s: %v", name, done.Error)
		}
	}

	// GKE's managed range by default, with no secondary range.
	def := create("def", nil)
	if def.GetServicesIpv4Cidr() != "34.118.224.0/20" || def.GetIpAllocationPolicy().GetServicesIpv4CidrBlock() != "34.118.224.0/20" ||
		def.GetIpAllocationPolicy().GetServicesSecondaryRangeName() != "" {
		t.Errorf("default Services range %q, %v", def.GetServicesIpv4Cidr(), def.GetIpAllocationPolicy())
	}
	if be.got[KindName(s.opts.Instance, parent+"/clusters/def")] != "34.118.224.0/20" {
		t.Errorf("kind's Services range %v", be.got)
	}
	// A size: the first /N of it.
	if c := create("size", &containerpb.IPAllocationPolicy{UseIpAliases: true, ServicesIpv4CidrBlock: "/24"}); c.GetServicesIpv4Cidr() != "34.118.224.0/24" {
		t.Errorf("a /24 Services range is %q", c.GetServicesIpv4Cidr())
	}
	refused("a /19 of the managed range", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesIpv4CidrBlock: "/19"})
	refused("a /28 of the managed range", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesIpv4CidrBlock: "/28"})
	// A range: a GKE-managed secondary range, removed with the cluster.
	rng := create("rng", &containerpb.IPAllocationPolicy{UseIpAliases: true, ServicesIpv4CidrBlock: "10.210.0.0/20"})
	svcName := "gke-rng-services-" + rng.GetId()[:8]
	if rng.GetServicesIpv4Cidr() != "10.210.0.0/20" || rng.GetIpAllocationPolicy().GetServicesSecondaryRangeName() != svcName || secondary()[svcName] != "10.210.0.0/20" {
		t.Errorf("a given Services range: %q %v %v", rng.GetServicesIpv4Cidr(), rng.GetIpAllocationPolicy(), secondary())
	}
	refused("a /15 Services range", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesIpv4CidrBlock: "10.212.0.0/15"})
	refused("a /29 Services range", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesIpv4CidrBlock: "10.212.0.0/29"})
	refused("a Services range over the subnet's", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesIpv4CidrBlock: "10.200.0.0/20"})
	refused("not a network address", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesIpv4CidrBlock: "10.212.0.1/20"})
	// Named ranges for both.
	named := create("named", &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterSecondaryRangeName: "pods", ServicesSecondaryRangeName: "svc"})
	if named.GetClusterIpv4Cidr() != "10.200.0.0/16" || named.GetServicesIpv4Cidr() != "10.201.0.0/20" ||
		named.GetIpAllocationPolicy().GetClusterIpv4CidrBlock() != "10.200.0.0/16" || named.GetIpAllocationPolicy().GetServicesIpv4CidrBlock() != "10.201.0.0/20" {
		t.Errorf("named ranges: pods %q Services %q %v", named.GetClusterIpv4Cidr(), named.GetServicesIpv4Cidr(), named.GetIpAllocationPolicy())
	}
	refused("a Services range in use", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesSecondaryRangeName: "svc"})
	refused("a Services range that is a cluster's pods'", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesSecondaryRangeName: "pods"})
	// A user-managed pod range is shareable (#2665): the second cluster
	// takes its nodes' ranges of it too.
	if sh := create("shared", &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterSecondaryRangeName: "pods"}); sh.GetClusterIpv4Cidr() != "10.200.0.0/16" {
		t.Errorf("a shared pod range: %q", sh.GetClusterIpv4Cidr())
	}
	del("shared")
	refused("a missing range", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ClusterSecondaryRangeName: "nope"})
	refused("a /15 Services range by name", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ServicesSecondaryRangeName: "huge"})
	// Since #2575 a node takes a range of its pool's size (a /24 for 110
	// pods), so a /26 holds no node of 110 pods: GKE's IP space is
	// exhausted.
	refused("a pod range of 64 addresses for a node of 110 pods", codes.ResourceExhausted, &containerpb.IPAllocationPolicy{ClusterSecondaryRangeName: "tiny"})
	refused("one range for both", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ClusterSecondaryRangeName: "spare", ServicesSecondaryRangeName: "spare"})
	refused("a name and a range", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ClusterSecondaryRangeName: "spare", ClusterIpv4CidrBlock: "10.60.0.0/16"})
	refused("a name on a routes-based cluster", codes.InvalidArgument, &containerpb.IPAllocationPolicy{UseRoutes: true, ServicesSecondaryRangeName: "spare"})
	del("size")
	// Pods: a range, a size.
	pr := create("podrange", &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterIpv4CidrBlock: "10.60.0.0/16"})
	if pr.GetClusterIpv4Cidr() != "10.60.0.0/16" || secondary()[pr.GetIpAllocationPolicy().GetClusterSecondaryRangeName()] != "10.60.0.0/16" {
		t.Errorf("a given pod range: %q %v", pr.GetClusterIpv4Cidr(), secondary())
	}
	ps := create("podsize", &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterIpv4CidrBlock: "/20"})
	if !strings.HasPrefix(ps.GetClusterIpv4Cidr(), "10.") || !strings.HasSuffix(ps.GetClusterIpv4Cidr(), "/20") {
		t.Errorf("a /20 pod range is %q", ps.GetClusterIpv4Cidr())
	}
	del("podsize")
	refused("a pod range over another's", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ClusterIpv4CidrBlock: "10.60.128.0/17"})
	refused("a /25 pod range for a node of 110 pods", codes.ResourceExhausted, &containerpb.IPAllocationPolicy{ClusterIpv4CidrBlock: "/25"})
	refused("a /29 pod range, smaller than the smallest", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ClusterIpv4CidrBlock: "/29"})
	refused("a /8 pod range", codes.InvalidArgument, &containerpb.IPAllocationPolicy{ClusterIpv4CidrBlock: "/8"})
	refused("the instance's pod range", codes.Unimplemented, &containerpb.IPAllocationPolicy{ClusterIpv4CidrBlock: "10.244.0.0/16"})

	// The usable subnetworks list the Services ranges in use.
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
	if st["svc"] != containerpb.UsableSubnetworkSecondaryRange_IN_USE_SERVICE || st[svcName] != containerpb.UsableSubnetworkSecondaryRange_IN_USE_SERVICE ||
		st["spare"] != containerpb.UsableSubnetworkSecondaryRange_UNUSED {
		t.Errorf("listUsableSubnetworks statuses %v", st)
	}

	// subnetworks.patch: a range in use is neither removed nor changed;
	// an unused one is removed.
	patch := func(keep func(name, cidr string) (string, bool)) error {
		o, err := cs.Call("GET", "p", "regions/us-central1/subnetworks/nodes", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var l []any
		for _, e := range o["secondaryIpRanges"].([]any) {
			r := e.(map[string]any)
			if c, ok := keep(fmt.Sprint(r["rangeName"]), fmt.Sprint(r["ipCidrRange"])); ok {
				l = append(l, map[string]any{"rangeName": r["rangeName"], "ipCidrRange": c})
			}
		}
		_, err = cs.Call("PATCH", "p", "regions/us-central1/subnetworks/nodes", nil, map[string]any{"fingerprint": o["fingerprint"], "secondaryIpRanges": l})
		return err
	}
	inUse := func(err error) bool {
		return err != nil && compute.ErrorStatus(err) == 400 && strings.Contains(err.Error(), "is already being used by '"+parent+"/clusters/")
	}
	for _, r := range []string{"pods", "svc", svcName, pr.GetIpAllocationPolicy().GetClusterSecondaryRangeName()} {
		if err := patch(func(n, c string) (string, bool) { return c, n != r }); !inUse(err) {
			t.Errorf("removing %s: %v", r, err)
		}
	}
	if err := patch(func(n, c string) (string, bool) {
		if n == "svc" {
			return "10.201.0.0/21", true
		}
		return c, true
	}); !inUse(err) {
		t.Errorf("changing svc's range: %v", err)
	}
	if err := patch(func(n, c string) (string, bool) { return c, n != "spare" }); err != nil {
		t.Errorf("removing an unused range: %v", err)
	}
	if got := s.SecondaryRangeUsers(subnet, "svc"); len(got) != 1 || got[0] != parent+"/clusters/named" {
		t.Errorf("SecondaryRangeUsers(svc) = %v", got)
	}

	// A cluster made before #2444: its range comes back.
	pre := def.GetIpAllocationPolicy().GetClusterSecondaryRangeName()
	s.mu.Lock()
	s.clusters[parent+"/clusters/def"].cluster.IpAllocationPolicy.ClusterSecondaryRangeName = ""
	s.refreshRangeUsesLocked()
	s.mu.Unlock()
	if err := podNetworks.RemovePodRange(podNetworks{fwNetworks{cs}}, subnet, pre); err != nil {
		t.Fatal(err)
	}
	s.BackfillPodRanges()
	got, _ := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/def"})
	if got.GetIpAllocationPolicy().GetClusterSecondaryRangeName() != pre || secondary()[pre] != def.GetClusterIpv4Cidr() {
		t.Errorf("backfilled %v, subnet %v", got.GetIpAllocationPolicy(), secondary())
	}

	del("rng")
	if _, ok := secondary()[svcName]; ok {
		t.Errorf("the Services range outlived its cluster: %v", secondary())
	}
}
