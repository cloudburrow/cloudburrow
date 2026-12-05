package redisadmin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

// call sends method path body to srv and returns the status and the body.
func call(t *testing.T, srv *httptest.Server, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestInstanceDiscoveryFields2435: over JSON, an instance's
// maintenanceVersion and tags are accepted (v1 and v1beta1), the version
// is answered under v1beta1 as v1's, a self-service update follows
// Google's rules, and the output-only satisfiesPzi a body sets is
// ignored.
func TestInstanceDiscoveryFields2435(t *testing.T) {
	s, _, _ := newCreating(t, store.NewMemory())
	// Tags are bound in Resource Manager since #2457 (tags2457_test.go).
	bound := &recordingBinder{}
	s.SetTags(func() TagBinder { return bound })
	tr := Transcoder()
	s.Register(tr)
	NewInstanceV1Beta1Server(s).Register(tr)
	srv := httptest.NewServer(s.DiscoveryFields(v1beta1JSON(tr)))
	defer srv.Close()
	newest := newestRelease(DefaultRedisVersion)

	code, b := call(t, srv, http.MethodPost, "/v1beta1/"+parent+"/instances?instanceId=i",
		`{"tier":"BASIC","memorySizeGb":1,"maintenanceVersion":"`+newest+`","satisfiesPzi":true,"tags":{"123/environment":"production"}}`)
	if code != http.StatusOK {
		t.Fatalf("v1beta1 create = %d %s", code, b)
	}
	inst, err := s.GetInstance(context.Background(), &redispb.GetInstanceRequest{Name: parent + "/instances/i"})
	for i := 0; err == nil && inst.GetState() != redispb.Instance_READY && i < 500; i++ {
		inst, err = s.GetInstance(context.Background(), &redispb.GetInstanceRequest{Name: parent + "/instances/i"})
	}
	if err != nil || inst.GetMaintenanceVersion() != newest || len(inst.GetAvailableMaintenanceVersions()) != 0 {
		t.Fatalf("v1 instance = %v, %v; want maintenance_version %s and none newer", inst, err, newest)
	}
	if want := RedisFullResourcePrefix + parent + "/instances/i"; len(bound.bound) != 1 || bound.bound[0] != want+" 123/environment=production" {
		t.Errorf("bound %v; want %s's tag", bound.bound, want)
	}
	_, b = call(t, srv, http.MethodGet, "/v1beta1/"+parent+"/instances/i", "")
	var got map[string]any
	_ = json.Unmarshal([]byte(b), &got)
	if got["maintenanceVersion"] != newest || got["satisfiesPzi"] != nil || got["tags"] != nil {
		t.Errorf("v1beta1 get = %s; want maintenanceVersion %s, no satisfiesPzi (false), no tags (input only)", b, newest)
	}

	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		// Not newer: the version running, an unknown one.
		{http.MethodPatch, "/v1beta1/" + parent + "/instances/i?updateMask=maintenance_version", `{"maintenanceVersion":"` + newest + `"}`, 400},
		{http.MethodPatch, "/v1/" + parent + "/instances/i?updateMask=maintenanceVersion", `{"maintenanceVersion":"20200101_00_00"}`, 400},
		// gcloud's --maintenance-version=current_default.
		{http.MethodPatch, "/v1beta1/" + parent + "/instances/i?updateMask=maintenance_version", `{"maintenanceVersion":"current_default"}`, 200},
		// Tags are immutable, and keyed as Resource Manager keys them.
		{http.MethodPatch, "/v1/" + parent + "/instances/i?updateMask=labels", `{"tags":{"123/env":"prod"}}`, 400},
		{http.MethodPost, "/v1/" + parent + "/instances?instanceId=j", `{"tier":"BASIC","memorySizeGb":1,"tags":{"env":"prod"}}`, 400},
		// A new instance runs the newest release only.
		{http.MethodPost, "/v1/" + parent + "/instances?instanceId=k", `{"tier":"BASIC","memorySizeGb":1,"maintenanceVersion":"20200101_00_00"}`, 400},
		{http.MethodPost, "/v1/" + parent + "/instances?instanceId=l", `{"tier":"BASIC","memorySizeGb":1,"tags":"x"}`, 400},
	} {
		if code, b := call(t, srv, c.method, c.path, c.body); code != c.want {
			t.Errorf("%s %s %s = %d %s; want %d", c.method, c.path, c.body, code, b, c.want)
		}
	}
}

// TestClusterDiscoveryFields2435: a cluster answers its maintenance
// versions and aclPolicyInSync over JSON, refuses a self-service update
// to a version that is not newer, and keeps allowFewerZonesDeployment
// immutable; over gRPC the mask paths stay refused.
func TestClusterDiscoveryFields2435(t *testing.T) {
	api := NewServer(Instance{Project: "p"}, nil)
	api.clusters = &clusters{api: api, byName: map[string]*clusterRecord{}, busy: map[string]string{}}
	const name = "projects/p/locations/us-central1/clusters/c"
	api.clusters.byName[name] = &clusterRecord{Name: name, ShardCount: 1, NodeType: "REDIS_SHARED_CORE_NANO",
		AclPolicy: "projects/p/locations/us-central1/aclPolicies/a", state: clusterpb.Cluster_ACTIVE}
	cs := NewClusterServer(api)
	tr := Transcoder()
	cs.Register(tr)
	srv := httptest.NewServer(api.DiscoveryFields(v1beta1JSON(tr)))
	defer srv.Close()
	newest := newestRelease(clusterLine)
	for _, v := range []string{"/v1/", "/v1beta1/"} {
		code, b := call(t, srv, http.MethodGet, v+name, "")
		var got map[string]any
		_ = json.Unmarshal([]byte(b), &got)
		if code != 200 || got["effectiveMaintenanceVersion"] != newest || got["aclPolicyInSync"] != true ||
			got["availableMaintenanceVersions"] != nil || got["maintenanceVersion"] != nil {
			t.Errorf("GET %s = %d %s", v+name, code, b)
		}
	}
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/v1/" + name + "?updateMask=maintenanceVersion", `{"maintenanceVersion":"` + newest + `"}`, 400},
		{"/v1beta1/" + name + "?updateMask=maintenance_version", `{"maintenanceVersion":"20200101_00_00"}`, 400},
		{"/v1/" + name + "?updateMask=allowFewerZonesDeployment", `{"allowFewerZonesDeployment":true}`, 400},
		{"/v1/" + name + "?updateMask=simulateMaintenanceEvent", `{"simulateMaintenanceEvent":"yes"}`, 400},
	} {
		if code, b := call(t, srv, http.MethodPatch, c.path, c.body); code != c.want {
			t.Errorf("PATCH %s %s = %d %s; want %d", c.path, c.body, code, b, c.want)
		}
	}
	// gRPC: no published proto has the field, so its path is refused.
	_, err := cs.UpdateCluster(context.Background(), &clusterpb.UpdateClusterRequest{Cluster: &clusterpb.Cluster{Name: name},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}}})
	if err == nil || !strings.Contains(err.Error(), "not an updatable field") {
		t.Errorf("gRPC maintenance_version update = %v; want refused", err)
	}
	// A new cluster runs the newest release, keeps allowFewerZonesDeployment,
	// and has no maintenance event to simulate yet.
	r := &clusterRecord{}
	mv, bad := "20200101_00_00", true
	if err := clusterExtrasCreate(&discoveryExtras{maintenanceVersion: &mv}, r); err == nil {
		t.Error("create with an older maintenance version was accepted")
	}
	if err := clusterExtrasCreate(&discoveryExtras{allowFewerZones: &bad}, r); err != nil || r.Release != newest || !r.AllowFewerZones {
		t.Errorf("create = %v, %+v", err, r)
	}
	if err := clusterExtrasCreate(&discoveryExtras{simulate: true}, r); err == nil {
		t.Error("create with simulateMaintenanceEvent was accepted")
	}
}

// TestMaintenanceReleases2435: every redis_version and the cluster line
// have a release, Google's date-based shape, and moves go newer only.
func TestMaintenanceReleases2435(t *testing.T) {
	for _, line := range append(append([]string(nil), Versions...), clusterLine) {
		n := newestRelease(line)
		if len(n) != len("20210712_00_00") || n[8] != '_' {
			t.Errorf("%s's newest release is %q", line, n)
		}
		if _, err := moveRelease(line, n, n); err == nil {
			t.Errorf("%s: a move to the running release was accepted", line)
		}
		if got, err := moveRelease(line, n, currentDefault); err != nil || got != n {
			t.Errorf("%s: current_default = %q, %v", line, got, err)
		}
	}
	saved := maintenanceReleases["REDIS_7_0"]
	defer func() { maintenanceReleases["REDIS_7_0"] = saved }()
	maintenanceReleases["REDIS_7_0"] = []string{"20260101_00_00", "20260201_00_00", "20260301_00_00"}
	if av := availableReleases("REDIS_7_0", "20260201_00_00"); len(av) != 1 || av[0] != "20260301_00_00" {
		t.Errorf("available = %v", av)
	}
	if _, err := moveRelease("REDIS_7_0", "20260201_00_00", "20260101_00_00"); err == nil {
		t.Error("a move to an older release was accepted")
	}
	if got, err := moveRelease("REDIS_7_0", "20260101_00_00", "20260301_00_00"); err != nil || got != "20260301_00_00" {
		t.Errorf("a move to a newer release = %q, %v", got, err)
	}
}

// recordingBinder accepts every tag, recording the bindings made.
type recordingBinder struct{ bound []string }

func (b *recordingBinder) BindTags(resource string, tags map[string]string, validateOnly bool) error {
	if !validateOnly {
		for k, v := range tags {
			b.bound = append(b.bound, resource+" "+k+"="+v)
		}
	}
	return nil
}

func (b *recordingBinder) UnbindTags(string) error { return nil }
