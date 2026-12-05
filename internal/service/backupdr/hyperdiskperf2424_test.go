package backupdr

import (
	"net/http"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestRestoreHyperdiskBalancedHAPerf2424 (#2424): a Hyperdisk Balanced
// High Availability disk's provisioned IOPS and throughput are recorded in
// its backup's diskBackupProperties and carried through a restore: by
// default the backed-up disk's, else diskRestoreProperties', within
// Google's documented limits; other types refuse them.
func TestRestoreHyperdiskBalancedHAPerf2424(t *testing.T) {
	mem := &memVMs{data: map[string]string{}}
	api, err := compute.New(compute.Options{VMs: mem})
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer("", &fakeSQL{runs: map[string]Run{}}, "")
	s.SetCompute(func() Compute { return api })
	s.SetHyperdiskPerf(computeHAPerf{})
	op, err := api.Call("POST", "p", "regions/us-central1/disks", nil, map[string]any{"name": "ha", "sizeGb": "200",
		"type": "regions/us-central1/diskTypes/hyperdisk-balanced-high-availability", "provisionedIops": "8000",
		"provisionedThroughput": "500", "replicaZones": []any{"zones/us-central1-a", "zones/us-central1-f"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.Call("POST", "p", "regions/us-central1/operations/"+op["name"].(string)+"/wait", nil, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := call(t, s, "POST", loc+"/backupVaults?backupVaultId=v", `{"backupMinimumEnforcedRetentionDuration":"86400s"}`); code != 200 {
		t.Fatalf("vault: %d %v", code, out)
	}
	body := strings.Replace(strings.Replace(planBody, "sqladmin.googleapis.com/Instance", ComputeRegionDiskResourceType, 1), `,"logRetentionDays":"7"`, "", 1)
	if code, out := call(t, s, "POST", loc+"/backupPlans?backupPlanId=rd", body); code != 200 {
		t.Fatalf("plan: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/backupPlanAssociations?backupPlanAssociationId=ha",
		`{"backupPlan":"projects/p/locations/us-central1/backupPlans/rd","resourceType":"`+ComputeRegionDiskResourceType+`","resource":"projects/p/regions/us-central1/disks/ha"}`); code != 200 {
		t.Fatalf("association: %d %v", code, out)
	}
	code, bop := call(t, s, "POST", loc+"/backupPlanAssociations/ha:triggerBackup", `{"ruleId":"daily"}`)
	if code != 200 {
		t.Fatalf("triggerBackup: %d %v", code, bop)
	}
	if out := waitOp(t, s, bop); out["error"] != nil {
		t.Fatalf("backup: %v", out["error"])
	}
	_, a := call(t, s, "GET", loc+"/backupPlanAssociations/ha", "")
	_, list := call(t, s, "GET", "/v1/"+a["dataSource"].(string)+"/backups", "")
	b := list["backups"].([]any)[0].(map[string]any)
	if dp := b["diskBackupProperties"].(map[string]any); dp["provisionedIops"] != "8000" || dp["provisionedThroughput"] != "500" {
		t.Fatalf("diskBackupProperties: %v", dp)
	}
	env := `"regionDiskTargetEnvironment":{"project":"p","region":"us-central1","replicaZones":["zones/us-central1-a","zones/us-central1-f"]}`
	for props, want := range map[string]int{
		`"name":"x","provisionedIops":"200000"`:                                            http.StatusBadRequest, // above 100,000
		`"name":"x","provisionedIops":"2000"`:                                              http.StatusBadRequest, // below 3,000
		`"name":"x","sizeGb":"200","provisionedIops":"8000","provisionedThroughput":"100"`: http.StatusBadRequest, // below 140
		`"name":"x","provisionedIops":"8000","provisionedThroughput":"2001"`:               http.StatusBadRequest, // above IOPS/4
		`"name":"x","provisionedIops":"-5"`:                                                http.StatusBadRequest,
		`"name":"x","type":"pd-ssd","provisionedIops":"8000"`:                              http.StatusBadRequest,
		`"name":"x","type":"pd-extreme","provisionedThroughput":"500"`:                     http.StatusBadRequest,
		`"name":"x","type":"hyperdisk-balanced","provisionedIops":"8000"`:                  http.StatusNotImplemented,
	} {
		if code, out := call(t, s, "POST", "/v1/"+b["name"].(string)+":restore", `{`+env+`,"diskRestoreProperties":{`+props+`}}`); code != want {
			t.Errorf("restore with %s: %d %v, want %d", props, code, out, want)
		}
	}
	if code, out := call(t, s, "POST", "/v1/"+b["name"].(string)+":restore",
		`{"diskTargetEnvironment":{"project":"p","zone":"us-central1-a"},"diskRestoreProperties":{"name":"z"}}`); code != http.StatusBadRequest {
		t.Errorf("a Hyperdisk Balanced High Availability disk restored zonal: %d %v", code, out)
	}
	restore := func(props, disk, iops, tput string) {
		t.Helper()
		code, op := call(t, s, "POST", "/v1/"+b["name"].(string)+":restore", `{`+env+`,"diskRestoreProperties":{`+props+`}}`)
		if code != 200 {
			t.Fatalf("restore %s: %d %v", props, code, op)
		}
		if out := waitOp(t, s, op); out["error"] != nil {
			t.Fatalf("restore %s: %v", props, out["error"])
		}
		d, err := api.Call("GET", "p", "regions/us-central1/disks/"+disk, nil, nil)
		if err != nil || d["provisionedIops"] != iops || d["provisionedThroughput"] != tput {
			t.Errorf("restored %s: iops %v throughput %v, want %s %s (%v)", disk, d["provisionedIops"], d["provisionedThroughput"], iops, tput, err)
		}
	}
	restore(`"name":"same"`, "same", "8000", "500")
	restore(`"name":"more","provisionedIops":"20000","provisionedThroughput":"1000"`, "more", "20000", "1000")
	// Only IOPS: the backed-up throughput, within the new IOPS' range.
	restore(`"name":"iops","provisionedIops":"3000"`, "iops", "3000", "500")
	// Another type's backup values are not carried; pd-ssd takes none.
	code, op = call(t, s, "POST", "/v1/"+b["name"].(string)+":restore", `{`+env+`,"diskRestoreProperties":{"name":"ssd","type":"pd-ssd"}}`)
	if code != 200 {
		t.Fatalf("restore as pd-ssd: %d %v", code, op)
	}
	if out := waitOp(t, s, op); out["error"] != nil {
		t.Fatalf("restore as pd-ssd: %v", out["error"])
	}
	if d, _ := api.Call("GET", "p", "regions/us-central1/disks/ssd", nil, nil); d["provisionedIops"] != nil {
		t.Errorf("the pd-ssd restore has provisioned IOPS: %v", d)
	}
}

// computeHAPerf is Compute Engine's Hyperdisk Balanced High Availability
// rules, as cmd/cloudburrow wires them.
type computeHAPerf struct{}

func (computeHAPerf) HAType() string                           { return compute.HyperdiskBalancedHA }
func (computeHAPerf) HAPerfDefaults(size int64) (int64, int64) { return compute.HAPerfDefaults(size) }
func (computeHAPerf) HAPerfRanges(size, iops int64) (int64, int64, int64, int64) {
	return compute.HAPerfRanges(size, iops)
}
