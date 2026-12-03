package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
	"github.com/cloudburrow/cloudburrow/internal/service/gkehub"
)

// TestConsoleGKEFeatureManager2357 (#2357 round 5): Feature Manager lists
// Service Directory, Disabled with Enable; Enable creates the fleet's
// feature, Edit labels patches it, its page lists the fleet's members
// with their state in the feature, a member opens its page, and Disable
// deletes it.
func TestConsoleGKEFeatureManager2357(t *testing.T) {
	ctx := context.Background()
	members := []gke.FleetMember{{Membership: "projects/fm-2357/locations/us-central1/memberships/c1", FleetProject: "fm-2357", Region: "us-central1",
		Cluster: "projects/fm-2357/locations/us-central1-a/clusters/c1", Running: true, Created: "2026-12-02T00:00:00Z"}}
	hub, err := gkehub.New(gkehub.Options{Members: func() []gke.FleetMember { return members }})
	if err != nil {
		t.Fatal(err)
	}
	p := gkeFeaturesProvider{svc: &gkeService{hub: hub}}
	const project = "fm-2357"
	l, err := p.List(ctx, project)
	if err != nil || len(l.Items) != 1 {
		t.Fatalf("list = %+v %v", l, err)
	}
	row := l.Items[0]
	if row.Name != "Service Directory" || row.Fields["Status"] != "Disabled" || row.Fields["Members"] != "1" || len(row.Actions) != 1 || row.Actions[0].ID != "enable" {
		t.Fatalf("row = %+v", row)
	}
	if err := p.ActAt(ctx, project, []string{"servicedirectory"}, "enable", nil); err != nil {
		t.Fatal(err)
	}
	if !hub.Enabled(gkehub.ServiceDirectory)[fleetNumber(project)] {
		t.Fatal("Enable did not enable the feature")
	}
	if err := p.ActAt(ctx, project, []string{"servicedirectory"}, "enable", nil); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a second Enable: %v", err)
	}
	if err := p.ActAt(ctx, project, []string{"servicedirectory"}, "labels", map[string]string{"labels": `{"team":"a"}`}); err != nil {
		t.Fatal(err)
	}
	l, _ = p.List(ctx, project)
	if row := l.Items[0]; row.Fields["Status"] != "Enabled" || row.Fields["Labels"] != "team: a" || vpcActionIDs(row.Actions) != "labels,disable" {
		t.Errorf("enabled row = %+v", row)
	}
	hub.SetMemberStates(fleetNumber(project), gkehub.ServiceDirectory, map[string]gkehub.MemberState{
		"projects/" + fleetNumber(project) + "/locations/us-central1/memberships/c1": {Code: "WARNING", Description: "web/other: not named default"}})
	d, err := p.Detail(ctx, project, []string{"servicedirectory"})
	if err != nil || d.Unavailable != "" {
		t.Fatalf("detail = %+v %v", d, err)
	}
	ms := d.Sections[0].Listing.Items
	if len(ms) != 1 || ms[0].Name != "c1" || ms[0].Fields["Feature state"] != "WARNING" || ms[0].Fields["Cluster"] != "projects/fm-2357/locations/us-central1-a/clusters/c1" ||
		!strings.Contains(ms[0].Fields["Details"], "not named default") {
		t.Errorf("members = %+v", ms)
	}
	m, err := p.Detail(ctx, project, ms[0].Opens)
	if err != nil || m.Unavailable != "" || m.Title != "c1" {
		t.Errorf("member page = %+v %v", m, err)
	}
	// No property is blank (console parity §4.4).
	for _, page := range []console.Detail{d, m} {
		for _, sec := range page.Sections {
			for _, g := range sec.Groups {
				for _, pr := range g.Properties {
					if strings.TrimSpace(pr.Value) == "" || strings.Contains(pr.Value, "<nil>") {
						t.Errorf("%s's %s is %q", page.Title, pr.Label, pr.Value)
					}
				}
			}
		}
	}
	if got := vpcActionIDs(p.DetailActions(ctx, project, []string{"servicedirectory"})); got != "labels,disable" {
		t.Errorf("page actions = %s", got)
	}
	if err := p.ActAt(ctx, project, []string{"servicedirectory"}, "disable", nil); err != nil {
		t.Fatal(err)
	}
	if hub.Enabled(gkehub.ServiceDirectory)[fleetNumber(project)] {
		t.Error("Disable left the feature")
	}
	// Without the Kubernetes Engine API.
	if _, err := (gkeFeaturesProvider{}).List(ctx, project); err == nil {
		t.Error("a list without the API")
	}
}
