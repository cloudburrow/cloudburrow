package redisadmin

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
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
)

// TestPscIPVersion2505 (#2505): PscAutoConnection.ip_version, v1 and
// v1beta. Unset and IPV4 create IPv4 endpoints, answered as IPV4, over
// gRPC (v1, v1beta, psc_auto_connections and endpoints) and JSON; IPV6 is
// 501, over gRPC and JSON, and creates nothing.
func TestPscIPVersion2505(t *testing.T) {
	oldEvery := healthEvery
	healthEvery = time.Hour
	t.Cleanup(func() { healthEvery = oldEvery })
	s, _ := newHA(t)
	f := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f, addr} }, nil)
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
	const network = "projects/test-project/global/networks/default"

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
	versions := func(inst *memorystorepb.Instance) []memorystorepb.IpVersion {
		var out []memorystorepb.IpVersion
		for _, p := range inst.GetPscAutoConnections() {
			out = append(out, p.GetIpVersion())
		}
		for _, e := range inst.GetEndpoints() {
			for _, c := range e.GetConnections() {
				if p := c.GetPscAutoConnection(); p != nil {
					out = append(out, p.GetIpVersion())
				}
			}
		}
		return out
	}
	allIPv4 := func(what string, inst *memorystorepb.Instance) {
		t.Helper()
		vs := versions(inst)
		if len(vs) == 0 {
			t.Fatalf("%s: no PSC auto connections: %v", what, inst)
		}
		for _, v := range vs {
			if v != memorystorepb.IpVersion_IPV4 {
				t.Errorf("%s: ip_version %v; want IPV4", what, vs)
			}
		}
		for _, p := range inst.GetPscAutoConnections() {
			if ip := net.ParseIP(p.GetIpAddress()); ip == nil || ip.To4() == nil {
				t.Errorf("%s: ip_address %q is not IPv4", what, p.GetIpAddress())
			}
		}
	}

	// v1, unset: IPV4.
	if _, err := v1.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-unset",
		Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType:           memorystorepb.Instance_SHARED_CORE_NANO,
			PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: network}}}}); err != nil {
		t.Fatalf("v1 create, ip_version unset: %v", err)
	}
	allIPv4("v1 unset", waitActive(haParent+"/instances/vk-unset"))

	// v1beta, IPV4 asked, as endpoints.
	if _, err := beta.CreateInstance(ctx, &memorystorebetapb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-v4",
		Instance: &memorystorebetapb.Instance{Mode: memorystorebetapb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorebetapb.Instance_SHARED_CORE_NANO,
			Endpoints: []*memorystorebetapb.Instance_InstanceEndpoint{{Connections: []*memorystorebetapb.Instance_ConnectionDetail{{
				Connection: &memorystorebetapb.Instance_ConnectionDetail_PscAutoConnection{PscAutoConnection: &memorystorebetapb.PscAutoConnection{
					ProjectId: "test-project", Network: network, IpVersion: memorystorebetapb.IpVersion_IPV4}}}}}}}}); err != nil {
		t.Fatalf("v1beta create, IPV4: %v", err)
	}
	waitActive(haParent + "/instances/vk-v4")
	got, err := beta.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: haParent + "/instances/vk-v4"})
	if err != nil {
		t.Fatal(err)
	}
	if c := got.GetEndpoints()[0].GetConnections()[0].GetPscAutoConnection(); c.GetIpVersion() != memorystorebetapb.IpVersion_IPV4 {
		t.Errorf("v1beta endpoints ip_version = %v; want IPV4", c.GetIpVersion())
	}

	// IPV6: 501 over v1 and v1beta, nothing created.
	for _, call := range []func() error{
		func() error {
			_, err := v1.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-v6",
				Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
					NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
					PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: network,
						IpVersion: memorystorepb.IpVersion_IPV6}}}})
			return err
		},
		func() error {
			_, err := beta.CreateInstance(ctx, &memorystorebetapb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-v6",
				Instance: &memorystorebetapb.Instance{Mode: memorystorebetapb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
					NodeType: memorystorebetapb.Instance_SHARED_CORE_NANO,
					PscAutoConnections: []*memorystorebetapb.PscAutoConnection{{ProjectId: "test-project", Network: network,
						IpVersion: memorystorebetapb.IpVersion_IPV6}}}})
			return err
		},
	} {
		if err := call(); status.Code(err) != codes.Unimplemented || !strings.Contains(err.Error(), "ip_version IPV6") {
			t.Errorf("create with IPV6: %v; want Unimplemented naming ip_version IPV6", err)
		}
	}
	if _, err := v1.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: haParent + "/instances/vk-v6"}); status.Code(err) != codes.NotFound {
		t.Errorf("IPV6 instance: %v; want NotFound", err)
	}
	// An unknown enum number is InvalidArgument.
	if _, err := v1.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-v9",
		Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
			PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: network,
				IpVersion: memorystorepb.IpVersion(9)}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("create with ip_version 9: %v; want InvalidArgument", err)
	}

	// JSON, v1 and v1beta: ipVersion is a known field, answered.
	srv := httptest.NewServer(NewMemorystoreRESTHandler(func(g grpc.ServiceRegistrar) {
		ms.Register(g)
		ms.RegisterV1Beta(g)
		ops.Register(g)
	}))
	defer srv.Close()
	for _, ver := range []string{"v1", "v1beta"} {
		id := "vk-json-" + strings.ReplaceAll(ver, "1", "one")
		body := `{"mode":"CLUSTER_DISABLED","replicaCount":0,"nodeType":"SHARED_CORE_NANO","pscAutoConnections":[{"projectId":"test-project","network":"` + network + `","ipVersion":"IPV4"}]}`
		code, b := call(t, srv, http.MethodPost, "/memorystore/"+ver+"/"+haParent+"/instances?instanceId="+id, body)
		if code != http.StatusOK {
			t.Fatalf("JSON %s create, IPV4 = %d %s", ver, code, b)
		}
		waitActive(haParent + "/instances/" + id)
		code, b = call(t, srv, http.MethodGet, "/memorystore/"+ver+"/"+haParent+"/instances/"+id, "")
		var inst struct {
			PscAutoConnections []struct{ IPVersion string } `json:"pscAutoConnections"`
		}
		_ = json.Unmarshal([]byte(b), &inst)
		if code != http.StatusOK || len(inst.PscAutoConnections) == 0 || inst.PscAutoConnections[0].IPVersion != "IPV4" {
			t.Errorf("JSON %s get = %d %s; want ipVersion IPV4", ver, code, b)
		}
		code, b = call(t, srv, http.MethodPost, "/memorystore/"+ver+"/"+haParent+"/instances?instanceId=vk-json-v6",
			strings.Replace(body, `"IPV4"`, `"IPV6"`, 1))
		if code != http.StatusNotImplemented || !strings.Contains(b, "ip_version IPV6") {
			t.Errorf("JSON %s create, IPV6 = %d %s; want 501", ver, code, b)
		}
	}
}

// TestValkeyNetworkIPVersionKept (#2505): a record kept before ip_version
// answers IPV4.
func TestValkeyNetworkIPVersionKept(t *testing.T) {
	if got := (valkeyNetwork{Project: "p", Network: "n"}).ipVersion(); got != memorystorepb.IpVersion_IPV4 {
		t.Errorf("old record ip_version = %v; want IPV4", got)
	}
	var n valkeyNetwork
	if err := json.Unmarshal([]byte(`{"project":"p","network":"n","ipVersion":"IPV4"}`), &n); err != nil || n.ipVersion() != memorystorepb.IpVersion_IPV4 {
		t.Errorf("kept record = %+v, %v", n, err)
	}
}
