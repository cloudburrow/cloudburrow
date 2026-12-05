package redisadmin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// TestClusterV1Beta1Descriptor (#2414): the v1beta1 service is v1's,
// renamed: every method, with its messages' field numbers and its HTTP
// binding under /v1beta1/.
func TestClusterV1Beta1Descriptor(t *testing.T) {
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(ClusterV1Beta1Service)
	if err != nil {
		t.Fatal(err)
	}
	beta := d.(protoreflect.ServiceDescriptor)
	v1 := clusterpb.File_google_cloud_redis_cluster_v1_cloud_redis_cluster_proto.Services().Get(0)
	if beta.Methods().Len() != v1.Methods().Len() || beta.Methods().Len() != 30 {
		t.Fatalf("v1beta1 has %d methods, v1 %d; Google's v1beta1 has 30", beta.Methods().Len(), v1.Methods().Len())
	}
	for i := 0; i < v1.Methods().Len(); i++ {
		m1 := v1.Methods().Get(i)
		mb := beta.Methods().ByName(m1.Name())
		if mb == nil {
			t.Errorf("v1beta1 has no %s", m1.Name())
			continue
		}
		if got := string(mb.Input().FullName()); strings.HasPrefix(string(m1.Input().FullName()), clusterV1Package+".") && got != ClusterV1Beta1Package+"."+string(m1.Input().Name()) {
			t.Errorf("%s's input is %s", mb.Name(), got)
		}
		for j := 0; j < m1.Input().Fields().Len(); j++ {
			f := m1.Input().Fields().Get(j)
			if fb := mb.Input().Fields().ByName(f.Name()); fb == nil || fb.Number() != f.Number() || fb.Kind() != f.Kind() {
				t.Errorf("%s.%s differs in v1beta1: %v", m1.Input().Name(), f.Name(), fb)
			}
		}
		r1 := proto.GetExtension(m1.Options(), annotations.E_Http).(*annotations.HttpRule)
		rb := proto.GetExtension(mb.Options(), annotations.E_Http).(*annotations.HttpRule)
		_, p1 := pattern(r1)
		_, pb := pattern(rb)
		if pb != "/v1beta1/"+strings.TrimPrefix(p1, "/v1/") || rb.GetBody() != r1.GetBody() {
			t.Errorf("%s is bound to %s (body %q), v1 to %s (body %q)", mb.Name(), pb, rb.GetBody(), p1, r1.GetBody())
		}
	}
	if _, err := protoregistry.GlobalTypes.FindMessageByName(ClusterV1Beta1Package + ".OperationMetadata"); err != nil {
		t.Errorf("v1beta1's OperationMetadata is not a registered type: %v", err)
	}
}

func pattern(r *annotations.HttpRule) (string, string) {
	switch p := r.GetPattern().(type) {
	case *annotations.HttpRule_Get:
		return "GET", p.Get
	case *annotations.HttpRule_Post:
		return "POST", p.Post
	case *annotations.HttpRule_Patch:
		return "PATCH", p.Patch
	case *annotations.HttpRule_Delete:
		return "DELETE", p.Delete
	}
	return "", ""
}

// TestClusterV1Beta1Routes: the JSON API binds every v1 cluster route and
// the Locations and Operations mixins under /v1beta1/ too.
func TestClusterV1Beta1Routes(t *testing.T) {
	routes := Transcoder().Routes()
	have := map[string]bool{}
	for _, r := range routes {
		have[r.Method+" "+r.Pattern] = true
	}
	n := 0
	for _, r := range routes {
		if !strings.HasPrefix(r.Pattern, "/v1/") || strings.HasPrefix(r.Service, "google.cloud.redis.v1.") {
			continue
		}
		n++
		if want := r.Method + " /v1beta1/" + strings.TrimPrefix(r.Pattern, "/v1/"); !have[want] {
			t.Errorf("no %s", want)
		}
	}
	if n < 36 {
		t.Errorf("%d v1 cluster and mixin routes; want 30 and 6 at least", n)
	}
}

// TestClusterV1Beta1JSON: a cluster is read over /v1beta1/ and /v1/ alike,
// one state behind both, and a v1beta1 call reaches the interceptor under
// its own name.
func TestClusterV1Beta1JSON(t *testing.T) {
	api := NewServer(Instance{Project: "p"}, nil)
	api.clusters = &clusters{api: api, byName: map[string]*clusterRecord{}, busy: map[string]string{}}
	const name = "projects/p/locations/us-central1/clusters/c"
	api.clusters.byName[name] = &clusterRecord{Name: name, ShardCount: 1, NodeType: "REDIS_SHARED_CORE_NANO"}
	cs := NewClusterServer(api)
	tr := Transcoder()
	var seen []string
	tr.Interceptor = func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		seen = append(seen, info.FullMethod)
		return h(ctx, req)
	}
	cs.Register(tr)
	srv := httptest.NewServer(v1beta1JSON(tr))
	defer srv.Close()
	get := func(path string) string {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
		}
		return string(b)
	}
	for _, v := range []string{"/v1beta1/", "/v1/"} {
		if b := get(v + name); !strings.Contains(b, `"name":"`+name+`"`) || !strings.Contains(b, `"shardCount":1`) {
			t.Errorf("GET %s%s = %s", v, name, b)
		}
	}
	if b := get("/v1beta1/projects/p/locations/us-central1/clusters"); !strings.Contains(b, name) {
		t.Errorf("list over v1beta1 = %s", b)
	}
	want := []string{"/" + ClusterV1Beta1Service + "/GetCluster", "/google.cloud.redis.cluster.v1.CloudRedisCluster/GetCluster",
		"/" + ClusterV1Beta1Service + "/ListClusters"}
	if strings.Join(seen, " ") != strings.Join(want, " ") {
		t.Errorf("the interceptor saw %v, want %v", seen, want)
	}
}

// TestV1Beta1Operation: a v1beta1 call's operation names v1beta1's types,
// leaving the v1 operation it copies alone, over gRPC and JSON.
func TestV1Beta1Operation(t *testing.T) {
	md, _ := anypb.New(&clusterpb.OperationMetadata{Verb: "create"})
	resp, _ := anypb.New(&clusterpb.Cluster{Name: "x"})
	op := &longrunningpb.Operation{Name: "op", Metadata: md, Done: true, Result: &longrunningpb.Operation_Response{Response: resp}}
	got := V1Beta1Operation(op)
	if got.GetMetadata().GetTypeUrl() != "type.googleapis.com/google.cloud.redis.cluster.v1beta1.OperationMetadata" ||
		got.GetResponse().GetTypeUrl() != "type.googleapis.com/google.cloud.redis.cluster.v1beta1.Cluster" {
		t.Errorf("v1beta1 operation = %v", got)
	}
	if op.GetMetadata().GetTypeUrl() != "type.googleapis.com/google.cloud.redis.cluster.v1.OperationMetadata" {
		t.Errorf("the v1 operation changed: %v", op)
	}
	other, _ := anypb.New(&emptypb.Empty{})
	if g := V1Beta1Operation(&longrunningpb.Operation{Metadata: other}); g.GetMetadata().GetTypeUrl() != other.GetTypeUrl() {
		t.Errorf("another API's type was renamed: %v", g)
	}

	h := v1beta1JSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"@type":"type.googleapis.com/google.cloud.redis.cluster.v1.OperationMetadata"},"x":"type.googleapis.com/google.cloud.redis.v1.OperationMetadata"}`)
	}))
	// The instances API's type is v1beta1's too under /v1beta1/ (#2433):
	// google.cloud.common's OperationMetadata, as v1beta1 defines none.
	for path, want := range map[string][2]string{
		"/v1beta1/projects/p/locations/l/operations/o": {`"type.googleapis.com/google.cloud.redis.cluster.v1beta1.OperationMetadata"`,
			`"type.googleapis.com/google.cloud.common.OperationMetadata"`},
		"/v1/projects/p/locations/l/operations/o": {`"type.googleapis.com/google.cloud.redis.cluster.v1.OperationMetadata"`,
			`"type.googleapis.com/google.cloud.redis.v1.OperationMetadata"`},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if b := rec.Body.String(); !strings.Contains(b, want[0]) || !strings.Contains(b, want[1]) {
			t.Errorf("%s = %s", path, b)
		}
	}
}
