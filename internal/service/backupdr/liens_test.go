package backupdr

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLiens records Backup and DR's liens by project.
type fakeLiens struct {
	mu     sync.Mutex
	liens  map[string]string // project -> origin
	placed int
}

func (f *fakeLiens) PlaceLien(project, origin, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.liens[project] == "" {
		f.placed++
	}
	f.liens[project] = origin
	return nil
}

func (f *fakeLiens) RemoveLiens(project, origin string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.liens[project] == origin {
		delete(f.liens, project)
	}
	return nil
}

func (f *fakeLiens) has(project string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.liens[project] == lienOrigin
}

// triggerBackup takes an on-demand backup through association a and
// waits for it, returning the backup's name.
func triggerBackup(t *testing.T, s *Server, ds string) string {
	t.Helper()
	code, op := call(t, s, "POST", loc+"/backupPlanAssociations/a:triggerBackup", `{"ruleId":"daily"}`)
	if code != 200 {
		t.Fatalf("triggerBackup: %d %v", code, op)
	}
	deadline := time.Now().Add(5 * time.Second)
	for op["done"] != true && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		_, op = call(t, s, "GET", "/v1/"+op["name"].(string), "")
	}
	if op["done"] != true || op["error"] != nil {
		t.Fatalf("triggerBackup's operation: %v", op)
	}
	_, list := call(t, s, "GET", "/v1/"+ds+"/backups", "")
	bs, _ := list["backups"].([]any)
	if len(bs) == 0 {
		t.Fatalf("backups.list: %v", list)
	}
	newest := ""
	for _, b := range bs {
		if n := b.(map[string]any)["name"].(string); n > newest {
			newest = n
		}
	}
	return newest
}

// TestEnforcedRetentionLien (#2501): a backup inside its enforced
// retention places Backup and DR's lien on its project; a lien the user
// removed comes back with the next such backup; it goes once no backup in
// the project is inside its enforced retention (deleted, or its retention
// past); a backup in a 0-day vault places none; it survives a restart.
func TestEnforcedRetentionLien(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var clock sync.Mutex
	at := func() time.Time { clock.Lock(); defer clock.Unlock(); return now }
	advance := func(d time.Duration) { clock.Lock(); now = now.Add(d); clock.Unlock() }

	sql := &fakeSQL{runs: map[string]Run{}}
	state := filepath.Join(t.TempDir(), "backupdr.json")
	l := &fakeLiens{liens: map[string]string{}}
	s := NewServer("", sql, state)
	s.setNow(at)
	s.UseLiens(l)
	if code, out := call(t, s, "POST", loc+"/backupVaults?backupVaultId=v", `{"backupMinimumEnforcedRetentionDuration":"86400s"}`); code != 200 {
		t.Fatalf("vault create: %d %v", code, out)
	}
	if l.has("projects/p") {
		t.Fatal("a lien before any backup")
	}
	if code, out := call(t, s, "POST", loc+"/backupPlans?backupPlanId=plan", planBody); code != 200 {
		t.Fatalf("plan create: %d %v", code, out)
	}
	assoc := `{"backupPlan":"projects/p/locations/us-central1/backupPlans/plan","resource":"projects/p/instances/db","resourceType":"sqladmin.googleapis.com/Instance"}`
	if code, out := call(t, s, "POST", loc+"/backupPlanAssociations?backupPlanAssociationId=a", assoc); code != 200 {
		t.Fatalf("association create: %d %v", code, out)
	}
	_, a := call(t, s, "GET", loc+"/backupPlanAssociations/a", "")
	ds := a["dataSource"].(string)

	first := triggerBackup(t, s, ds)
	if !l.has("projects/p") {
		t.Fatal("no lien on the project of a backup inside its one-day enforced retention")
	}
	// The user removes the lien; the next backup with enforced retention
	// re-applies it ("Backup and DR re-applies the lien automatically").
	_ = l.RemoveLiens("projects/p", lienOrigin)
	advance(time.Hour)
	second := triggerBackup(t, s, ds)
	if !l.has("projects/p") || l.placed != 2 {
		t.Fatalf("the lien after a new backup: %v, placed %d times; want re-applied", l.liens, l.placed)
	}
	// A call that takes no backup does not re-apply a removed lien.
	_ = l.RemoveLiens("projects/p", lienOrigin)
	call(t, s, "GET", "/v1/"+ds+"/backups", "")
	if l.has("projects/p") {
		t.Error("a list call re-applied the removed lien")
	}
	_ = l.PlaceLien("projects/p", lienOrigin, lienReason)

	// The records, the lien's project among them, survive a restart.
	s2 := NewServer("", sql, state)
	if !s2.st.Liens["p"] {
		t.Errorf("the lien's project after a restart: %v", s2.st.Liens)
	}

	// The first backup's enforced retention ends; the second's still runs.
	advance(24*time.Hour - 30*time.Minute)
	if code, out := call(t, s, "DELETE", "/v1/"+first, ""); code != 200 {
		t.Fatalf("deleting the first backup after its enforced retention: %d %v", code, out)
	}
	if !l.has("projects/p") {
		t.Fatal("the lien went while the second backup is inside its enforced retention")
	}
	// The second's ends too: the scheduler's tick lifts the lien.
	advance(time.Hour)
	s.tick(at().Add(-48 * time.Hour)) // a time no rule is due at; the lien uses s.now
	if l.has("projects/p") {
		t.Errorf("the lien after every backup's enforced retention ended: %v", l.liens)
	}
	if _, ok := s.st.Liens["p"]; ok {
		t.Error("the lien's project is still recorded")
	}
	if code, _ := call(t, s, "GET", "/v1/"+second, ""); code != 200 {
		t.Error("the second backup went with the lien")
	}

	// A 0-day vault's backups are past their enforced retention when
	// taken: no lien.
	if code, out := call(t, s, "DELETE", loc+"/backupPlanAssociations/a", ""); code != 200 {
		t.Fatalf("association delete: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/backupVaults?backupVaultId=z", `{"backupMinimumEnforcedRetentionDuration":"0s"}`); code != 200 {
		t.Fatalf("0-day vault create: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/backupPlans?backupPlanId=zplan", strings.Replace(planBody, "backupVaults/v", "backupVaults/z", 1)); code != 200 {
		t.Fatalf("plan create: %d %v", code, out)
	}
	if code, out := call(t, s, "POST", loc+"/backupPlanAssociations?backupPlanAssociationId=a", strings.Replace(assoc, "backupPlans/plan", "backupPlans/zplan", 1)); code != 200 {
		t.Fatalf("association create: %d %v", code, out)
	}
	_, a = call(t, s, "GET", loc+"/backupPlanAssociations/a", "")
	triggerBackup(t, s, a["dataSource"].(string))
	if l.has("projects/p") {
		t.Error("a lien for a backup in a 0-day vault")
	}

	// A reset project's backups take their lien with them.
	advance(time.Hour)
	if code, out := call(t, s, "PATCH", "/v1/"+second+"?updateMask=enforcedRetentionEndTime",
		`{"enforcedRetentionEndTime":"`+at().Add(time.Hour).Format(time.RFC3339)+`"}`); code != 200 {
		t.Fatalf("extending the second backup's enforced retention: %d %v", code, out)
	}
	_ = l.PlaceLien("projects/p", lienOrigin, lienReason)
	s.mu.Lock()
	s.st.Liens["p"] = true
	s.mu.Unlock()
	if err := s.ResetProject(t.Context(), "p"); err != nil {
		t.Fatal(err)
	}
	if l.has("projects/p") {
		t.Error("the lien after the project's reset")
	}
}
