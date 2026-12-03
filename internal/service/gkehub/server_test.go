package gkehub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/fleet"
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
	members := []fleet.Member{{Membership: "projects/fh/locations/us-central1/memberships/c1", FleetProject: "fh", Region: "us-central1",
		Cluster: "projects/p1/locations/us-central1-a/clusters/c1", ClusterID: "abc", Running: true, Created: "2026-12-02T00:00:00Z"}}
	kicked := 0
	s, err := New(Options{State: state, Members: func() []fleet.Member { return members },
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
