package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// TestConsoleNetworkAttachments2257 (#2257 round 6): Private Service
// Connect's Network attachments tab creates an attachment on a regular
// subnet with Accept connections for selected projects, lists it, and its
// page shows the lists; Database Migration Service's Create configuration
// with Connectivity method PSC interfaces offers the project's attachments
// and connects to the chosen one, whose page then lists the tenant
// project's connection and address; Edit changes the lists; the
// attachment cannot be deleted until the configuration is.
func TestConsoleNetworkAttachments2257(t *testing.T) {
	ctx := context.Background()
	screen := computeVMConsoleFixture(t)
	const project = "na-console"
	atts := computeNetworkAttachmentsProvider{screen}
	if _, err := screen.call("POST", project, "regions/us-central1/subnetworks", nil, map[string]any{"name": "dms-att", "network": "global/networks/default",
		"ipCidrRange": "10.0.42.0/28"}); err != nil {
		t.Fatal(err)
	}
	if got := vpcFieldNames(atts.CreateFormFor(ctx, project)); got != "name,description,subnetwork,connectionPreference,accepted,rejected" {
		t.Fatalf("Create network attachment fields = %s", got)
	}
	subs := atts.regularSubnets(project)
	if !strings.Contains(strings.Join(subs, ","), "default/us-central1/dms-att") {
		t.Fatalf("subnetworks = %v", subs)
	}
	if _, err := atts.Create(ctx, project, map[string]string{"name": "dms", "subnetwork": "default/us-central1/dms-att",
		"connectionPreference": "ACCEPT_MANUAL", "accepted": "other-project"}); err != nil {
		t.Fatal(err)
	}
	l, err := atts.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	r := vpcRow(l, "dms")
	if r == nil || r.Fields["Region"] != "us-central1" || r.Fields["Network"] != "default" || r.Fields["Subnetwork"] != "dms-att" ||
		r.Fields["Connection preference"] != "Accept connections for selected projects" || r.Fields["Connected projects"] != "0" {
		t.Fatalf("attachment row = %+v", r)
	}

	// Database Migration Service connects a private connectivity
	// configuration through it.
	api, err := datamigration.NewServer("", datamigration.Options{Backend: &unreachableDMSBackend{}, CloudSQL: true,
		NetworkAttachment: func(link, producer, key string) (string, error) {
			c, err := screen.api().ConnectNetworkAttachment(link, producer, key, true, 1)
			return c.IP, err
		},
		ReleaseNetworkAttachment: func(link, key string) { _ = screen.api().DisconnectNetworkAttachment(link, key) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	svc := &dataMigrationService{api: api, compute: func() *compute.Server { return screen.api() }}
	private := dmsPrivateProvider{svc: svc}
	link := "projects/" + project + "/regions/us-central1/networkAttachments/dms"
	var attField []string
	for _, f := range private.CreateFormFor(ctx, project) {
		if f.Name == "networkAttachment" {
			attField = f.Options
		}
	}
	if strings.Join(attField, ",") != link {
		t.Fatalf("Network attachment options = %v", attField)
	}
	if _, err := private.Create(ctx, project, map[string]string{"id": "psc-cfg", "region": "us-central1", "method": "psc"}); err == nil {
		t.Error("PSC interfaces without a network attachment")
	}
	name, err := private.Create(ctx, project, map[string]string{"id": "psc-cfg", "displayName": "PSC", "region": "us-central1", "method": "psc", "networkAttachment": link})
	if err != nil {
		t.Fatal(err)
	}
	pl, err := private.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	var row *map[string]string
	for i := range pl.Items {
		if pl.Items[i].Name == name {
			row = &pl.Items[i].Fields
		}
	}
	if row == nil || (*row)["Connectivity method"] != "PSC interfaces" || (*row)["VPC network"] != "projects/"+project+"/global/networks/default" ||
		(*row)["IP range"] != link {
		t.Fatalf("private connectivity row = %v", row)
	}
	d, err := atts.Detail(ctx, project, []string{"us-central1", "dms"})
	if err != nil || d.Unavailable != "" || len(d.Sections) != 2 || d.Sections[1].Listing.Total != 1 {
		t.Fatalf("attachment page = %+v %v", d, err)
	}
	conn := d.Sections[1].Listing.Items[0]
	if conn.Fields["Project"] != datamigration.TenantProject(project) || conn.Fields["Status"] != "Accepted" || conn.Fields["IP address"] != "10.0.42.2" {
		t.Errorf("connection = %+v", conn.Fields)
	}
	accepted := ""
	for _, p := range d.Sections[0].Groups[0].Properties {
		if p.Label == "Accepted projects" {
			accepted = p.Value
		}
	}
	if accepted != "other-project, "+datamigration.TenantProject(project) {
		t.Errorf("accepted projects = %q", accepted)
	}
	if err := atts.Edit(ctx, project, []string{"us-central1", "dms"}, map[string]string{"accepted": "other-project," + datamigration.TenantProject(project),
		"rejected": "bad-project", "subnetwork": "dms-att"}); err != nil {
		t.Fatal(err)
	}
	if err := atts.ActAt(ctx, project, []string{"us-central1", "dms"}, "delete", nil); err == nil {
		t.Error("deleted an attachment with a connection")
	}
	if err := private.Delete(ctx, project, name); err != nil {
		t.Fatal(err)
	}
	if err := atts.ActAt(ctx, project, []string{"us-central1", "dms"}, "delete", nil); err != nil {
		t.Errorf("delete after the configuration went: %v", err)
	}
}
