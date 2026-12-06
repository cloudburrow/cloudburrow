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

// TestCloudSQLConsoleLogStorage (#2478): an instance's page shows its
// transactionalLogStorageState as Transaction log storage, and one whose
// point-in-time recovery log is on DISK offers Switch transaction logs to
// Cloud Storage, which sends instances.patch with
// switchTransactionLogsToCloudStorageEnabled alone; an instance switching,
// or a replica, does not offer it.
func TestCloudSQLConsoleLogStorage(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]string{}
	inst := func(name, state, master string) map[string]any {
		m := map[string]any{"name": name, "state": "RUNNABLE", "databaseVersion": "MYSQL_8_4", "instanceType": "CLOUD_SQL_INSTANCE",
			"settings": map[string]any{"tier": "t", "backupConfiguration": map[string]any{"enabled": true, "binaryLogEnabled": true,
				"transactionalLogStorageState": state}}}
		if master != "" {
			m["instanceType"], m["masterInstanceName"] = "READ_REPLICA_INSTANCE", master
		}
		return m
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls[r.Method+" "+r.URL.Path] = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/disk"):
			_ = json.NewEncoder(w).Encode(inst("disk", "DISK", ""))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/moving"):
			_ = json.NewEncoder(w).Encode(inst("moving", "SWITCHING_TO_CLOUD_STORAGE", ""))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/rep"):
			_ = json.NewEncoder(w).Encode(inst("rep", "DISK", "proj:disk"))
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{}`)
		default:
			_, _ = io.WriteString(w, `{"kind":"sql#operation","name":"op","status":"DONE"}`)
		}
	}))
	defer ts.Close()
	p := cloudSQLInstancesProvider{endpoint: strings.TrimPrefix(ts.URL, "http://"), versions: []string{"MYSQL_8_4"}}
	ctx := context.Background()
	page := func(name string) (string, bool) {
		d, err := p.allOf(ctx, "proj", []string{name})
		if err != nil {
			t.Fatal(err)
		}
		state, offered := "", false
		for _, pr := range d.Summary {
			if pr.Label == "Transaction log storage" {
				state = pr.Value
			}
		}
		for _, a := range d.Actions {
			offered = offered || a.ID == "switch-log-storage"
		}
		return state, offered
	}
	if state, offered := page("disk"); state != "DISK" || !offered {
		t.Errorf("an instance on DISK: storage %q, switch offered %v", state, offered)
	}
	if state, offered := page("moving"); state != "SWITCHING_TO_CLOUD_STORAGE" || offered {
		t.Errorf("an instance switching: storage %q, switch offered %v", state, offered)
	}
	if _, offered := page("rep"); offered {
		t.Error("a replica offers the switch")
	}
	if err := p.ActAt(ctx, "proj", []string{"disk"}, "switch-log-storage", nil); err != nil {
		t.Fatal(err)
	}
	if b := calls["PATCH /v1/projects/proj/instances/disk"]; strings.TrimSpace(b) != `{"switchTransactionLogsToCloudStorageEnabled":true}` {
		t.Errorf("the switch's request: %s", b)
	}
}

// TestCloudSQLConsoleUpgradeEdition (#2550): an Enterprise instance's page
// offers Edit's Upgrade to Enterprise Plus, confirmed by the instance ID
// typed back, which sends instances.patch with settings.edition
// ENTERPRISE_PLUS, the machine type and data cache, as gcloud sql instances
// patch --edition=enterprise-plus does; an Enterprise Plus instance (by
// its version's default) and a replica do not offer it.
func TestCloudSQLConsoleUpgradeEdition(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]string{}
	inst := func(name, version, edition, master string) map[string]any {
		m := map[string]any{"name": name, "state": "RUNNABLE", "databaseVersion": version, "instanceType": "CLOUD_SQL_INSTANCE",
			"settings": map[string]any{"tier": "db-custom-1-3840", "edition": edition}}
		if master != "" {
			m["instanceType"], m["masterInstanceName"] = "READ_REPLICA_INSTANCE", master
		}
		return m
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls[r.Method+" "+r.URL.Path] = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/ent"):
			_ = json.NewEncoder(w).Encode(inst("ent", "MYSQL_8_0", "ENTERPRISE", ""))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/plus"):
			_ = json.NewEncoder(w).Encode(inst("plus", "MYSQL_8_4", "", ""))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/rep"):
			_ = json.NewEncoder(w).Encode(inst("rep", "MYSQL_8_0", "ENTERPRISE", "proj:ent"))
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{}`)
		default:
			_, _ = io.WriteString(w, `{"kind":"sql#operation","name":"op","status":"DONE"}`)
		}
	}))
	defer ts.Close()
	p := cloudSQLInstancesProvider{endpoint: strings.TrimPrefix(ts.URL, "http://"), versions: []string{"MYSQL_8_0", "MYSQL_8_4"}}
	ctx := context.Background()
	offered := func(name string) bool {
		d, err := p.allOf(ctx, "proj", []string{name})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range d.Actions {
			if a.ID == "upgrade-edition" {
				if !a.Destructive || a.Label != "Upgrade edition" || len(a.Fields) != 2 || a.Fields[0].Name != "tier" {
					t.Errorf("the upgrade action: %+v", a)
				}
				return true
			}
		}
		return false
	}
	if !offered("ent") {
		t.Error("an Enterprise instance does not offer Upgrade edition")
	}
	if offered("plus") {
		t.Error("an Enterprise Plus instance offers Upgrade edition")
	}
	if offered("rep") {
		t.Error("a replica offers Upgrade edition")
	}
	if err := p.ActAt(ctx, "proj", []string{"ent"}, "upgrade-edition", map[string]string{"tier": "db-perf-optimized-N-4", "dataCache": "false"}); err != nil {
		t.Fatal(err)
	}
	want := `{"settings":{"dataCacheConfig":{"dataCacheEnabled":false},"edition":"ENTERPRISE_PLUS","tier":"db-perf-optimized-N-4"}}`
	if b := calls["PATCH /v1/projects/proj/instances/ent"]; strings.TrimSpace(b) != want {
		t.Errorf("the upgrade's request: %s, want %s", b, want)
	}
}
