package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/dlp"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestConsoleDLPTemplates (#2571): Sensitive Data Protection's Inspect and
// De-identify template tabs. Create template makes an inspection template
// of the infoTypes chosen (ListInfoTypes' list) and a de-identification
// template that masks them; both list and open with their configuration;
// Test finds the sample's email address with the first and masks it with
// the second; Edit replaces the configuration from JSON; Delete removes
// them; a template of another project is refused.
func TestConsoleDLPTemplates(t *testing.T) {
	ctx := context.Background()
	srv := dlp.NewServer(store.NewMemory())
	in := dlpTemplatesProvider{srv: srv, kind: dlpInspect}
	de := dlpTemplatesProvider{srv: srv, kind: dlpDeidentify}
	if in.ID() != "dlp-inspect-templates" || de.ID() != "dlp-deidentify-templates" {
		t.Fatalf("IDs %s %s", in.ID(), de.ID())
	}

	title, fields := in.CreateForm()
	var types []string
	for _, f := range fields {
		if f.Name == "infoTypes" {
			types = f.Options
		}
	}
	if title != "Create inspection template" || !slices.Contains(types, "EMAIL_ADDRESS") || slices.Contains(types, "PERSON_NAME") {
		t.Fatalf("Create inspection template: %q, infoTypes %v", title, types)
	}
	iname, err := in.Create(ctx, "dp", map[string]string{"templateId": "emails", "displayName": "Emails", "location": "global",
		"mode": "simple", "infoTypes": "EMAIL_ADDRESS", "minLikelihood": "LIKELY", "maxFindings": "10"})
	if err != nil || iname != "projects/dp/locations/global/inspectTemplates/emails" {
		t.Fatalf("Create: %q, %v", iname, err)
	}
	if _, err := in.Create(ctx, "dp", map[string]string{"templateId": "bad", "mode": "simple", "infoTypes": "NOPE"}); err == nil {
		t.Fatal("an unknown infoType was taken")
	}
	dname, err := de.Create(ctx, "dp", map[string]string{"templateId": "mask", "location": "global", "mode": "simple",
		"infoTypes": "EMAIL_ADDRESS", "transform": "mask", "maskingCharacter": "#"})
	if err != nil {
		t.Fatal(err)
	}

	listing, err := in.List(ctx, "dp")
	if err != nil || len(listing.Items) != 1 || listing.Items[0].Fields["Display name"] != "Emails" || listing.Items[0].Fields["Location"] != "global" {
		t.Fatalf("List: %+v, %v", listing, err)
	}
	d, err := in.Detail(ctx, "dp", []string{iname})
	if err != nil || d.Unavailable != "" || !strings.Contains(workflowsSection(d, "configuration").Text, `"minLikelihood": "LIKELY"`) {
		t.Fatalf("Detail: %+v, %v", d, err)
	}
	if d, _ := in.Detail(ctx, "other", []string{iname}); d.Unavailable == "" {
		t.Fatal("another project's page opened the template")
	}

	found, err := in.ActAtResult(ctx, "dp", []string{iname}, actDLPTest, map[string]string{"sample": "mail jo@example.com now"})
	if err != nil || found == nil || len(found.Items) != 1 || found.Items[0].Name != "EMAIL_ADDRESS" || found.Items[0].Fields["Quote"] != "jo@example.com" {
		t.Fatalf("Test inspection: %+v, %v", found, err)
	}
	masked, err := de.ActAtResult(ctx, "dp", []string{dname}, actDLPTest, map[string]string{"sample": "mail jo@example.com now", "inspectTemplate": iname})
	if err != nil || masked.Items[0].Fields["De-identified text"] != "mail ############## now" {
		t.Fatalf("Test de-identification: %+v, %v", masked, err)
	}

	cfg := `{"infoTypeTransformations": {"transformations": [{"primitiveTransformation": {"replaceWithInfoTypeConfig": {}}}]}}`
	if err := de.ActAt(ctx, "dp", []string{dname}, "edit", map[string]string{"displayName": "Replace", "mode": "json", "config": cfg}); err != nil {
		t.Fatal(err)
	}
	masked, err = de.ActAtResult(ctx, "dp", []string{dname}, actDLPTest, map[string]string{"sample": "mail jo@example.com now", "inspectTemplate": iname})
	if err != nil || masked.Items[0].Fields["De-identified text"] != "mail [EMAIL_ADDRESS] now" {
		t.Fatalf("Test after Edit: %+v, %v", masked, err)
	}
	for _, p := range []struct {
		p    dlpTemplatesProvider
		name string
	}{{in, iname}, {de, dname}} {
		if err := p.p.ActAt(ctx, "dp", []string{p.name}, "delete", nil); err != nil {
			t.Fatal(err)
		}
		if l, _ := p.p.List(ctx, "dp"); len(l.Items) != 0 {
			t.Fatalf("%s after Delete: %+v", p.p.ID(), l.Items)
		}
	}
}
