package redisadmin

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// fakeAutomation is service connectivity automation: networks with a
// gcp-memorystore policy, by the versions their subnetworks support; an
// endpoint of a version its policy does not support fails, and one is
// made at 10.9.0.N or fd20:9::N otherwise.
type fakeAutomation struct {
	mu       sync.Mutex
	policies map[string][]string // network -> versions
	asked    map[string][]AutoConsumer
	calls    []string
}

func (f *fakeAutomation) CompatibleSubnetworks(network, _, v string) ([]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vs, ok := f.policies[network]
	if !ok {
		return nil, false
	}
	for _, x := range vs {
		if x == v {
			return []string{"sub-" + v}, true
		}
	}
	return nil, true
}

func (f *fakeAutomation) SetAutoEndpoints(attachment, project, instance string, consumers []AutoConsumer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked[attachment] = consumers
	f.calls = append(f.calls, fmt.Sprintf("%s %d", attachment, len(consumers)))
	return nil
}

func (f *fakeAutomation) AutoEndpoints(attachment string) []AutoEndpoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []AutoEndpoint
	for i, c := range f.asked[attachment] {
		vs, ok := f.policies[c.Network]
		if !ok {
			out = append(out, AutoEndpoint{Network: c.Network, Project: c.Project, NetworkStatus: "CONNECTION_POLICY_MISSING"})
			continue
		}
		e := AutoEndpoint{Network: c.Network, Project: c.Project, NetworkStatus: "VALID", Status: "FAILED"}
		for _, v := range vs {
			if v == c.IPVersion {
				n := strings.Count(attachment, "") + i
				e.Status, e.PSCConnectionID, e.Port = "ACTIVE", fmt.Sprint(1000+n), 6379
				e.IP = fmt.Sprintf("10.9.0.%d", n)
				if v == "IPV6" {
					e.IP = fmt.Sprintf("fd20:9::%d", n)
				}
				e.ForwardingRule = "projects/" + c.Project + "/regions/us-central1/forwardingRules/sca-auto-fr-" + e.PSCConnectionID
			}
		}
		out = append(out, e)
	}
	return out
}

// TestValkeyPSCAutomation2543 (#2543): with service connectivity
// automation, each of an instance's service attachments asks for its
// networks' endpoints with their ip_version; a network with a
// gcp-memorystore policy answers the forwarding rule automation made, its
// address (IPv4, or IPv6 without the host's [::1]) and pscConnectionId;
// a network without a policy keeps the host
// address; a policy without a subnetwork of the version refuses the
// create; an endpoint automation could not make answers none, NOT_FOUND;
// deleting the instance removes its endpoints.
func TestValkeyPSCAutomation2543(t *testing.T) {
	oldEvery := healthEvery
	healthEvery = time.Hour
	t.Cleanup(func() { healthEvery = oldEvery })
	s, _ := newHA(t)
	f := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f, addr} }, nil)
	nw := func(n string) string { return "projects/test-project/global/networks/" + n }
	fa := &fakeAutomation{policies: map[string][]string{nw("v4pol"): {"IPV4"}, nw("dualpol"): {"IPV4", "IPV6"}}, asked: map[string][]AutoConsumer{}}
	s.SetPSCAutomation(func() PSCAutomation { return fa })

	ms := NewMemorystoreServer(s)
	ops := NewOperationsServer(s)
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	ms.Register(g)
	ops.Register(g)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	v1 := memorystorepb.NewMemorystoreClient(conn)
	waitActive := func(name string) *memorystorepb.Instance {
		t.Helper()
		for i := 0; i < 1000; i++ {
			got, err := v1.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
			if err == nil && got.GetState() == memorystorepb.Instance_ACTIVE {
				return got
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("instance %s never ACTIVE", name)
		return nil
	}
	create := func(id string, mode memorystorepb.Instance_Mode, pacs ...*memorystorepb.PscAutoConnection) error {
		in := &memorystorepb.Instance{Mode: mode, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_SHARED_CORE_NANO, PscAutoConnections: pacs}
		_, err := v1.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: id, Instance: in})
		return err
	}
	pac := func(n string, v memorystorepb.IpVersion) *memorystorepb.PscAutoConnection {
		return &memorystorepb.PscAutoConnection{ProjectId: "test-project", Network: nw(n), IpVersion: v}
	}

	// A policy with no subnetwork of the version: refused, nothing made.
	if err := create("vk-nosub", memorystorepb.Instance_CLUSTER_DISABLED, pac("v4pol", memorystorepb.IpVersion_IPV6)); status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(err.Error(), "gcp-memorystore service connection policy") {
		t.Fatalf("IPV6 on an IPv4-only policy: %v", err)
	}
	if _, err := v1.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: haParent + "/instances/vk-nosub"}); status.Code(err) != codes.NotFound {
		t.Fatalf("refused instance: %v", err)
	}

	// CLUSTER_DISABLED: IPv4 through a policy, IPv6 through another (the
	// runtime has no [::1], which only the host address needs), and a
	// network without a policy.
	if err := create("vk-auto", memorystorepb.Instance_CLUSTER_DISABLED, pac("v4pol", 0), pac("dualpol", memorystorepb.IpVersion_IPV6), pac("nopol", 0)); err != nil {
		t.Fatal(err)
	}
	inst := waitActive(haParent + "/instances/vk-auto")
	for _, j := range []int{0, 1} {
		link := fmt.Sprintf("projects/test-project/regions/us-central1/serviceAttachments/vk-auto-%d", j)
		got := fa.asked[link]
		if len(got) != 3 || got[0] != (AutoConsumer{nw("v4pol"), "test-project", "IPV4"}) || got[1] != (AutoConsumer{nw("dualpol"), "test-project", "IPV6"}) {
			t.Fatalf("asked for %s: %+v", link, got)
		}
	}
	if len(inst.GetPscAutoConnections()) != 6 {
		t.Fatalf("connections %v", inst.GetPscAutoConnections())
	}
	for _, p := range inst.GetPscAutoConnections() {
		ip := net.ParseIP(p.GetIpAddress())
		switch p.GetNetwork() {
		case nw("v4pol"), nw("dualpol"):
			v6 := p.GetNetwork() == nw("dualpol")
			if ip == nil || (ip.To4() == nil) != v6 || ip.IsLoopback() || p.GetPort() != 6379 || p.GetPscConnectionStatus() != memorystorepb.PscConnectionStatus_ACTIVE ||
				!strings.HasPrefix(p.GetForwardingRule(), "https://www.googleapis.com/compute/v1/projects/test-project/regions/us-central1/forwardingRules/sca-auto-fr-") ||
				!strings.HasSuffix(p.GetForwardingRule(), p.GetPscConnectionId()) {
				t.Errorf("automated connection %v", p)
			}
		default:
			if !ip.IsLoopback() || ip.To4() == nil {
				t.Errorf("no policy: %v; want the host address", p)
			}
		}
	}

	// An endpoint automation could not make: none, NOT_FOUND.
	fa.mu.Lock()
	fa.policies[nw("v4pol")] = []string{"IPV6"}
	fa.mu.Unlock()
	got, err := v1.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: haParent + "/instances/vk-auto"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got.GetPscAutoConnections() {
		if p.GetNetwork() == nw("v4pol") && (p.GetIpAddress() != "" || p.GetForwardingRule() != "" || p.GetPscConnectionId() != "" ||
			p.GetPscConnectionStatus() != memorystorepb.PscConnectionStatus_NOT_FOUND) {
			t.Fatalf("unmade endpoint %v", p)
		}
	}

	// Deleting removes them.
	if _, err := v1.DeleteInstance(ctx, &memorystorepb.DeleteInstanceRequest{Name: haParent + "/instances/vk-auto"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		fa.mu.Lock()
		n := len(fa.asked["projects/test-project/regions/us-central1/serviceAttachments/vk-auto-0"])
		fa.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the deleted instance's endpoints stay")
}
