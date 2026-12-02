package servicedirectory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	sdb1 "cloud.google.com/go/servicedirectory/apiv1beta1/servicedirectorypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

const parent = "projects/p1/locations/us-east1"

func newTest(t *testing.T, state string) (*Server, *V1, *V1Lookup, *V1Beta1) {
	t.Helper()
	clock := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s, err := New(Options{State: state, Now: func() time.Time { clock = clock.Add(time.Second); return clock },
		ProjectNumber: func(p string) string {
			if p == "p1" {
				return "111"
			}
			return "999"
		}})
	if err != nil {
		t.Fatal(err)
	}
	return s, &V1{s: s}, &V1Lookup{s: s}, &V1Beta1{s: s}
}

func code(err error) codes.Code { return status.Code(err) }

func TestValidation(t *testing.T) {
	_, a, _, _ := newTest(t, "")
	ctx := context.Background()
	cases := []struct {
		name string
		err  error
		want codes.Code
	}{
		{"bad id", func() error {
			_, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "Bad_ID", Namespace: &sdpb.Namespace{}})
			return err
		}(), codes.InvalidArgument},
		{"id ends with dash", func() error {
			_, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns-", Namespace: &sdpb.Namespace{}})
			return err
		}(), codes.InvalidArgument},
		{"bad location", func() error {
			_, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/p1/locations/global", NamespaceId: "ns", Namespace: &sdpb.Namespace{}})
			return err
		}(), codes.InvalidArgument},
		{"65 labels", func() error {
			l := map[string]string{}
			for i := 0; i < 65; i++ {
				l["k"+strings.Repeat("x", i%60)+string(rune('a'+i%26))+string(rune('a'+i/26))] = "v"
			}
			_, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdpb.Namespace{Labels: l}})
			return err
		}(), codes.InvalidArgument},
		{"missing namespace", func() error {
			_, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: parent + "/namespaces/none", ServiceId: "s", Service: &sdpb.Service{}})
			return err
		}(), codes.NotFound},
	}
	for _, c := range cases {
		if code(c.err) != c.want {
			t.Errorf("%s: %v, want %v", c.name, c.err, c.want)
		}
	}
	if _, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdpb.Namespace{}}); code(err) != codes.AlreadyExists {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: parent + "/namespaces/ns", ServiceId: "s",
		Service: &sdpb.Service{Annotations: map[string]string{"k": strings.Repeat("x", 2000)}}}); code(err) != codes.InvalidArgument {
		t.Errorf("2001 characters of annotations: %v", err)
	}
	if _, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: parent + "/namespaces/ns", ServiceId: "s",
		Service: &sdpb.Service{Annotations: map[string]string{"example.com/-bad": "x"}}}); code(err) != codes.InvalidArgument {
		t.Errorf("a key whose name begins with a dash: %v", err)
	}
	if _, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: parent + "/namespaces/ns", ServiceId: "s",
		Service: &sdpb.Service{Annotations: map[string]string{"example.com/protocol": "grpc"}}}); err != nil {
		t.Fatal(err)
	}
	svc := parent + "/namespaces/ns/services/s"
	for _, bad := range []*sdpb.Endpoint{
		{Address: "8.8.8"}, {Address: "8.8.8.8:53"}, {Address: "test:bad:address"}, {Address: "[::1]"}, {Address: "[::1]:8080"},
		{Address: "10.0.0.1", Port: 65536}, {Address: "10.0.0.1", Port: -1},
		{Network: "projects/p1/locations/global/networks/n"}, {Network: "projects/1/global/networks/n"},
		{Annotations: map[string]string{"k": strings.Repeat("x", 512)}},
	} {
		if _, err := a.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: svc, EndpointId: "e", Endpoint: bad}); code(err) != codes.InvalidArgument {
			t.Errorf("endpoint %v: %v", bad, err)
		}
	}
	e, err := a.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: svc, EndpointId: "e", Endpoint: &sdpb.Endpoint{Address: "2001:db8::1", Port: 443,
		Network: "projects/111/locations/global/networks/default"}})
	if err != nil || e.GetUid() == "" || e.GetNetwork() != "projects/111/locations/global/networks/default" {
		t.Fatalf("endpoint: %v %v", e, err)
	}
	if _, err := a.UpdateEndpoint(ctx, &sdpb.UpdateEndpointRequest{Endpoint: &sdpb.Endpoint{Name: e.GetName(), Network: "projects/111/locations/global/networks/x"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"network"}}}); code(err) != codes.InvalidArgument {
		t.Errorf("network update: %v", err)
	}
	if _, err := a.UpdateEndpoint(ctx, &sdpb.UpdateEndpointRequest{Endpoint: &sdpb.Endpoint{Name: e.GetName(), Port: 8443}}); code(err) != codes.InvalidArgument {
		t.Errorf("update without a mask: %v", err)
	}
}

func TestListFilterOrderAndPages(t *testing.T) {
	_, a, _, _ := newTest(t, "")
	ctx := context.Background()
	for _, id := range []string{"ns-c", "ns-a", "ns-e"} {
		l := map[string]string{"owner": "sd"}
		if id == "ns-e" {
			l = map[string]string{"owner": "other", "foo": "bar"}
		}
		if _, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: id, Namespace: &sdpb.Namespace{Labels: l}}); err != nil {
			t.Fatal(err)
		}
	}
	names := func(filter, order string) []string {
		t.Helper()
		r, err := a.ListNamespaces(ctx, &sdpb.ListNamespacesRequest{Parent: parent, Filter: filter, OrderBy: order})
		if err != nil {
			t.Fatalf("%q %q: %v", filter, order, err)
		}
		var out []string
		for _, n := range r.GetNamespaces() {
			out = append(out, n.GetName()[strings.LastIndex(n.GetName(), "/")+1:])
		}
		return out
	}
	for _, c := range []struct{ filter, order, want string }{
		{"", "", "ns-a ns-c ns-e"},
		{"", "name desc", "ns-e ns-c ns-a"},
		{"labels.owner", "", "ns-a ns-c ns-e"},
		{"labels:foo", "", "ns-e"},
		{"labels.owner=sd", "", "ns-a ns-c"},
		{"name>" + parent + "/namespaces/ns-c", "", "ns-e"},
		{"labels.owner!=sd AND labels.foo=bar", "", "ns-e"},
		{"labels.owner=other OR name=" + parent + "/namespaces/ns-a", "", "ns-a ns-e"},
		{"NOT labels.owner=sd", "", "ns-e"},
		{"doesnotexist.foo=bar", "", ""},
		{"attributes.managed_registration=true", "", ""},
	} {
		if got := strings.Join(names(c.filter, c.order), " "); got != c.want {
			t.Errorf("filter %q order %q = %q, want %q", c.filter, c.order, got, c.want)
		}
	}
	if _, err := a.ListNamespaces(ctx, &sdpb.ListNamespacesRequest{Parent: parent, OrderBy: "labels"}); code(err) != codes.InvalidArgument {
		t.Errorf("order_by labels: %v", err)
	}
	if _, err := a.ListNamespaces(ctx, &sdpb.ListNamespacesRequest{Parent: parent, Filter: "name=("}); code(err) != codes.InvalidArgument {
		t.Errorf("bad filter: %v", err)
	}
	// Pages of one, in the order asked.
	var got []string
	tok := ""
	for i := 0; i < 5; i++ {
		r, err := a.ListNamespaces(ctx, &sdpb.ListNamespacesRequest{Parent: parent, PageSize: 1, PageToken: tok, OrderBy: "name desc"})
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range r.GetNamespaces() {
			got = append(got, n.GetName()[len(parent)+12:])
		}
		if tok = r.GetNextPageToken(); tok == "" {
			break
		}
	}
	if strings.Join(got, " ") != "ns-e ns-c ns-a" {
		t.Errorf("pages: %v", got)
	}
	if _, err := a.ListNamespaces(ctx, &sdpb.ListNamespacesRequest{Parent: parent, PageToken: "nope"}); code(err) != codes.InvalidArgument {
		t.Errorf("bad token: %v", err)
	}

	// Endpoints: address and port filters and orders.
	if _, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: parent + "/namespaces/ns-a", ServiceId: "s", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	svc := parent + "/namespaces/ns-a/services/s"
	for i, ep := range []*sdpb.Endpoint{{Address: "10.0.0.3", Port: 9090}, {Address: "10.0.0.1", Port: 8080, Annotations: map[string]string{"protocol": "gRPC"}}, {Address: "10.0.0.2", Port: 80}} {
		if _, err := a.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: svc, EndpointId: "e" + string(rune('1'+i)), Endpoint: ep}); err != nil {
			t.Fatal(err)
		}
	}
	eps := func(filter, order string) string {
		r, err := a.ListEndpoints(ctx, &sdpb.ListEndpointsRequest{Parent: svc, Filter: filter, OrderBy: order})
		if err != nil {
			t.Fatalf("%q: %v", filter, err)
		}
		var out []string
		for _, e := range r.GetEndpoints() {
			out = append(out, e.GetAddress())
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct{ filter, order, want string }{
		{"port>8080", "", "10.0.0.3"},
		{"port>=8080", "port desc", "10.0.0.3 10.0.0.1"},
		{"address=10.0.0.2", "", "10.0.0.2"},
		{"annotations.protocol=gRPC", "", "10.0.0.1"},
		{"", "address", "10.0.0.1 10.0.0.2 10.0.0.3"},
		{"", "port", "10.0.0.2 10.0.0.1 10.0.0.3"},
	} {
		if got := eps(c.filter, c.order); got != c.want {
			t.Errorf("endpoints %q %q = %q, want %q", c.filter, c.order, got, c.want)
		}
	}
	if _, err := a.ListEndpoints(ctx, &sdpb.ListEndpointsRequest{Parent: svc, Filter: "port>abc"}); code(err) != codes.InvalidArgument {
		t.Errorf("port>abc: %v", err)
	}
}

func TestResolveAndCascadingDeletes(t *testing.T) {
	s, a, l, _ := newTest(t, "")
	ctx := context.Background()
	ns := parent + "/namespaces/ns"
	if _, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "s", Service: &sdpb.Service{Annotations: map[string]string{"a": "b"}}}); err != nil {
		t.Fatal(err)
	}
	svc := ns + "/services/s"
	for i := 0; i < 120; i++ {
		id := fmt.Sprintf("e%03d", i)
		if _, err := a.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: svc, EndpointId: id, Endpoint: &sdpb.Endpoint{Address: "10.1.0.1", Port: int32(i)}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ max, want int32 }{{0, 25}, {-3, 25}, {7, 7}, {500, 100}} {
		r, err := l.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: svc, MaxEndpoints: c.max})
		if err != nil || int32(len(r.GetService().GetEndpoints())) != c.want || r.GetService().GetAnnotations()["a"] != "b" {
			t.Errorf("max_endpoints %d: %d endpoints, %v", c.max, len(r.GetService().GetEndpoints()), err)
		}
	}
	r, err := l.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: svc, EndpointFilter: "port>=118"})
	if err != nil || len(r.GetService().GetEndpoints()) != 2 {
		t.Errorf("endpoint_filter: %v %v", r, err)
	}
	if _, err := a.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: svc, Policy: &iampb.Policy{Bindings: []*iampb.Binding{
		{Role: "roles/servicedirectory.viewer", Members: []string{"user:a@example.com"}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteNamespace(ns); err != nil {
		t.Fatal(err)
	}
	if _, err := a.GetService(ctx, &sdpb.GetServiceRequest{Name: svc}); code(err) != codes.NotFound {
		t.Errorf("the service after its namespace's deletion: %v", err)
	}
	if _, err := a.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: svc + "/endpoints/e000"}); code(err) != codes.NotFound {
		t.Errorf("an endpoint after its namespace's deletion: %v", err)
	}
	if s.DeletedAt(ns).IsZero() {
		t.Error("no deletion time")
	}
	// Made again, the service has no policy left over.
	_, _ = a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdpb.Namespace{}})
	_, _ = a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "s", Service: &sdpb.Service{}})
	if p, err := a.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: svc}); err != nil || len(p.GetBindings()) != 0 {
		t.Errorf("policy of the service made again: %v %v", p, err)
	}
	if !s.DeletedAt(ns).IsZero() {
		t.Error("deletion time of a namespace made again")
	}
}

func itoa(i int) string {
	return strings.TrimSpace(strings.Replace(time.Duration(i).String(), "ns", "", 1))
}

func TestIAM(t *testing.T) {
	_, a, _, b := newTest(t, "")
	ctx := context.Background()
	ns := parent + "/namespaces/ns"
	_, _ = a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdpb.Namespace{}})
	p, err := a.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: ns, Policy: &iampb.Policy{Bindings: []*iampb.Binding{
		{Role: "roles/servicedirectory.editor", Members: []string{"user:a@example.com"}}}}})
	if err != nil || len(p.GetEtag()) == 0 {
		t.Fatalf("set: %v %v", p, err)
	}
	// v1beta1 reads the same policy.
	got, err := b.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: ns})
	if err != nil || len(got.GetBindings()) != 1 || got.GetBindings()[0].GetRole() != "roles/servicedirectory.editor" {
		t.Errorf("get through v1beta1: %v %v", got, err)
	}
	if _, err := a.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: ns, Policy: &iampb.Policy{Etag: []byte("stale"), Bindings: p.GetBindings()}}); code(err) != codes.Aborted {
		t.Errorf("a stale etag: %v", err)
	}
	if _, err := a.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: ns + "/services/none"}); code(err) != codes.NotFound {
		t.Errorf("a missing service's policy: %v", err)
	}
	if _, err := a.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: ns + "/workloads/w"}); code(err) != codes.Unimplemented {
		t.Errorf("a workload's policy: %v", err)
	}
	r, err := a.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: ns, Permissions: []string{"servicedirectory.namespaces.get"}})
	if err != nil || len(r.GetPermissions()) != 1 {
		t.Errorf("test: %v %v", r, err)
	}
}

func TestV1Beta1SharesRecords(t *testing.T) {
	_, a, _, b := newTest(t, "")
	ctx := context.Background()
	n, err := b.CreateNamespace(ctx, &sdb1.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdb1.Namespace{}})
	if err != nil || n.GetCreateTime() == nil || n.GetUpdateTime() == nil {
		t.Fatalf("v1beta1 namespace: %v %v", n, err)
	}
	if _, err := b.CreateService(ctx, &sdb1.CreateServiceRequest{Parent: n.GetName(), ServiceId: "s", Service: &sdb1.Service{Metadata: map[string]string{"k": "v"}}}); err != nil {
		t.Fatal(err)
	}
	v, err := a.GetService(ctx, &sdpb.GetServiceRequest{Name: n.GetName() + "/services/s"})
	if err != nil || v.GetAnnotations()["k"] != "v" {
		t.Errorf("v1 reads v1beta1's metadata as annotations: %v %v", v, err)
	}
	u, err := b.UpdateService(ctx, &sdb1.UpdateServiceRequest{Service: &sdb1.Service{Name: v.GetName(), Metadata: map[string]string{"k": "w"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}})
	if err != nil || u.GetMetadata()["k"] != "w" || !u.GetUpdateTime().AsTime().After(u.GetCreateTime().AsTime()) {
		t.Errorf("v1beta1 update: %v %v", u, err)
	}
	r, err := b.ListServices(ctx, &sdb1.ListServicesRequest{Parent: n.GetName(), Filter: "metadata.k=w"})
	if err != nil || len(r.GetServices()) != 1 {
		t.Errorf("v1beta1 metadata filter: %v %v", r, err)
	}
}

func TestPersistenceAndNumbers(t *testing.T) {
	state := filepath.Join(t.TempDir(), "sd.json")
	s, a, _, _ := newTest(t, state)
	ctx := context.Background()
	n, _ := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdpb.Namespace{Labels: map[string]string{"a": "b"}}})
	// The project's number finds the same namespace.
	if got, err := a.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: "projects/111/locations/us-east1/namespaces/ns"}); err != nil || got.GetUid() != n.GetUid() {
		t.Errorf("by number: %v %v", got, err)
	}
	_ = s
	s2, a2, _, _ := newTest(t, state)
	got, err := a2.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: n.GetName()})
	if err != nil || got.GetUid() != n.GetUid() || got.GetLabels()["a"] != "b" {
		t.Errorf("after a restart: %v %v", got, err)
	}
	if err := s2.ResetProject(""); err != nil {
		t.Fatal(err)
	}
	if _, err := a2.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: n.GetName()}); code(err) != codes.NotFound {
		t.Errorf("after a reset: %v", err)
	}
}

func TestNamespaceURLs(t *testing.T) {
	for in, want := range map[string]string{
		"https://servicedirectory.googleapis.com/v1/projects/p/locations/us-east1/namespaces/n":            "projects/p/locations/us-east1/namespaces/n",
		"http://127.0.0.1:9031/servicedirectory/v1/projects/p/locations/us-east1/namespaces/n":             "projects/p/locations/us-east1/namespaces/n",
		"https://servicedirectory.googleapis.com/v1beta1/projects/p/locations/us-east1/namespaces/n":       "projects/p/locations/us-east1/namespaces/n",
		"projects/p/locations/us-east1/namespaces/n":                                                       "projects/p/locations/us-east1/namespaces/n",
		"https://servicedirectory.googleapis.com/v2/projects/p/locations/us-east1/namespaces/n":            "",
		"https://servicedirectory.googleapis.com/v1/projects/p/locations/us-east1/namespaces/n/services/s": "",
	} {
		got, ok := NamespaceName(in)
		if got != want || ok != (want != "") {
			t.Errorf("NamespaceName(%q) = %q, %v", in, got, ok)
		}
	}
}

// TestREST drives the JSON API as gcloud and the Terraform provider call
// it: under /servicedirectory/, with the version, camelCase bodies and
// snake_case or camelCase update masks.
func TestREST(t *testing.T) {
	s, _, _, _ := newTest(t, "")
	srv := httptest.NewServer(NewRESTHandler(s, nil))
	defer srv.Close()
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return resp.StatusCode, m
	}
	if c, m := call("POST", "/servicedirectory/v1/"+parent+"/namespaces?namespaceId=ns", `{"labels":{"a":"b"}}`); c != 200 || m["uid"] == "" {
		t.Fatalf("create: %d %v", c, m)
	}
	if c, m := call("POST", "/servicedirectory//v1/"+parent+"/namespaces/ns/services?serviceId=s", `{"annotations":{"k":"v"}}`); c != 200 {
		t.Fatalf("create service (the REST client's //v1/): %d %v", c, m)
	}
	if c, m := call("POST", "/servicedirectory/v1beta1/"+parent+"/namespaces/ns/services/s/endpoints?endpointId=e", `{"address":"10.0.0.1","port":80,"metadata":{"x":"y"}}`); c != 200 || m["createTime"] == nil {
		t.Fatalf("create endpoint v1beta1: %d %v", c, m)
	}
	if c, m := call("GET", "/servicedirectory/v1/"+parent+"/namespaces/ns/services/s/endpoints/e", ""); c != 200 || m["annotations"].(map[string]any)["x"] != "y" {
		t.Fatalf("get endpoint v1: %d %v", c, m)
	}
	if c, m := call("PATCH", "/servicedirectory/v1/"+parent+"/namespaces/ns/services/s/endpoints/e?updateMask=port,annotations", `{"port":8080}`); c != 200 || m["port"] != float64(8080) || m["annotations"] != nil {
		t.Fatalf("patch endpoint: %d %v", c, m)
	}
	if c, m := call("POST", "/servicedirectory/v1/"+parent+"/namespaces/ns/services/s:resolve", `{"maxEndpoints":1}`); c != 200 || len(m["service"].(map[string]any)["endpoints"].([]any)) != 1 {
		t.Fatalf("resolve: %d %v", c, m)
	}
	if c, m := call("POST", "/servicedirectory/v1/"+parent+"/namespaces/ns:setIamPolicy", `{"policy":{"bindings":[{"role":"roles/servicedirectory.viewer","members":["user:a@example.com"]}]}}`); c != 200 || m["etag"] == nil {
		t.Fatalf("setIamPolicy: %d %v", c, m)
	}
	if c, m := call("GET", "/servicedirectory/v1/projects/p1/locations", ""); c != 200 || len(m["locations"].([]any)) == 0 {
		t.Fatalf("locations: %d %v", c, m)
	}
	if c, _ := call("GET", "/servicedirectory/v1/projects/p1/locations/global", ""); c != 404 {
		t.Errorf("the global location: %d", c)
	}
	if c, m := call("GET", "/servicedirectory/v1/"+parent+"/namespaces/none", ""); c != 404 || m["error"].(map[string]any)["status"] != "NOT_FOUND" {
		t.Errorf("missing: %d %v", c, m)
	}
	if c, _ := call("DELETE", "/servicedirectory/v1/"+parent+"/namespaces/ns", ""); c != 200 {
		t.Errorf("delete: %d", c)
	}
}

func TestDirectory(t *testing.T) {
	s, a, _, _ := newTest(t, "")
	ctx := context.Background()
	ns := parent + "/namespaces/ns"
	_, _ = a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "ns", Namespace: &sdpb.Namespace{}})
	_, _ = a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web", Service: &sdpb.Service{}})
	_, _ = a.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: ns + "/services/web", EndpointId: "b", Endpoint: &sdpb.Endpoint{Address: "10.0.0.2", Port: 80}})
	_, _ = a.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: ns + "/services/web", EndpointId: "a", Endpoint: &sdpb.Endpoint{Address: "10.0.0.1", Port: 80}})
	d := s.Directory(ns)
	if len(d) != 1 || d[0].ID != "web" || len(d[0].Endpoints) != 2 || d[0].Endpoints[0].ID != "a" {
		t.Errorf("directory: %+v", d)
	}
	if name, project, ok := s.LookupNamespace("https://servicedirectory.googleapis.com/v1/projects/111/locations/us-east1/namespaces/ns"); !ok || name != ns || project != "p1" {
		t.Errorf("lookup by number: %q %q %v", name, project, ok)
	}
}
