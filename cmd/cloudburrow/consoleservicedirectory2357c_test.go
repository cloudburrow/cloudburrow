package main

import (
	"context"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
)

// TestConsoleServiceDirectoryGKE2357 (#2357 round 5): what Service
// Directory for GKE registered is listed with its actions drawn disabled,
// saying to change the GKE Service instead.
func TestConsoleServiceDirectoryGKE2357(t *testing.T) {
	ctx := context.Background()
	screen := computeConsoleFixture(t)
	const project = "sdgke-2357"
	svp := serviceDirectoryServicesProvider{sdScreen{screen}}
	sd := svp.sd()
	ns := "projects/" + project + "/locations/us-east1/namespaces/web"
	if _, err := sd.SyncGKE("projects/"+project+"/locations/us-east1/memberships/c1", []servicedirectory.GKERegistration{{Namespace: ns, Service: "front",
		Endpoints: []servicedirectory.Endpoint{{Name: "c1-12345", Address: "10.96.0.10", Port: 80}}}}); err != nil {
		t.Fatal(err)
	}
	l, err := svp.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	row := vpcRow(l, "front")
	if row == nil || len(row.Actions) != 1 || row.Actions[0].Unavailable != sdGKENote {
		t.Fatalf("the front row: %+v", row)
	}
	unavailable := func(what string, as []console.Action) {
		t.Helper()
		if len(as) == 0 {
			t.Errorf("%s has no actions", what)
		}
		for _, a := range as {
			if a.Unavailable != sdGKENote {
				t.Errorf("%s's %s is offered: %+v", what, a.ID, a)
			}
		}
	}
	unavailable("the service", svp.DetailActions(ctx, project, []string{"us-east1", "web", "front"}))
	unavailable("the endpoint", svp.DetailActions(ctx, project, []string{"us-east1", "web", "front", "c1-12345"}))
	d, err := svp.Detail(ctx, project, []string{"us-east1", "web", "front"})
	if err != nil {
		t.Fatal(err)
	}
	unavailable("Add endpoint", d.Sections[0].Actions)
	unavailable("the endpoint row", d.Sections[0].Listing.Items[0].Actions)
}
