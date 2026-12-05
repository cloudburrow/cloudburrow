package backupdr

import (
	"net/http"
	"testing"
)

// TestDataSourcePatchAllowMissing2413 (#2413): dataSources.patch with
// allowMissing ("Enable upsert") makes the missing data source in its
// vault, PASSIVE and naming no resource; without it, NOT_FOUND; a missing
// vault, a bad ID, a bad requestId and a mask naming an output-only field
// are refused.
func TestDataSourcePatchAllowMissing2413(t *testing.T) {
	s := NewServer("", &fakeSQL{runs: map[string]Run{}}, "")
	if code, out := call(t, s, "POST", loc+"/backupVaults?backupVaultId=v", `{"backupMinimumEnforcedRetentionDuration":"86400s"}`); code != 200 {
		t.Fatalf("vault: %d %v", code, out)
	}
	ds := loc + "/backupVaults/v/dataSources/up"
	labels := `{"labels":{"team":"a"}}`
	for path, want := range map[string]int{
		ds + "?updateMask=labels": http.StatusNotFound,
		loc + "/backupVaults/nope/dataSources/up?updateMask=labels&allowMissing=true":  http.StatusNotFound,
		loc + "/backupVaults/v/dataSources/Bad_ID?updateMask=labels&allowMissing=true": http.StatusBadRequest,
		ds + "?allowMissing=true":                                  http.StatusBadRequest,
		ds + "?updateMask=state&allowMissing=true":                 http.StatusBadRequest,
		ds + "?updateMask=labels&allowMissing=true&requestId=nope": http.StatusBadRequest,
	} {
		if code, out := call(t, s, "PATCH", path, labels); code != want {
			t.Errorf("PATCH %s: %d %v, want %d", path, code, out, want)
		}
	}
	if code, _ := call(t, s, "GET", ds, ""); code != http.StatusNotFound {
		t.Fatalf("a refused upsert made the data source: %d", code)
	}
	code, op := call(t, s, "PATCH", ds+"?updateMask=labels&allowMissing=true&requestId=6f1c2a4e-0b8d-4c55-9b1e-1d2f3a4b5c6d", labels)
	if code != 200 || op["done"] != true {
		t.Fatalf("upsert: %d %v", code, op)
	}
	resp := op["response"].(map[string]any)
	if resp["name"] != "projects/p/locations/us-central1/backupVaults/v/dataSources/up" || resp["configState"] != "PASSIVE" ||
		resp["state"] != "ACTIVE" || resp["backupCount"] != "0" || resp["dataSourceGcpResource"] != nil ||
		resp["labels"].(map[string]any)["team"] != "a" {
		t.Fatalf("upserted data source: %v", resp)
	}
	// It is listed, and a second patch, with or without allowMissing,
	// updates it.
	_, list := call(t, s, "GET", loc+"/backupVaults/v/dataSources", "")
	if l := list["dataSources"].([]any); len(l) != 1 {
		t.Fatalf("list: %v", list)
	}
	for _, q := range []string{"?updateMask=labels&allowMissing=true", "?updateMask=labels"} {
		if code, op := call(t, s, "PATCH", ds+q, `{"labels":{"team":"b"}}`); code != 200 ||
			op["response"].(map[string]any)["labels"].(map[string]any)["team"] != "b" ||
			op["response"].(map[string]any)["createTime"] != resp["createTime"] {
			t.Errorf("PATCH %s of the upserted data source: %d %v", q, code, op)
		}
	}
	// The vault holds it: deleting the vault needs force or
	// ignoreInactiveDatasources, as for any data source no association
	// protects.
	if code, _ := call(t, s, "DELETE", loc+"/backupVaults/v", ""); code != http.StatusBadRequest {
		t.Errorf("deleting the vault holding it: %d", code)
	}
	if code, out := call(t, s, "DELETE", loc+"/backupVaults/v?ignoreInactiveDatasources=true", ""); code != 200 {
		t.Errorf("deleting the vault with ignoreInactiveDatasources: %d %v", code, out)
	}
}
