package backupdr

import (
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagementServers1524(t *testing.T) {
	state := filepath.Join(t.TempDir(), "s.json")
	s := NewServer("", &fakeSQL{runs: map[string]Run{}}, state)
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{"/managementServers?managementServerId=Bad_ID", `{}`, 400},
		{"/managementServers?managementServerId=m&requestId=00000000-0000-0000-0000-000000000000", `{}`, 400},
		{"/managementServers?managementServerId=m", `{"type":"OTHER"}`, 400},
		{"/managementServers?managementServerId=m", `{"networks":[{"network":"projects/p/global/networks/a"},{"network":"projects/p/global/networks/b"}]}`, 400},
		{"/managementServers?managementServerId=m", `{"networks":[{"network":"projects/p/global/networks/a","peeringMode":"VPC_PEERING"}]}`, 400},
		{"/managementServers?managementServerId=m", `{"networks":[{"network":"default"}]}`, 400},
		{"/managementServers?managementServerId=m", `{"description":"` + strings.Repeat("x", 2049) + `"}`, 400},
	} {
		if code, out := call(t, s, "POST", loc+c.path, c.body); code != c.code {
			t.Errorf("POST %s %.80s: %d %v, want %d", c.path, c.body, code, out, c.code)
		}
	}
	if code, _ := call(t, s, "POST", "/v1/projects/p/locations/us/managementServers?managementServerId=m", `{}`); code != 400 {
		t.Errorf("a management server in a multi-region: %d", code)
	}
	code, op := call(t, s, "POST", loc+"/managementServers?managementServerId=m",
		`{"description":"d","labels":{"k":"v"},"networks":[{"network":"projects/p/global/networks/default"}]}`)
	resp, _ := op["response"].(map[string]any)
	if code != 200 || op["done"] != true || resp["state"] != "READY" || resp["type"] != "BACKUP_RESTORE" {
		t.Fatalf("create: %d %v", code, op)
	}
	nets := resp["networks"].([]any)
	if nets[0].(map[string]any)["peeringMode"] != "PRIVATE_SERVICE_ACCESS" {
		t.Errorf("networks: %v", nets)
	}
	name := "projects/p/locations/us-central1/managementServers/m"
	if code, _ := call(t, s, "POST", loc+"/managementServers?managementServerId=m", `{}`); code != 409 {
		t.Errorf("the same name again: %d", code)
	}
	if code, _ := call(t, s, "POST", "/v1/projects/p/locations/us-east1/managementServers?managementServerId=m2", `{}`); code != 409 {
		t.Errorf("a second management server in the project: %d", code)
	}
	if code, out := call(t, s, "GET", "/v1/projects/p/locations/-/managementServers", ""); code != 200 || len(out["managementServers"].([]any)) != 1 {
		t.Errorf("list -: %d %v", code, out)
	}
	code, got := call(t, s, "GET", "/v1/"+name, "")
	uri, _ := got["managementUri"].(map[string]any)
	if code != 200 || got["description"] != "d" || uri["webUi"] == nil {
		t.Errorf("get: %d %v", code, got)
	}
	// The management console is not run: its paths answer 501.
	if code, out := call(t, s, "GET", "/agm/"+name+"/ui", ""); code != 501 || !strings.Contains(out["error"].(map[string]any)["message"].(string), "AGM") {
		t.Errorf("the console: %d %v", code, out)
	}

	// IAM: set, get with the etag, a stale etag is ABORTED.
	code, pol := call(t, s, "GET", "/v1/"+name+":getIamPolicy", "")
	if code != 200 || pol["etag"] == "" {
		t.Fatalf("getIamPolicy: %d %v", code, pol)
	}
	set := `{"policy":{"bindings":[{"role":"roles/backupdr.admin","members":["user:a@example.com"]}],"etag":"` + pol["etag"].(string) + `"}}`
	if code, out := call(t, s, "POST", "/v1/"+name+":setIamPolicy", set); code != 200 || len(out["bindings"].([]any)) != 1 {
		t.Errorf("setIamPolicy: %d %v", code, out)
	}
	if code, _ := call(t, s, "POST", "/v1/"+name+":setIamPolicy", set); code != 409 {
		t.Errorf("setIamPolicy with a stale etag: %d", code)
	}
	if code, out := call(t, s, "POST", "/v1/"+name+":testIamPermissions", `{"permissions":["backupdr.managementServers.get","x.y.z"]}`); code != 200 ||
		len(out["permissions"].([]any)) != 1 {
		t.Errorf("testIamPermissions: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/managementServers/none:testIamPermissions", `{"permissions":["backupdr.managementServers.get"]}`); code != 200 || out["permissions"] != nil {
		t.Errorf("testIamPermissions of a missing one: %d %v", code, out)
	}

	// The records outlive a restart.
	s2 := NewServer("", &fakeSQL{runs: map[string]Run{}}, state)
	if code, _ := call(t, s2, "GET", "/v1/"+name, ""); code != 200 {
		t.Errorf("after a restart: %d", code)
	}
	if code, op := call(t, s2, "DELETE", "/v1/"+name, ""); code != 200 || op["done"] != true {
		t.Errorf("delete: %d %v", code, op)
	}
	if code, _ := call(t, s2, "GET", "/v1/"+name, ""); code != 404 {
		t.Errorf("get after delete: %d", code)
	}
	if code, _ := call(t, s2, "DELETE", "/v1/"+name, ""); code != 404 {
		t.Errorf("delete twice: %d", code)
	}
}

func TestInitializeService1524(t *testing.T) {
	s := NewServer("", &fakeSQL{runs: map[string]Run{}}, "")
	init := func(location, body string) (int, map[string]any) {
		return call(t, s, "POST", "/v1/projects/p/locations/"+location+"/serviceConfig:initialize", body)
	}
	for _, c := range []struct{ location, body string }{
		{"us-central1", `{}`},
		{"us-central1", `{"resourceType":"sqladmin.googleapis.com/Instance"}`},
		{"us", `{"resourceType":"sqladmin.googleapis.com/Instance","cloudSqlInstanceInitializationConfig":{"edition":"ENTERPRISE"}}`},
		{"us", `{"resourceType":"sqladmin.googleapis.com/Instance","cloudSqlInstanceInitializationConfig":{"edition":"ENTERPRISE"},"backupPlanLocation":"europe-west1"}`},
		{"us", `{"resourceType":"compute.googleapis.com/Instance","backupPlanLocation":"us-central1"}`},
		{"us-central1", `{"resourceType":"compute.googleapis.com/Disk"}`},
		{"us-central1", `{"resourceType":"compute.googleapis.com/Instance","requestId":"nope"}`},
	} {
		if code, out := init(c.location, c.body); code != 400 {
			t.Errorf("%s %s: %d %v, want 400", c.location, c.body, code, out)
		}
	}
	if code, _ := init("us-central1", `{"resourceType":"storage.googleapis.com/Bucket"}`); code != 501 {
		t.Errorf("a bucket: %d", code)
	}
	if code, op := init("us-central1", `{"resourceType":"compute.googleapis.com/Instance","validateOnly":true}`); code != 200 || op["done"] != true {
		t.Errorf("validateOnly: %d %v", code, op)
	}
	if code, out := call(t, s, "GET", loc+"/backupPlans", ""); code != 200 || out["backupPlans"] != nil && len(out["backupPlans"].([]any)) != 0 {
		t.Errorf("validateOnly made a plan: %v", out)
	}
	for _, c := range []struct{ location, body, vault, plan, tz string }{
		{"us-central1", `{"resourceType":"compute.googleapis.com/Instance"}`,
			"projects/p/locations/us-central1/backupVaults/default-backup-vault-us-central1",
			"projects/p/locations/us-central1/backupPlans/default-compute-instance-plan-us-central1", "America/Chicago"},
		{"us", `{"resourceType":"sqladmin.googleapis.com/Instance","cloudSqlInstanceInitializationConfig":{"edition":"ENTERPRISE_PLUS"},"backupPlanLocation":"us-east1"}`,
			"projects/p/locations/us/backupVaults/default-backup-vault-us",
			"projects/p/locations/us-east1/backupPlans/default-csql-instance-ep-plan-us-east1-bv-us", "America/New_York"},
		{"us-central1", `{"resourceType":"sqladmin.googleapis.com/Instance","cloudSqlInstanceInitializationConfig":{"edition":"ENTERPRISE"}}`,
			"projects/p/locations/us-central1/backupVaults/default-backup-vault-us-central1",
			"projects/p/locations/us-central1/backupPlans/default-csql-instance-e-plan-us-central1", "America/Chicago"},
	} {
		code, op := init(c.location, c.body)
		resp, _ := op["response"].(map[string]any)
		if code != 200 || resp["backupVaultName"] != c.vault || resp["backupPlanName"] != c.plan {
			t.Fatalf("initialize %s: %d %v", c.body, code, op)
		}
		code, v := call(t, s, "GET", "/v1/"+c.vault, "")
		if code != 200 || v["backupMinimumEnforcedRetentionDuration"] != "86400s" {
			t.Errorf("vault: %d %v", code, v)
		}
		code, p := call(t, s, "GET", "/v1/"+c.plan, "")
		if code != 200 {
			t.Fatalf("plan: %d %v", code, p)
		}
		r := p["backupRules"].([]any)[0].(map[string]any)
		sch := r["standardSchedule"].(map[string]any)
		w := sch["backupWindow"].(map[string]any)
		want := "14"
		if strings.Contains(c.plan, "csql") {
			want = "8"
		}
		if sch["recurrenceType"] != "DAILY" || sch["timeZone"] != c.tz || w["startHourOfDay"] != 0.0 || w["endHourOfDay"] != 6.0 ||
			toString(r["backupRetentionDays"]) != want {
			t.Errorf("plan %s rule: %v", c.plan, r)
		}
		// Again: the same vault and plan.
		code, op = init(c.location, c.body)
		if resp, _ := op["response"].(map[string]any); code != 200 || resp["backupPlanName"] != c.plan {
			t.Errorf("initialize again: %d %v", code, op)
		}
	}
}

func toString(v any) string { return fmt.Sprint(v) }

// psaCompute is a Compute Engine whose networks all exist, and whose
// network projects/p/global/networks/connected alone has a Service
// Networking connection.
type psaCompute struct{}

func (psaCompute) Call(method, project, path string, query map[string][]string, body map[string]any) (map[string]any, error) {
	return map[string]any{"name": strings.TrimPrefix(path, "global/networks/")}, nil
}

func (psaCompute) ResolveNetwork(ref, project string) (string, bool) { return ref, true }

func (psaCompute) ConnectedRanges(network string) map[string]*net.IPNet {
	if network == "projects/p/global/networks/connected" {
		_, n, _ := net.ParseCIDR("10.20.0.0/24")
		return map[string]*net.IPNet{"r": n}
	}
	return nil
}

// TestManagementServerNeedsTheConnection2488: with Compute Engine served,
// a PRIVATE_SERVICE_ACCESS network with no Service Networking connection
// is FAILED_PRECONDITION; a connected one is accepted.
func TestManagementServerNeedsTheConnection2488(t *testing.T) {
	s := NewServer("", &fakeSQL{runs: map[string]Run{}}, filepath.Join(t.TempDir(), "s.json"))
	s.SetCompute(func() Compute { return psaCompute{} })
	code, out := call(t, s, "POST", loc+"/managementServers?managementServerId=m",
		`{"networks":[{"network":"projects/p/global/networks/default","peeringMode":"PRIVATE_SERVICE_ACCESS"}]}`)
	if e, _ := out["error"].(map[string]any); code != 400 || e["status"] != "FAILED_PRECONDITION" ||
		!strings.Contains(fmt.Sprint(e["message"]), "private services access connection") {
		t.Fatalf("an unconnected network: %d %v", code, out)
	}
	if code, op := call(t, s, "POST", loc+"/managementServers?managementServerId=m",
		`{"networks":[{"network":"projects/p/global/networks/connected"}]}`); code != 200 || op["done"] != true {
		t.Fatalf("a connected network: %d %v", code, op)
	}
}
