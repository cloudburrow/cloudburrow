package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestCloudSQLConsoleConnectorEnforcementAndRegionalReplica (#1524): Edit's
// "Allow only Cloud SQL connectors" is settings.connectorEnforcement
// REQUIRED, unchecked NOT_REQUIRED; Create read replica's Zonal
// availability REGIONAL is the replica's settings.availabilityType.
func TestCloudSQLConsoleConnectorEnforcementAndRegionalReplica(t *testing.T) {
	var mu sync.Mutex
	bodies := map[string]string{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies[r.Method+" "+r.URL.Path] = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/pg") {
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "pg", "state": "RUNNABLE", "databaseVersion": "POSTGRES_17",
				"settings": map[string]any{"tier": "db-custom-1-3840", "connectorEnforcement": "REQUIRED", "settingsVersion": "2"}})
			return
		}
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		_, _ = io.WriteString(w, `{"kind":"sql#operation","name":"op","status":"DONE"}`)
	}))
	defer ts.Close()
	p := cloudSQLInstancesProvider{endpoint: strings.TrimPrefix(ts.URL, "http://"), versions: []string{"POSTGRES_17"}}
	ctx := context.Background()
	d, err := p.allOf(ctx, "proj", []string{"pg"})
	if err != nil {
		t.Fatal(err)
	}
	checked, regional := false, false
	if d.Edit != nil {
		for _, f := range d.Edit.Fields {
			checked = checked || (f.Name == "connectorEnforcement" && f.Default == "true")
		}
	}
	for _, a := range d.Actions {
		if a.ID == "create-replica" {
			for _, f := range a.Fields {
				regional = regional || (f.Name == "availabilityType" && len(f.Options) == 2)
			}
		}
	}
	if !checked {
		t.Error("Edit has no checked Allow only Cloud SQL connectors on an instance that requires them")
	}
	if !regional {
		t.Error("Create read replica has no Zonal availability")
	}
	for v, want := range map[string]string{"true": `"connectorEnforcement":"REQUIRED"`, "false": `"connectorEnforcement":"NOT_REQUIRED"`} {
		if err := p.Edit(ctx, "proj", []string{"pg"}, map[string]string{"tier": "t", "availabilityType": "ZONAL", "connectorEnforcement": v}); err != nil {
			t.Fatal(err)
		}
		if b := bodies["PATCH /v1/projects/proj/instances/pg"]; !strings.Contains(b, want) {
			t.Errorf("patch body with the box %s: %s", v, b)
		}
	}
	if err := p.ActAt(ctx, "proj", []string{"pg"}, "create-replica", map[string]string{"replica": "pg-r", "region": "us-central1",
		"availabilityType": "REGIONAL"}); err != nil {
		t.Fatal(err)
	}
	if b := bodies["POST /v1/projects/proj/instances"]; !strings.Contains(b, `"availabilityType":"REGIONAL"`) || !strings.Contains(b, `"masterInstanceName":"pg"`) {
		t.Errorf("replica insert body %s", b)
	}
}
