package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

func msAction(as []console.Action, id string) *console.Action {
	for i := range as {
		if as[i].ID == id {
			return &as[i]
		}
	}
	return nil
}

func msTabProps(d console.Detail, id string) map[string]console.Property {
	out := map[string]console.Property{}
	if s := sectionByID(d, id); s != nil {
		for _, g := range s.Groups {
			for _, p := range g.Properties {
				out[p.Label] = p
			}
		}
	}
	return out
}

// TestMemorystoreSelfServiceMaintenance2447: Google's Self-service
// maintenance on the Redis instance and Redis Cluster pages. With a newer
// version, the Maintenance card says Update available and View and apply
// opens the Self-service maintenance dialog, its Choose maintenance version
// listing the newer versions, newest first chosen, applied with Apply; with
// none, No updates are available and the dialog holds the running version.
// On a created instance (its Overview tab's Maintenance section, #2452) and
// cluster (its Maintenance tab), the page shows the running
// version, View and apply's Apply of it gets Memorystore's refusal, and
// the cluster's Simulate maintenance event runs.
func TestMemorystoreSelfServiceMaintenance2447(t *testing.T) {
	props := memorystoreSelfServiceProps("20261101_00_00", []string{"20261201_00_00", "20261115_00_00"})
	if len(props) != 2 || props[0].Label != "Maintenance version" || props[0].Value != "20261101_00_00" ||
		props[1].Label != "Self-service maintenance" || props[1].Value != "Update available" ||
		props[1].Action != memorystoreSelfServiceID || props[1].ActionText != "View and apply" {
		t.Errorf("props with an update = %+v", props)
	}
	a := memorystoreSelfServiceAction("cluster", "20261101_00_00", []string{"20261115_00_00", "20261201_00_00"})
	if a == nil || a.Title != "Self-service maintenance" || a.Submit != "Apply" || !a.Linked || len(a.Fields) != 1 ||
		a.Fields[0].Label != "Choose maintenance version" || a.Fields[0].Type != "select" || a.Fields[0].Default != "20261201_00_00" ||
		strings.Join(a.Fields[0].Options, ",") != "20261115_00_00,20261201_00_00" {
		t.Errorf("dialog with an update = %+v", a)
	}
	if p := memorystoreSelfServiceProps("20261201_00_00", nil); len(p) != 2 || p[1].Value != "No updates are available" {
		t.Errorf("props without an update = %+v", p)
	}
	if a := memorystoreSelfServiceAction("instance", "20261201_00_00", nil); a == nil || strings.Join(a.Fields[0].Options, ",") != "20261201_00_00" ||
		!strings.Contains(a.Fields[0].Help, "No updates are available") {
		t.Errorf("dialog without an update = %+v", a)
	}
	if memorystoreSelfServiceProps("", nil) != nil || memorystoreSelfServiceAction("instance", "", nil) != nil {
		t.Error("a resource with no maintenance version has self-service maintenance")
	}

	ctx := context.Background()
	srv := redisadmin.NewServer(redisadmin.Instance{Project: "p", Host: "127.0.0.1", Port: 9018, Created: time.Unix(100, 0)}, valkeyNoBackend{})
	srv.EnableCreate(ctx, redisFakeProv{}, func(string, string, string) redisadmin.DataPlane { return redisFakePlane{} }, nil, nil)
	cnodes := &fakeValkeyNodes{running: map[string]string{}, next: 100}
	srv.EnableClusters(ctx, cnodes, func(addr, _, _ string) redisadmin.ClusterNode { return fakeValkeyNode{cnodes, addr} }, nil)
	ip := memorystoreProvider{api: func() *redisadmin.Server { return srv }}
	cp := redisClusterProvider{svc: &memorystoreAdminService{api: srv}}
	if _, err := ip.Create(ctx, "p", map[string]string{"id": "ssm", "region": redisadmin.Region, "tier": "BASIC", "memorySizeGb": "1",
		"redisVersion": redisadmin.DefaultRedisVersion, "authorizedNetwork": "default"}); err != nil {
		t.Fatalf("Create instance: %v", err)
	}
	if _, err := cp.Create(ctx, "p", map[string]string{"id": "ssm-cl", "region": redisadmin.Region, "shardCount": "1",
		"nodeType": "REDIS_SHARED_CORE_NANO"}); err != nil {
		t.Fatalf("Create cluster: %v", err)
	}
	type page interface {
		DetailActions(context.Context, string, []string) []console.Action
		ActAt(context.Context, string, []string, string, map[string]string) error
		Detail(context.Context, string, []string) (console.Detail, error)
	}
	for _, tc := range []struct {
		p       page
		id      string
		cluster bool
	}{{ip, "ssm", false}, {cp, "ssm-cl", true}} {
		path := []string{tc.id}
		d, err := tc.p.Detail(ctx, "p", path)
		if err != nil || d.Unavailable != "" {
			t.Fatalf("%s: Detail = %+v, %v", tc.id, d, err)
		}
		// The instance's in the Overview tab's Maintenance section, as
		// Google's is (#2452); the cluster's on its Maintenance tab.
		tab := "overview"
		if tc.cluster {
			tab = "maintenance"
		} else if sectionByID(d, "maintenance") != nil {
			t.Errorf("%s: the instance has a Maintenance tab; Google's shows maintenance in the Overview tab", tc.id)
		}
		m := msTabProps(d, tab)
		mv := m["Maintenance version"].Value
		if len(mv) != len("20261201_00_00") || m["Self-service maintenance"].Value != "No updates are available" ||
			m["Self-service maintenance"].Action != memorystoreSelfServiceID {
			t.Errorf("%s: %s tab = %+v", tc.id, tab, m)
		}
		acts := tc.p.DetailActions(ctx, "p", path)
		a := msAction(acts, memorystoreSelfServiceID)
		if a == nil || a.Fields[0].Default != mv {
			t.Fatalf("%s: View and apply = %+v", tc.id, a)
		}
		err = tc.p.ActAt(ctx, "p", path, memorystoreSelfServiceID, map[string]string{"maintenanceVersion": mv})
		if err == nil || !strings.Contains(err.Error(), "newer version") {
			t.Errorf("%s: Apply of the running version = %v, want Memorystore's refusal", tc.id, err)
		}
		if err := tc.p.ActAt(ctx, "p", path, memorystoreSelfServiceID, map[string]string{"maintenanceVersion": " "}); err == nil {
			t.Errorf("%s: Apply with no version was accepted", tc.id)
		}
		if has := msAction(acts, memorystoreSimulateID) != nil; has != tc.cluster {
			t.Errorf("%s: Simulate maintenance event offered = %v", tc.id, has)
		}
		if tc.cluster {
			if err := tc.p.ActAt(ctx, "p", path, memorystoreSimulateID, nil); err != nil {
				t.Errorf("Simulate maintenance event: %v", err)
			}
		}
	}
}
