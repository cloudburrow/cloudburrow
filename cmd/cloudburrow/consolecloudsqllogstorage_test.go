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
