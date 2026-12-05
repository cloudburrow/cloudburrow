package redisadmin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	redisbetapb "cloud.google.com/go/redis/apiv1beta1/redispb"
	"google.golang.org/genproto/googleapis/api/annotations"
	commonpb "google.golang.org/genproto/googleapis/cloud/common"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestInstanceV1Beta1Wire (#2433): every v1beta1 method is v1's, bound
// under /v1beta1/, and every field of every v1beta1 message is v1's
// field of the same name, number and kind, and every enum value v1's of
// the same name, so copying one to the other by name loses nothing
// v1beta1 has.
func TestInstanceV1Beta1Wire(t *testing.T) {
	beta := redisbetapb.File_google_cloud_redis_v1beta1_cloud_redis_proto.Services().Get(0)
	v1 := redispb.File_google_cloud_redis_v1_cloud_redis_proto.Services().Get(0)
	if beta.Methods().Len() != v1.Methods().Len() || beta.Methods().Len() != 11 {
		t.Fatalf("v1beta1 has %d methods, v1 %d; Google's have 11", beta.Methods().Len(), v1.Methods().Len())
	}
	seen := map[protoreflect.FullName]bool{}
	var same func(b, o protoreflect.MessageDescriptor)
	same = func(b, o protoreflect.MessageDescriptor) {
		if seen[b.FullName()] || !strings.HasPrefix(string(b.FullName()), RedisV1Beta1Package+".") {
			return
		}
		seen[b.FullName()] = true
		for i := 0; i < b.Fields().Len(); i++ {
			f := b.Fields().Get(i)
			g := o.Fields().ByName(f.Name())
			if g == nil || g.Number() != f.Number() || g.Kind() != f.Kind() || g.Cardinality() != f.Cardinality() {
				t.Errorf("%s.%s (%d) is not v1's: %v", b.FullName(), f.Name(), f.Number(), g)
				continue
			}
			if f.Enum() != nil {
				// Matched by name: FAILING_OVER is 9 in v1, 10 in v1beta1.
				for j := 0; j < f.Enum().Values().Len(); j++ {
					if v := f.Enum().Values().Get(j); g.Enum().Values().ByName(v.Name()) == nil {
						t.Errorf("%s value %s is not v1's", f.Enum().FullName(), v.Name())
					}
				}
			}
			if f.Message() != nil {
				same(f.Message(), g.Message())
			}
		}
	}
	for i := 0; i < beta.Methods().Len(); i++ {
		mb := beta.Methods().Get(i)
		m1 := v1.Methods().ByName(mb.Name())
		if m1 == nil {
			t.Errorf("v1 has no %s", mb.Name())
			continue
		}
		same(mb.Input(), m1.Input())
		same(mb.Output(), m1.Output())
		rb := proto.GetExtension(mb.Options(), annotations.E_Http).(*annotations.HttpRule)
		r1 := proto.GetExtension(m1.Options(), annotations.E_Http).(*annotations.HttpRule)
		vb, pb := pattern(rb)
		v, p1 := pattern(r1)
		if vb != v || pb != "/v1beta1/"+strings.TrimPrefix(p1, "/v1/") {
			t.Errorf("%s is %s %s, v1's %s %s", mb.Name(), vb, pb, v, p1)
		}
	}
	// An enum is copied by value name, not number.
	b, err := answer(&redispb.Instance{State: redispb.Instance_FAILING_OVER, CustomerManagedKey: "k"}, &redisbetapb.Instance{})
	if err != nil || b.GetState() != redisbetapb.Instance_FAILING_OVER {
		t.Errorf("v1 FAILING_OVER is v1beta1 %v, %v", b.GetState(), err)
	}
	// A v1-only field is left out of an answer, and refused in a request.
	if _, err := rewire(&redispb.Instance{CustomerManagedKey: "k"}, &redisbetapb.Instance{}); code(err).String() != "InvalidArgument" {
		t.Errorf("a request's v1-only field: %v", err)
	}
	// v1beta1's operations carry google.cloud.common's metadata, v1's
	// wire-identical.
	c := (&commonpb.OperationMetadata{}).ProtoReflect().Descriptor()
	o := (&redispb.OperationMetadata{}).ProtoReflect().Descriptor()
	for i := 0; i < c.Fields().Len(); i++ {
		f := c.Fields().Get(i)
		if g := o.Fields().ByNumber(f.Number()); g == nil || g.Name() != f.Name() || g.Kind() != f.Kind() {
			t.Errorf("common OperationMetadata.%s is not v1's", f.Name())
		}
	}
}

// TestInstanceV1Beta1 (#2433): an instance created, updated, read and
// deleted through v1beta1 is v1's, and its operations name v1beta1's
// types and api_version wherever they are read, over gRPC too.
func TestInstanceV1Beta1(t *testing.T) {
	s, _, _ := newCreating(t, store.NewMemory())
	b := NewInstanceV1Beta1Server(s)
	ops := NewOperationsServer(s)
	ctx := context.Background()
	op, err := b.CreateInstance(ctx, &redisbetapb.CreateInstanceRequest{Parent: parent, InstanceId: "beta",
		Instance: &redisbetapb.Instance{Tier: redisbetapb.Instance_BASIC, MemorySizeGb: 1, DisplayName: "B"}})
	if err != nil {
		t.Fatal(err)
	}
	typed := func(op *longrunningpb.Operation) {
		t.Helper()
		if got := op.GetMetadata().GetTypeUrl(); got != "type.googleapis.com/google.cloud.common.OperationMetadata" {
			t.Errorf("%s's metadata is %s", op.GetName(), got)
		}
		md := &commonpb.OperationMetadata{}
		if err := op.GetMetadata().UnmarshalTo(md); err != nil || md.GetApiVersion() != "v1beta1" {
			t.Errorf("%s's metadata = %v, %v", op.GetName(), md, err)
		}
		if r := op.GetResponse(); r != nil && r.GetTypeUrl() != "type.googleapis.com/google.cloud.redis.v1beta1.Instance" &&
			r.GetTypeUrl() != "type.googleapis.com/google.protobuf.Empty" {
			t.Errorf("%s's response is %s", op.GetName(), r.GetTypeUrl())
		}
	}
	typed(op)
	op = wait(t, s, op)
	if op.GetError() != nil {
		t.Fatalf("create failed: %v", op.GetError())
	}
	typed(op)
	inst := &redisbetapb.Instance{}
	if err := op.GetResponse().UnmarshalTo(inst); err != nil || inst.GetDisplayName() != "B" {
		t.Errorf("create's response = %v, %v", inst, err)
	}
	if w, err := ops.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: op.GetName()}); err != nil {
		t.Fatal(err)
	} else {
		typed(w)
	}
	l, err := ops.ListOperations(ctx, &longrunningpb.ListOperationsRequest{Name: parent})
	if err != nil || len(l.GetOperations()) == 0 {
		t.Fatalf("ListOperations = %v, %v", l, err)
	}
	for _, o := range l.GetOperations() {
		if o.GetName() == op.GetName() {
			typed(o)
		}
	}

	name := parent + "/instances/beta"
	got, err := b.GetInstance(ctx, &redisbetapb.GetInstanceRequest{Name: name})
	if err != nil || got.GetState() != redisbetapb.Instance_READY || got.GetMemorySizeGb() != 1 || got.GetTier() != redisbetapb.Instance_BASIC {
		t.Fatalf("v1beta1 GetInstance = %v, %v", got, err)
	}
	if v1, err := s.GetInstance(ctx, &redispb.GetInstanceRequest{Name: name}); err != nil || v1.GetHost() != got.GetHost() || v1.GetPort() != got.GetPort() {
		t.Errorf("v1 GetInstance = %v, %v", v1, err)
	}
	list, err := b.ListInstances(ctx, &redisbetapb.ListInstancesRequest{Parent: parent})
	if err != nil || len(list.GetInstances()) < 1 {
		t.Errorf("v1beta1 ListInstances = %v, %v", list, err)
	}
	op, err = b.UpdateInstance(ctx, &redisbetapb.UpdateInstanceRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name", "labels"}},
		Instance:   &redisbetapb.Instance{Name: name, DisplayName: "B2", Labels: map[string]string{"k": "v"}}})
	if err != nil {
		t.Fatal(err)
	}
	typed(wait(t, s, op))
	if got, _ := b.GetInstance(ctx, &redisbetapb.GetInstanceRequest{Name: name}); got.GetDisplayName() != "B2" || got.GetLabels()["k"] != "v" {
		t.Errorf("after the v1beta1 update = %v", got)
	}
	if _, err := b.GetInstanceAuthString(ctx, &redisbetapb.GetInstanceAuthStringRequest{Name: name}); err != nil {
		t.Errorf("v1beta1 GetInstanceAuthString: %v", err)
	}
	// A v1 call's operation stays v1's.
	v1op, err := s.UpdateInstance(ctx, &redispb.UpdateInstanceRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}},
		Instance:   &redispb.Instance{Name: name, DisplayName: "B3"}})
	if err != nil {
		t.Fatal(err)
	}
	if v1op = wait(t, s, v1op); v1op.GetMetadata().GetTypeUrl() != "type.googleapis.com/google.cloud.redis.v1.OperationMetadata" {
		t.Errorf("a v1 operation is typed %s", v1op.GetMetadata().GetTypeUrl())
	}
	op, err = b.DeleteInstance(ctx, &redisbetapb.DeleteInstanceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	typed(wait(t, s, op))
	if _, err := b.GetInstance(ctx, &redisbetapb.GetInstanceRequest{Name: name}); code(err).String() != "NotFound" {
		t.Errorf("v1beta1 GetInstance after delete: %v", err)
	}
}

// TestInstanceV1Beta1JSON: the JSON API serves the instances API under
// /v1beta1/, reaching the interceptor under v1beta1's method names, and
// names v1beta1's types in its operations.
func TestInstanceV1Beta1JSON(t *testing.T) {
	s, _, _ := newCreating(t, store.NewMemory())
	tr := Transcoder()
	var seen []string
	tr.Interceptor = func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		seen = append(seen, info.FullMethod)
		return h(ctx, req)
	}
	s.Register(tr)
	NewInstanceV1Beta1Server(s).Register(tr)
	NewOperationsServer(s).Register(tr)
	srv := httptest.NewServer(v1beta1JSON(tr))
	defer srv.Close()
	do := func(method, path, body string) string {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
		}
		return string(b)
	}
	b := do(http.MethodPost, "/v1beta1/"+parent+"/instances?instanceId=j", `{"tier":"BASIC","memorySizeGb":1}`)
	if !strings.Contains(b, `"@type":"type.googleapis.com/google.cloud.common.OperationMetadata"`) || !strings.Contains(b, `"apiVersion":"v1beta1"`) {
		t.Errorf("v1beta1 create = %s", b)
	}
	opName := b[strings.Index(b, `"name":"`)+8:]
	opName = opName[:strings.Index(opName, `"`)]
	for i := 0; i < 500 && !strings.Contains(b, `"done":true`); i++ {
		b = do(http.MethodGet, "/v1/"+opName, "")
	}
	// Read over /v1/, a v1beta1 operation is still v1beta1's.
	if !strings.Contains(b, `"type.googleapis.com/google.cloud.redis.v1beta1.Instance"`) || !strings.Contains(b, `google.cloud.common.OperationMetadata`) {
		t.Errorf("the done v1beta1 operation = %s", b)
	}
	if g := do(http.MethodGet, "/v1beta1/"+parent+"/instances/j", ""); !strings.Contains(g, `"state":"READY"`) {
		t.Errorf("v1beta1 get = %s", g)
	}
	want := "/google.cloud.redis.v1beta1.CloudRedis/CreateInstance"
	if len(seen) == 0 || seen[0] != want || seen[len(seen)-1] != "/google.cloud.redis.v1beta1.CloudRedis/GetInstance" {
		t.Errorf("the interceptor saw %v", seen)
	}
}

// TestDiscoveryOnlyFieldsRefused (#2433): the transcoder alone refuses a
// field Google's discovery documents list but no published proto has,
// such as a cluster's maintenanceVersion or an instance's satisfiesPzi,
// INVALID_ARGUMENT by name, never silently dropping it; the JSON API
// serves them through DiscoveryFields (#2435,
// TestInstanceDiscoveryFields2435).
func TestDiscoveryOnlyFieldsRefused(t *testing.T) {
	s, _, _ := newCreating(t, store.NewMemory())
	tr := Transcoder()
	s.Register(tr)
	NewInstanceV1Beta1Server(s).Register(tr)
	NewClusterServer(s).Register(tr)
	srv := httptest.NewServer(v1beta1JSON(tr))
	defer srv.Close()
	for path, body := range map[string]string{
		"/v1/" + parent + "/clusters?clusterId=c":        `{"shardCount":1,"maintenanceVersion":"20260101_00_00"}`,
		"/v1beta1/" + parent + "/clusters?clusterId=c":   `{"shardCount":1,"satisfiesPzi":true}`,
		"/v1beta1/" + parent + "/instances?instanceId=i": `{"tier":"BASIC","memorySizeGb":1,"maintenanceVersion":"20260101_00_00"}`,
	} {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "INVALID_ARGUMENT") {
			t.Errorf("POST %s %s = %d %s; want 400 INVALID_ARGUMENT", path, body, resp.StatusCode, b)
		}
	}
}
