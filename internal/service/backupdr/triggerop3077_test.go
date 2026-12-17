package backupdr

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// gatedSQL is a Cloud SQL whose backups stay RUNNING until the test ends
// them, so the window between triggerBackup and the backup being taken
// is held open deterministically.
type gatedSQL struct {
	fakeSQL
	gmu  sync.Mutex
	done map[string]chan struct{}
}

func (g *gatedSQL) Backup(project, instance, description string) (string, <-chan struct{}, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n++
	id := "run" + string(rune('0'+g.n))
	g.runs[id] = Run{Status: "RUNNING"}
	ch := make(chan struct{})
	g.gmu.Lock()
	g.done[id] = ch
	g.gmu.Unlock()
	return id, ch, nil
}

// end finishes run id with status, as Cloud SQL's backup does: the run's
// final record first, then its channel closed.
func (g *gatedSQL) end(id, status, msg string) {
	g.mu.Lock()
	g.runs[id] = Run{Status: status, Error: msg, EndTime: "2026-12-16T05:00:00Z"}
	g.mu.Unlock()
	g.gmu.Lock()
	close(g.done[id])
	g.gmu.Unlock()
}

// TestTriggerBackupOperationTracksBackup (#3077): triggerBackup's
// long-running operation runs as long as the backup it starts is being
// taken, and ends when the backup does: done with the association when
// the backup is ACTIVE, done with an error when the backup failed. gcloud's
// `backup-plan-associations trigger-backup --no-async` waits on it
// ("On demand backup in progress ... usually takes less than 15 minutes
// but could take up to 8 hours"), so a backups.list after it never sees the
// backup CREATING. (Without --no-async gcloud returns at once: its --async
// is enabled by default, which is what TestGcloudBackupDR tripped on.)
func TestTriggerBackupOperationTracksBackup(t *testing.T) {
	sql := &gatedSQL{fakeSQL: fakeSQL{runs: map[string]Run{}}, done: map[string]chan struct{}{}}
	s := NewServer("", sql, filepath.Join(t.TempDir(), "backupdr.json"))
	if code, out := call(t, s, "POST", loc+"/backupVaults?backupVaultId=v", `{"backupMinimumEnforcedRetentionDuration":"0s"}`); code != 200 {
		t.Fatalf("vault create: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/backupPlans?backupPlanId=plan", planBody); code != 200 {
		t.Fatalf("plan create: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/backupPlanAssociations?backupPlanAssociationId=a",
		`{"backupPlan":"projects/p/locations/us-central1/backupPlans/plan","resource":"projects/p/instances/db","resourceType":"sqladmin.googleapis.com/Instance"}`); code != 200 {
		t.Fatalf("association create: %d %v", code, out)
	}
	_, a := call(t, s, "GET", loc+"/backupPlanAssociations/a", "")
	ds, _ := a["dataSource"].(string)

	backups := func() []map[string]any {
		t.Helper()
		_, list := call(t, s, "GET", "/v1/"+ds+"/backups", "")
		var out []map[string]any
		for _, b := range list["backups"].([]any) {
			out = append(out, b.(map[string]any))
		}
		return out
	}
	opNow := func(name string) map[string]any {
		t.Helper()
		_, op := call(t, s, "GET", "/v1/"+name, "")
		return op
	}
	// waitOp polls operations.get as gcloud's --no-async does.
	waitOp := func(name string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			op := opNow(name)
			if op["done"] == true || time.Now().After(deadline) {
				return op
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	ruleState := func() any {
		_, a := call(t, s, "GET", loc+"/backupPlanAssociations/a", "")
		rs, _ := a["rulesConfigInfo"].([]any)
		if len(rs) != 1 {
			return nil
		}
		return rs[0].(map[string]any)["lastBackupState"]
	}

	// A backup that is taken.
	code, op := call(t, s, "POST", loc+"/backupPlanAssociations/a:triggerBackup", `{"ruleId":"daily"}`)
	if code != 200 || op["done"] == true {
		t.Fatalf("triggerBackup: %d %v, want a running operation", code, op)
	}
	name := op["name"].(string)
	// Held open: the operation must not end while the backup is CREATING.
	for i := 0; i < 20; i++ {
		if op := opNow(name); op["done"] == true {
			t.Fatalf("triggerBackup's operation is done while its backup is still being taken: %v (backups %v)", op, backups())
		}
		if bs := backups(); len(bs) != 1 || bs[0]["state"] != "CREATING" {
			t.Fatalf("the backup being taken: %v, want one CREATING", bs)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if st := ruleState(); st != "PENDING" {
		t.Errorf("the rule's lastBackupState while the backup is taken: %v, want PENDING", st)
	}
	sql.end("run1", "SUCCESSFUL", "")
	op = waitOp(name)
	if op["done"] != true || op["error"] != nil {
		t.Fatalf("triggerBackup's operation after the backup was taken: %v", op)
	}
	if r, _ := op["response"].(map[string]any); r == nil || !strings.HasSuffix(r["@type"].(string), "google.cloud.backupdr.v1.BackupPlanAssociation") {
		t.Errorf("triggerBackup's response: %v, want the BackupPlanAssociation", op["response"])
	}
	// The instant the operation is done, the backup is ACTIVE.
	if bs := backups(); len(bs) != 1 || bs[0]["state"] != "ACTIVE" {
		t.Fatalf("backups.list right after triggerBackup's operation ended: %v, want one ACTIVE", bs)
	}
	if st := ruleState(); st != "SUCCEEDED" {
		t.Errorf("the rule's lastBackupState after the backup: %v, want SUCCEEDED", st)
	}

	// A backup that fails: the operation ends with the error, the backup
	// is ERROR, and never before the run has failed.
	code, op = call(t, s, "POST", loc+"/backupPlanAssociations/a:triggerBackup", `{"ruleId":"daily"}`)
	if code != 200 || op["done"] == true {
		t.Fatalf("a second triggerBackup: %d %v", code, op)
	}
	name = op["name"].(string)
	time.Sleep(20 * time.Millisecond)
	if op := opNow(name); op["done"] == true {
		t.Fatalf("the second operation is done while its backup is still being taken: %v", op)
	}
	sql.end("run2", "FAILED", "the dump failed")
	op = waitOp(name)
	e, _ := op["error"].(map[string]any)
	if op["done"] != true || e == nil || !strings.Contains(e["message"].(string), "the dump failed") {
		t.Fatalf("triggerBackup's operation after its backup failed: %v, want done with the error", op)
	}
	states := map[any]int{}
	for _, b := range backups() {
		states[b["state"]]++
	}
	if states["ACTIVE"] != 1 || states["ERROR"] != 1 || len(states) != 2 {
		t.Errorf("backups after a taken and a failed backup: %v, want one ACTIVE and one ERROR", states)
	}
	if st := ruleState(); st != "FAILED" {
		t.Errorf("the rule's lastBackupState after a failed backup: %v, want FAILED", st)
	}
}
