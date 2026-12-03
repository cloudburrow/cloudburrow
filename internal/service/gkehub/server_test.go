package gkehub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/gke"
	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
)

func call(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// TestFleetFeatureAndMemberships2357: the servicedirectory feature's
// create (an operation, done), duplicate, get, list, patch of its labels
// and delete; other features refused; the memberships read from the
// registered clusters; their create refused; persistence.
func TestFleetFeatureAndMemberships2357(t *testing.T) {
	state := filepath.Join(t.TempDir(), "gkehub.json")
	members := []gke.FleetMember{{Membership: "projects/fh/locations/us-central1/memberships/c1", FleetProject: "fh", Region: "us-central1",
		Cluster: "projects/p1/locations/us-central1-a/clusters/c1", ClusterID: "abc", Running: true, Created: "2026-12-02T00:00:00Z"}}
	kicked := 0
	s, err := New(Options{State: state, Members: func() []gke.FleetMember { return members },
		Regions: func() []string { return []string{"us-central1", "europe-west1"} }, Changed: func() { kicked++ }})
	if err != nil {
		t.Fatal(err)
	}
	h := NewRESTHandler(s, nil)
	base := "/gkehub/v1alpha/projects/fh/locations/global"
	code, op := call(t, h, http.MethodPost, base+"/features?featureId=servicedirectory", `{"labels":{"a":"b"}}`)
	if code != 200 || op["done"] != true || !strings.Contains(op["name"].(string), "/operations/operation-") {
		t.Fatalf("create = %d %v", code, op)
	}
	resp := op["response"].(map[string]any)
	if resp["@type"] != "type.googleapis.com/google.cloud.gkehub.v1alpha.Feature" || resp["name"] != "projects/fh/locations/global/features/servicedirectory" ||
		resp["resourceState"].(map[string]any)["state"] != "ACTIVE" {
		t.Errorf("create response = %v", resp)
	}
	if kicked != 1 {
		t.Errorf("Changed called %d times", kicked)
	}
	code, got := call(t, h, http.MethodGet, "/gkehub/v1alpha/"+op["name"].(string), "")
	if code != 200 || got["done"] != true {
		t.Errorf("operation get = %d %v", code, got)
	}
	code, got = call(t, h, http.MethodPost, base+"/features?featureId=servicedirectory", `{}`)
	if code != 409 || got["error"].(map[string]any)["status"] != "ALREADY_EXISTS" {
		t.Errorf("duplicate = %d %v", code, got)
	}
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{base + "/features?featureId=configmanagement", `{}`, 501},
		{base + "/features?featureId=nonsense", `{}`, 400},
		{"/gkehub/v1/projects/fh/locations/us-central1/features?featureId=servicedirectory", `{}`, 400},
		{base + "/features?featureId=servicedirectory", `{"spec":{"x":1}}`, 400},
		{"/gkehub/v1/projects/fh/locations/us-central1/memberships?membershipId=m", `{}`, 501},
	} {
		if code, got := call(t, h, http.MethodPost, c.path, c.body); code != c.code {
			t.Errorf("POST %s %s = %d %v, want %d", c.path, c.body, code, got, c.code)
		}
	}
	// Its state, as the controller reports it.
	s.SetMemberStates(number("fh"), ServiceDirectory, map[string]MemberState{"projects/" + number("fh") + "/locations/us-central1/memberships/c1": {Code: "OK"}})
	code, got = call(t, h, http.MethodGet, "/gkehub/v1/projects/fh/locations/global/features/servicedirectory", "")
	ms, _ := got["membershipStates"].(map[string]any)
	if code != 200 || got["labels"].(map[string]any)["a"] != "b" || len(ms) != 1 {
		t.Errorf("get = %d %v", code, got)
	}
	code, got = call(t, h, http.MethodGet, "/gkehub/v1/projects/"+number("fh")+"/locations/global/features", "")
	if code != 200 || len(got["resources"].([]any)) != 1 {
		t.Errorf("list = %d %v", code, got)
	}
	code, got = call(t, h, http.MethodPatch, base+"/features/servicedirectory?updateMask=labels", `{"labels":{"c":"d"}}`)
	if code != 200 || got["response"].(map[string]any)["labels"].(map[string]any)["c"] != "d" {
		t.Errorf("patch = %d %v", code, got)
	}
	if !s.Enabled(ServiceDirectory)[number("fh")] {
		t.Error("the feature is not enabled")
	}
	// Persistence.
	s2, err := New(Options{State: state})
	if err != nil {
		t.Fatal(err)
	}
	if !s2.Enabled(ServiceDirectory)[number("fh")] {
		t.Error("the feature did not survive a restart")
	}
	// Memberships.
	code, got = call(t, h, http.MethodGet, "/gkehub/v1/projects/fh/locations/-/memberships", "")
	res, _ := got["resources"].([]any)
	if code != 200 || len(res) != 1 {
		t.Fatalf("memberships = %d %v", code, got)
	}
	m := res[0].(map[string]any)
	if m["name"] != "projects/fh/locations/us-central1/memberships/c1" ||
		m["endpoint"].(map[string]any)["gkeCluster"].(map[string]any)["resourceLink"] != "//container.googleapis.com/projects/p1/locations/us-central1-a/clusters/c1" ||
		m["state"].(map[string]any)["code"] != "READY" {
		t.Errorf("membership = %v", m)
	}
	if code, _ := call(t, h, http.MethodGet, "/gkehub/v1beta1/projects/fh/locations/us-central1/memberships/c1", ""); code != 200 {
		t.Errorf("v1beta1 get = %d", code)
	}
	if code, _ := call(t, h, http.MethodGet, "/gkehub/v1/projects/fh/locations/europe-west1/memberships/c1", ""); code != 404 {
		t.Errorf("membership elsewhere = %d", code)
	}
	if code, _ := call(t, h, http.MethodDelete, "/gkehub/v1/projects/fh/locations/us-central1/memberships/c1", ""); code != 501 {
		t.Errorf("membership delete = %d", code)
	}
	if code, got := call(t, h, http.MethodGet, "/gkehub/v1/projects/fh/locations", ""); code != 200 || len(got["locations"].([]any)) != 3 {
		t.Errorf("locations = %d %v", code, got)
	}
	// Delete.
	code, got = call(t, h, http.MethodDelete, base+"/features/servicedirectory?force=true", "")
	if code != 200 || got["response"].(map[string]any)["@type"] != "type.googleapis.com/google.protobuf.Empty" {
		t.Errorf("delete = %d %v", code, got)
	}
	if code, _ := call(t, h, http.MethodGet, base+"/features/servicedirectory", ""); code != 404 {
		t.Errorf("get after delete = %d", code)
	}
}

const clusterObjects = `{"items":[
 {"kind":"ServiceDirectoryRegistrationPolicy","metadata":{"name":"default","namespace":"web"},
  "spec":{"resources":[{"kind":"Service","selector":{"matchLabels":{"sd-import":"true"}},"annotationsToSync":["tier"]}]}},
 {"kind":"ServiceDirectoryRegistrationPolicy","metadata":{"name":"other","namespace":"web"},"spec":{}},
 {"kind":"ServiceDirectoryRegistrationPolicy","metadata":{"name":"default","namespace":"empty"},"spec":{"resources":[{"kind":"Service"}]}},
 {"kind":"Service","metadata":{"name":"front","namespace":"web","labels":{"sd-import":"true"},"annotations":{"tier":"a","skip":"x"}},
  "spec":{"type":"ClusterIP","clusterIP":"10.96.0.10","clusterIPs":["10.96.0.10"],"ports":[{"port":80},{"port":443}]}},
 {"kind":"Service","metadata":{"name":"np","namespace":"web","labels":{"sd-import":"true"}},
  "spec":{"type":"NodePort","clusterIP":"10.96.0.11","ports":[{"port":80,"nodePort":30007}]}},
 {"kind":"Service","metadata":{"name":"lb","namespace":"web","labels":{"sd-import":"true"}},
  "spec":{"type":"LoadBalancer","clusterIP":"10.96.0.12","ports":[{"port":80,"nodePort":30008}]},"status":{"loadBalancer":{"ingress":[{"ip":"10.0.0.50"}]}}},
 {"kind":"Service","metadata":{"name":"hl","namespace":"web","labels":{"sd-import":"true"}},
  "spec":{"type":"ClusterIP","clusterIP":"None","ports":[{"port":9000}]}},
 {"kind":"Service","metadata":{"name":"unlabelled","namespace":"web"},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.13","ports":[{"port":80}]}},
 {"kind":"Service","metadata":{"name":"nopolicy","namespace":"other","labels":{"sd-import":"true"}},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.14","ports":[{"port":80}]}},
 {"kind":"Service","metadata":{"name":"emptysel","namespace":"empty","labels":{"sd-import":"true"}},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.15","ports":[{"port":80}]}},
 {"kind":"EndpointSlice","metadata":{"name":"np-x","namespace":"web","labels":{"kubernetes.io/service-name":"np"}},
  "endpoints":[{"addresses":["10.244.1.5"],"conditions":{"ready":true},"nodeName":"n1"},{"addresses":["10.244.2.5"],"conditions":{"ready":false},"nodeName":"n2"}],"ports":[{"port":8080}]},
 {"kind":"EndpointSlice","metadata":{"name":"hl-x","namespace":"web","labels":{"kubernetes.io/service-name":"hl"}},
  "endpoints":[{"addresses":["10.244.1.9"],"conditions":{"ready":true},"nodeName":"n1"}],"ports":[{"port":9000}]},
 {"kind":"Node","metadata":{"name":"n1"},"status":{"addresses":[{"type":"InternalIP","address":"172.18.0.5"},{"type":"Hostname","address":"n1"}]}},
 {"kind":"Node","metadata":{"name":"n2"},"status":{"addresses":[{"type":"InternalIP","address":"172.18.0.6"}]}}
]}`

// TestPlanServiceDirectory2357: the default policy's selector picks the
// labelled Services of its namespace; ClusterIP, NodePort (ready pods'
// nodes), LoadBalancer and headless Services' endpoints, with the
// synced annotations and the cluster's network; another policy name is
// reported and ignored; an empty selector selects nothing.
func TestPlanServiceDirectory2357(t *testing.T) {
	m := gke.FleetMember{Membership: "projects/fh/locations/us-central1/memberships/c1", FleetProject: "fh", Region: "us-central1",
		Cluster: "projects/p1/locations/us-central1-a/clusters/c1", Network: "projects/p1/global/networks/default"}
	regs, problems, err := PlanServiceDirectory([]byte(clusterObjects), m)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "web/other") {
		t.Errorf("problems = %q", problems)
	}
	got := map[string][]servicedirectory.Endpoint{}
	for _, r := range regs {
		if r.Namespace != "projects/fh/locations/us-central1/namespaces/web" {
			t.Errorf("namespace = %s", r.Namespace)
		}
		got[r.Service] = r.Endpoints
	}
	if len(got) != 4 {
		t.Fatalf("registered %v", got)
	}
	net := "projects/" + number("p1") + "/locations/global/networks/default"
	want := map[string][]string{"front": {"10.96.0.10:80", "10.96.0.10:443"}, "np": {"172.18.0.5:30007"}, "lb": {"10.0.0.50:80"}, "hl": {"10.244.1.9:9000"}}
	for svc, w := range want {
		var have []string
		for _, e := range got[svc] {
			have = append(have, e.Address+":"+itoa(e.Port))
			if e.Network != net || !strings.HasPrefix(e.Name, "c1-") || len(e.Name) != len("c1-12345") {
				t.Errorf("%s endpoint %+v", svc, e)
			}
		}
		if strings.Join(have, ",") != strings.Join(w, ",") {
			t.Errorf("%s endpoints = %v, want %v", svc, have, w)
		}
	}
	if a := got["front"][0].Annotations; len(a) != 1 || a["tier"] != "a" {
		t.Errorf("front annotations = %v", a)
	}
	if got["np"][0].Annotations != nil {
		t.Errorf("np annotations = %v", got["np"][0].Annotations)
	}
}

func itoa(n int32) string { b, _ := json.Marshal(n); return string(b) }
