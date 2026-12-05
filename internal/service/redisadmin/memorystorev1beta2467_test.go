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

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	memorystorebetapb "cloud.google.com/go/memorystore/apiv1beta/memorystorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestMemorystoreV1Beta2467 (#2467): google.cloud.memorystore.v1beta is
// served as v1 over the same instances. Over gRPC, Google's published
// v1beta messages create a Valkey instance, whose operation names
// v1beta's metadata and Instance, records api_version v1beta, and is read
// so through the shared Operations service; get, list and an update of
// maintenance_version (the v1beta Instance's own field) work. Over JSON,
// /v1beta/ paths serve the same instance and name v1beta's types.
func TestMemorystoreV1Beta2467(t *testing.T) {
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
	beta := memorystorebetapb.NewMemorystoreClient(conn)
	lro := longrunningpb.NewOperationsClient(conn)

	op, err := beta.CreateInstance(ctx, &memorystorebetapb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-beta",
		Instance: &memorystorebetapb.Instance{Mode: memorystorebetapb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType:           memorystorebetapb.Instance_SHARED_CORE_NANO,
			PscAutoConnections: []*memorystorebetapb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}}}})
	if err != nil {
		t.Fatalf("v1beta CreateInstance: %v", err)
	}
	if got := op.GetMetadata().GetTypeUrl(); got != "type.googleapis.com/google.cloud.memorystore.v1beta.OperationMetadata" {
		t.Errorf("create's metadata type = %s", got)
	}
	waitDone := func(name string) *longrunningpb.Operation {
		t.Helper()
		for i := 0; i < 1000; i++ {
			got, err := lro.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: name})
			if err != nil {
				t.Fatal(err)
			}
			if got.GetDone() {
				return got
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("operation %s not done", name)
		return nil
	}
	done := waitDone(op.GetName())
	if done.GetError() != nil {
		t.Fatalf("create failed: %v", done.GetError())
	}
	if got := done.GetResponse().GetTypeUrl(); got != "type.googleapis.com/google.cloud.memorystore.v1beta.Instance" {
		t.Errorf("create's response type = %s", got)
	}
	md := &memorystorebetapb.OperationMetadata{}
	if err := done.GetMetadata().UnmarshalTo(md); err != nil || md.GetApiVersion() != "v1beta" {
		t.Errorf("metadata %v, %v; want api_version v1beta", md, err)
	}
	name := haParent + "/instances/vk-beta"
	inst, err := beta.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: name})
	if err != nil || inst.GetState() != memorystorebetapb.Instance_ACTIVE || inst.GetEffectiveMaintenanceVersion() != CurrentRelease {
		t.Fatalf("v1beta GetInstance = %v, %v", inst, err)
	}
	list, err := beta.ListInstances(ctx, &memorystorebetapb.ListInstancesRequest{Parent: haParent})
	if err != nil || len(list.GetInstances()) != 1 {
		t.Errorf("v1beta ListInstances = %v, %v", list, err)
	}
	// An update to the release it runs is refused, as over v1.
	if _, err := beta.UpdateInstance(ctx, &memorystorebetapb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}},
		Instance: &memorystorebetapb.Instance{Name: name, MaintenanceVersion: proto.String(CurrentRelease)}}); err == nil || !strings.Contains(err.Error(), "InvalidArgument") {
		t.Errorf("v1beta update to the running release: %v; want InvalidArgument", err)
	}
	if _, err := beta.UpdateInstance(ctx, &memorystorebetapb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}},
		Instance: &memorystorebetapb.Instance{Name: name, Labels: map[string]string{"env": "beta"}}}); err != nil {
		t.Fatalf("v1beta update of labels: %v", err)
	}

	// JSON under /memorystore/v1beta/.
	srv := httptest.NewServer(NewMemorystoreRESTHandler(func(g grpc.ServiceRegistrar) {
		ms.Register(g)
		ms.RegisterV1Beta(g)
		ops.Register(g)
	}))
	defer srv.Close()
	for i := 0; i < 1000; i++ {
		if got, _ := beta.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: name}); got.GetState() == memorystorebetapb.Instance_ACTIVE {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	code, b := call(t, srv, http.MethodGet, "/memorystore/v1beta/"+name, "")
	var got map[string]any
	_ = json.Unmarshal([]byte(b), &got)
	if code != http.StatusOK || got["effectiveMaintenanceVersion"] != CurrentRelease || got["labels"].(map[string]any)["env"] != "beta" {
		t.Errorf("JSON v1beta get = %d %s", code, b)
	}
	code, b = call(t, srv, http.MethodPatch, "/memorystore/v1beta/"+name+"?updateMask=labels", `{"labels":{"env":"json"}}`)
	if code != http.StatusOK || !strings.Contains(b, `"type.googleapis.com/google.cloud.memorystore.v1beta.OperationMetadata"`) {
		t.Errorf("JSON v1beta patch = %d %s; want v1beta's metadata", code, b)
	}
	var patched struct{ Name string }
	_ = json.Unmarshal([]byte(b), &patched)
	waitDone(patched.Name)
	code, b = call(t, srv, http.MethodGet, "/memorystore/v1beta/"+patched.Name, "")
	if code != http.StatusOK || !strings.Contains(b, "google.cloud.memorystore.v1beta.Instance") || strings.Contains(b, "memorystore.v1.") {
		t.Errorf("JSON v1beta operation = %d %s; want v1beta's types only", code, b)
	}
	// v1 is unchanged: a v1 read names v1's types.
	code, b = call(t, srv, http.MethodGet, "/memorystore/v1/"+name, "")
	if code != http.StatusOK || !strings.Contains(b, `"env":"json"`) {
		t.Errorf("JSON v1 get = %d %s", code, b)
	}
}
