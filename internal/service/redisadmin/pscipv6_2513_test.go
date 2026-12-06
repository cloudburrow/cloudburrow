package redisadmin

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	memorystorebetapb "cloud.google.com/go/memorystore/apiv1beta/memorystorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// vk6 is vkNodes whose host tunnels also listen on [::1] (#2513).
type vk6 struct{ *vkNodes }

func (vk6) ServesLoopback6() bool { return true }

// TestPscIPv6AutoConnections2513 (#2513): PscAutoConnection.ip_version
// IPV6, v1 and v1beta, gRPC and JSON. With Compute Engine served, a
// network with no subnetwork of internal IPv6 in the region is refused
// and nothing is made; a network with a dual-stack (or IPv6-only)
// INTERNAL subnetwork gets IPv6 connections, answered IPV6 with the
// host's IPv6 loopback, on which the primary endpoint carries connections
// to the primary; the version is immutable in an endpoints update; and a
// runtime that does not listen on [::1] answers 501.
func TestPscIPv6AutoConnections2513(t *testing.T) {
	if ln, err := net.Listen("tcp", "[::1]:0"); err != nil {
		t.Skipf("no [::1] on this host: %v", err)
	} else {
		ln.Close()
	}
	oldEvery := healthEvery
	healthEvery = time.Hour
	t.Cleanup(func() { healthEvery = oldEvery })
	s, _ := newHA(t)
	f := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, vk6{f}, func(addr, _, _ string) ClusterNode { return vkConn{f, addr} }, nil)

	cs, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"global/networks", map[string]any{"name": "v4only", "autoCreateSubnetworks": false}},
		{"regions/us-central1/subnetworks", map[string]any{"name": "s4", "network": "global/networks/v4only", "ipCidrRange": "10.4.0.0/24"}},
		{"global/networks", map[string]any{"name": "dual", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true}},
		// An internal IPv6 subnetwork in another region does not count.
		{"regions/europe-west1/subnetworks", map[string]any{"name": "far", "network": "global/networks/dual", "ipCidrRange": "10.7.0.0/24",
			"stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"}},
		{"regions/us-central1/subnetworks", map[string]any{"name": "ds", "network": "global/networks/dual", "ipCidrRange": "10.6.0.0/24",
			"stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"}},
		{"global/networks", map[string]any{"name": "only6", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true}},
		{"regions/us-central1/subnetworks", map[string]any{"name": "o6", "network": "global/networks/only6",
			"stackType": "IPV6_ONLY", "ipv6AccessType": "INTERNAL"}},
	} {
		if _, err := cs.Call("POST", "test-project", c.path, nil, c.body); err != nil {
			t.Fatalf("%s %v: %v", c.path, c.body["name"], err)
		}
	}
	s.SetNetworks(func() Networks { return cs })
	if got := cs.InternalIPv6Subnetworks("projects/test-project/global/networks/dual", "us-central1"); len(got) != 1 || !strings.HasSuffix(got[0], "/subnetworks/ds") {
		t.Fatalf("InternalIPv6Subnetworks(dual) = %v", got)
	}

	ms := NewMemorystoreServer(s)
	ops := NewOperationsServer(s)
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	ms.Register(g)
	ms.RegisterV1Beta(g)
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
	beta := memorystorebetapb.NewMemorystoreClient(conn)
	net6 := func(n string) string { return "projects/test-project/global/networks/" + n }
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
	create := func(id, network string, v memorystorepb.IpVersion) error {
		_, err := v1.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: id,
			Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1),
				NodeType:           memorystorepb.Instance_SHARED_CORE_NANO,
				PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: network, IpVersion: v}}}})
		return err
	}

	// A network with IPv4 subnets only: refused, nothing made.
	if err := create("vk6-v4net", net6("v4only"), memorystorepb.IpVersion_IPV6); status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(err.Error(), "internal IPv6") {
		t.Errorf("IPV6 on an IPv4-only network: %v; want InvalidArgument naming the internal IPv6 subnetwork", err)
	}
	if _, err := v1.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: haParent + "/instances/vk6-v4net"}); status.Code(err) != codes.NotFound {
		t.Errorf("refused instance: %v; want NotFound", err)
	}
	// IPV4 on that network is as before.
	if err := create("vk6-v4ok", net6("v4only"), memorystorepb.IpVersion_IPV4); err != nil {
		t.Errorf("IPV4 on an IPv4-only network: %v", err)
	}

	// A dual-stack network, v1: IPV6 connections on ::1.
	if err := create("vk6-dual", net6("dual"), memorystorepb.IpVersion_IPV6); err != nil {
		t.Fatalf("IPV6 on a dual-stack network: %v", err)
	}
	inst := waitActive(haParent + "/instances/vk6-dual")
	if len(inst.GetPscAutoConnections()) != 2 {
		t.Fatalf("connections = %v; want primary and reader", inst.GetPscAutoConnections())
	}
	var primary string
	for _, p := range inst.GetPscAutoConnections() {
		ip := net.ParseIP(p.GetIpAddress())
		if p.GetIpVersion() != memorystorepb.IpVersion_IPV6 || ip == nil || ip.To4() != nil || !ip.IsLoopback() {
			t.Errorf("connection %v: want IPV6 on ::1", p)
		}
		if p.GetConnectionType() == memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY {
			primary = net.JoinHostPort(p.GetIpAddress(), strconv.Itoa(int(p.GetPort())))
		}
	}
	if primary == "" {
		t.Fatalf("no primary connection: %v", inst.GetPscAutoConnections())
	}
	c, err := net.DialTimeout("tcp", primary, 5*time.Second)
	if err != nil {
		t.Fatalf("dial the IPv6 primary endpoint %s: %v", primary, err)
	}
	c.Close()

	// An IPv6-only network, v1beta as endpoints.
	if _, err := beta.CreateInstance(ctx, &memorystorebetapb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk6-only",
		Instance: &memorystorebetapb.Instance{Mode: memorystorebetapb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorebetapb.Instance_SHARED_CORE_NANO,
			Endpoints: []*memorystorebetapb.Instance_InstanceEndpoint{{Connections: []*memorystorebetapb.Instance_ConnectionDetail{{
				Connection: &memorystorebetapb.Instance_ConnectionDetail_PscAutoConnection{PscAutoConnection: &memorystorebetapb.PscAutoConnection{
					ProjectId: "test-project", Network: net6("only6"), IpVersion: memorystorebetapb.IpVersion_IPV6}}}}}}}}); err != nil {
		t.Fatalf("v1beta IPV6 on an IPv6-only network: %v", err)
	}
	waitActive(haParent + "/instances/vk6-only")
	got, err := beta.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: haParent + "/instances/vk6-only"})
	if err != nil {
		t.Fatal(err)
	}
	if p := got.GetEndpoints()[0].GetConnections()[0].GetPscAutoConnection(); p.GetIpVersion() != memorystorebetapb.IpVersion_IPV6 || p.GetIpAddress() != "::1" {
		t.Errorf("v1beta endpoints connection = %v; want IPV6 on ::1", p)
	}

	// Immutable: an endpoints update asking IPV4 of that network.
	_, err = beta.UpdateInstance(ctx, &memorystorebetapb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"endpoints"}},
		Instance: &memorystorebetapb.Instance{Name: haParent + "/instances/vk6-only",
			Endpoints: []*memorystorebetapb.Instance_InstanceEndpoint{{Connections: []*memorystorebetapb.Instance_ConnectionDetail{{
				Connection: &memorystorebetapb.Instance_ConnectionDetail_PscAutoConnection{PscAutoConnection: &memorystorebetapb.PscAutoConnection{
					ProjectId: "test-project", Network: net6("only6"), IpVersion: memorystorebetapb.IpVersion_IPV4}}}}}}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "immutable") {
		t.Errorf("endpoints update to IPV4: %v; want InvalidArgument, immutable", err)
	}

	// JSON: ipVersion IPV6 answered, and the refusal over JSON.
	srv := httptest.NewServer(NewMemorystoreRESTHandler(func(g grpc.ServiceRegistrar) {
		ms.Register(g)
		ms.RegisterV1Beta(g)
		ops.Register(g)
	}))
	defer srv.Close()
	code, b := call(t, srv, http.MethodGet, "/memorystore/v1/"+haParent+"/instances/vk6-dual", "")
	if code != http.StatusOK || !strings.Contains(b, `"ipVersion":"IPV6"`) || !strings.Contains(b, `"ipAddress":"::1"`) {
		t.Errorf("JSON get = %d %s; want ipVersion IPV6 on ::1", code, b)
	}
	code, b = call(t, srv, http.MethodPost, "/memorystore/v1beta/"+haParent+"/instances?instanceId=vk6-json",
		`{"mode":"CLUSTER_DISABLED","replicaCount":0,"nodeType":"SHARED_CORE_NANO","pscAutoConnections":[{"projectId":"test-project","network":"`+
			net6("v4only")+`","ipVersion":"IPV6"}]}`)
	if code != http.StatusBadRequest || !strings.Contains(b, "internal IPv6") {
		t.Errorf("JSON IPV6 on an IPv4-only network = %d %s; want 400", code, b)
	}
}

// TestPscIPv6NeedsLoopback6 (#2513): a runtime whose tunnels do not listen
// on [::1] answers IPV6 with 501, and nothing is made.
func TestPscIPv6NeedsLoopback6(t *testing.T) {
	s, _ := newHA(t)
	f := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f, addr} }, nil)
	ms := NewMemorystoreServer(s)
	_, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk6-no",
		Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
			PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: "test-project",
				Network: "projects/test-project/global/networks/default", IpVersion: memorystorepb.IpVersion_IPV6}}}})
	if status.Code(err) != codes.Unimplemented || !strings.Contains(err.Error(), "[::1]") {
		t.Errorf("IPV6 without [::1]: %v; want Unimplemented", err)
	}
}
