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

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// TestCloudSQLConsoleSelfServiceMaintenance2431 (#2431): the Overview's
// Maintenance card shows the maintenance version and the available ones;
// where one is available the version carries an Update link to Self-service
// maintenance, a Linked action whose Maintenance version select offers the
// available versions, the newest chosen, and which patches maintenanceVersion.
// An instance with none available, or a stopped one, has no Update.
func TestCloudSQLConsoleSelfServiceMaintenance2431(t *testing.T) {
	const old, cur = "POSTGRES_16_14.R20260708.00_00", "POSTGRES_16_15.R20260921.00_00"
	var mu sync.Mutex
	var patches []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		in := func(name, mv, policy string, avail ...string) map[string]any {
			return map[string]any{"name": name, "state": "RUNNABLE", "databaseVersion": "POSTGRES_16", "maintenanceVersion": mv,
				"availableMaintenanceVersions": avail, "replicaNames": []string{"old-replica"},
				"settings": map[string]any{"tier": "db-custom-1-3840", "activationPolicy": policy}}
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/old"):
			_ = json.NewEncoder(w).Encode(in("old", old, "ALWAYS", cur))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/stopped"):
			_ = json.NewEncoder(w).Encode(in("stopped", old, "NEVER", cur))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/new"):
			_ = json.NewEncoder(w).Encode(in("new", cur, "ALWAYS"))
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodPatch:
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			patches = append(patches, r.URL.Path+" "+string(b))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"kind":"sql#operation","name":"op","status":"DONE","operationType":"SELF_SERVICE_MAINTENANCE"}`)
		default:
			_, _ = io.WriteString(w, `{"kind":"sql#operation","name":"op","status":"DONE"}`)
		}
	}))
	defer ts.Close()
	p := cloudSQLInstancesProvider{endpoint: strings.TrimPrefix(ts.URL, "http://"), versions: []string{"POSTGRES_16"}}
	ctx := context.Background()
	card := func(name string) (map[string]console.Property, *console.Action) {
		d, err := p.Detail(ctx, "proj", []string{name})
		if err != nil {
			t.Fatal(err)
		}
		props := map[string]console.Property{}
		var act *console.Action
		for _, s := range d.Sections {
			if s.ID == "overview" {
				for _, g := range s.Groups {
					if g.Heading == "Maintenance" {
						for _, pr := range g.Properties {
							props[pr.Label] = pr
						}
					}
				}
			}
			for i := range s.Actions {
				if s.Actions[i].ID == selfServiceMaintenanceID {
					act = &s.Actions[i]
				}
			}
		}
		for i := range d.Actions {
			if d.Actions[i].ID == selfServiceMaintenanceID {
				act = &d.Actions[i]
			}
		}
		return props, act
	}

	props, act := card("old")
	if v := props["Maintenance version"]; v.Value != old || v.Action != selfServiceMaintenanceID || v.ActionText != "Update" {
		t.Errorf("Maintenance version on the Maintenance card: %+v", v)
	}
	if v := props["Available maintenance versions"]; v.Value != cur {
		t.Errorf("Available maintenance versions: %+v", v)
	}
	if act == nil {
		t.Fatal("the page offers no self-service maintenance")
	}
	if !act.Linked || act.Title != "Self-service maintenance" || act.Submit != "Update" || len(act.Fields) != 1 {
		t.Errorf("the action: %+v", act)
	} else if f := act.Fields[0]; f.Name != "maintenanceVersion" || f.Type != "select" || f.Default != cur ||
		len(f.Options) != 1 || f.Options[0] != cur || !strings.Contains(f.Help, "old-replica") {
		t.Errorf("its field: %+v", f)
	}

	for _, name := range []string{"new", "stopped"} {
		props, act := card(name)
		if v := props["Maintenance version"]; v.Value == "" || v.Action != "" {
			t.Errorf("%s: Maintenance version %+v", name, v)
		}
		if act != nil {
			t.Errorf("%s offers self-service maintenance", name)
		}
	}

	if err := p.ActAt(ctx, "proj", []string{"old"}, selfServiceMaintenanceID, map[string]string{"maintenanceVersion": cur}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, "proj", []string{"old"}, selfServiceMaintenanceID, map[string]string{}); err == nil {
		t.Error("an Update with no version was sent")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(patches) != 1 || !strings.Contains(patches[0], "/instances/old") || !strings.Contains(patches[0], `"maintenanceVersion":"`+cur+`"`) {
		t.Errorf("patches: %v", patches)
	}
}
