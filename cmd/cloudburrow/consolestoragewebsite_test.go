package main

import (
	"context"
	"testing"
)

// TestConsoleStorageRequesterPaysAndWebsite1868: the Buckets list's
// Requester pays column, whose On or Off is the link to Turn on or Turn
// off, and the bucket overflow menu's Edit website configuration, both
// buckets.patch read back through the official client; the Configuration
// tab shows both, Requester pays with its link.
func TestConsoleStorageRequesterPaysAndWebsite1868(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, c := newObjectOpsProvider(t)
	if _, err := p.Create(ctx, "p", map[string]string{"name": "rp1868"}); err != nil {
		t.Fatal(err)
	}
	row := func() (string, map[string]string) {
		t.Helper()
		l, err := p.List(ctx, "p")
		if err != nil {
			t.Fatal(err)
		}
		hasColumn := false
		for _, col := range l.Columns {
			hasColumn = hasColumn || col == bucketRequesterPaysColumn
		}
		if !hasColumn {
			t.Fatalf("the Buckets list has no %s column: %v", bucketRequesterPaysColumn, l.Columns)
		}
		for _, it := range l.Items {
			if it.Name != "rp1868" {
				continue
			}
			ids := map[string]string{}
			for _, a := range it.Actions {
				ids[a.ID] = a.Label + "|" + a.Column
				if a.ID == "requesterpays" || a.ID == "editwebsite" {
					ids[a.ID+".gen"] = a.Fields[0].Default
				}
				if a.ID == "requesterpays" {
					ids["requesterpays.value"] = a.Fields[1].Default
				}
			}
			return it.Fields[bucketRequesterPaysColumn], ids
		}
		t.Fatal("the bucket is not listed")
		return "", nil
	}

	value, ids := row()
	if value != "Off" || ids["requesterpays"] != "Turn on|"+bucketRequesterPaysColumn {
		t.Fatalf("a new bucket's Requester pays = %q, its link %q; want Off and Turn on in the column", value, ids["requesterpays"])
	}
	if ids["editwebsite"] != "Edit website configuration|" {
		t.Fatalf("the row menu's website item = %q", ids["editwebsite"])
	}
	if err := p.ActAt(ctx, "p", []string{"rp1868"}, "requesterpays", map[string]string{
		"metageneration": ids["requesterpays.gen"], "requesterPays": ids["requesterpays.value"]}); err != nil {
		t.Fatalf("Turn on: %v", err)
	}
	if a, err := c.Bucket("rp1868").Attrs(ctx); err != nil || !a.RequesterPays {
		t.Fatalf("after Turn on the bucket reads requester pays %v (%v)", a != nil && a.RequesterPays, err)
	}
	value, ids = row()
	if value != "On" || ids["requesterpays"] != "Turn off|"+bucketRequesterPaysColumn || ids["requesterpays.value"] != "false" {
		t.Fatalf("after Turn on the column = %q, its link %q (%q)", value, ids["requesterpays"], ids["requesterpays.value"])
	}

	if err := p.ActAt(ctx, "p", []string{"rp1868"}, "editwebsite", map[string]string{
		"metageneration": ids["editwebsite.gen"], "mainPageSuffix": "index.html", "notFoundPage": "404.html"}); err != nil {
		t.Fatalf("Edit website configuration: %v", err)
	}
	a, err := c.Bucket("rp1868").Attrs(ctx)
	if err != nil || a.Website == nil || a.Website.MainPageSuffix != "index.html" || a.Website.NotFoundPage != "404.html" {
		t.Fatalf("after Save the website reads %+v (%v)", a.Website, err)
	}

	// The Configuration tab: both values, Requester pays with its link,
	// which the page offers as a Linked action; Edit website configuration
	// at the top of the tab.
	d, err := p.Detail(ctx, "p", []string{"rp1868"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := sectionNamed(d, "configuration")
	if cfg == nil {
		t.Fatal("no Configuration tab")
	}
	props := map[string]string{}
	link := ""
	for _, g := range cfg.Groups {
		for _, pr := range g.Properties {
			props[pr.Label] = pr.Value
			if pr.Label == "Requester pays" {
				link = pr.Action + "|" + pr.ActionText
			}
		}
	}
	if props["Requester pays"] != "On" || link != "requesterpays|Turn off" ||
		props["Index (main) page suffix"] != "index.html" || props["Error (404 not found) page"] != "404.html" {
		t.Errorf("the Configuration tab reads %v, the link %q", props, link)
	}
	onTab := false
	for _, x := range cfg.Actions {
		onTab = onTab || x.ID == "editwebsite"
	}
	linked := false
	for _, x := range d.Actions {
		linked = linked || (x.ID == "requesterpays" && x.Linked)
	}
	if !onTab || !linked {
		t.Errorf("Edit website configuration on the tab %v, Requester pays linked on the page %v", onTab, linked)
	}

	// Both cleared: no website configuration; Turn off.
	gen := actionByID(t, p.DetailActions(ctx, "p", []string{"rp1868"}), "editwebsite").Fields[0].Default
	if err := p.ActAt(ctx, "p", []string{"rp1868"}, "editwebsite", map[string]string{
		"metageneration": gen, "mainPageSuffix": "", "notFoundPage": " "}); err != nil {
		t.Fatalf("clear the website: %v", err)
	}
	off := actionByID(t, p.DetailActions(ctx, "p", []string{"rp1868"}), "requesterpays")
	if err := p.ActAt(ctx, "p", []string{"rp1868"}, "requesterpays", map[string]string{
		"metageneration": off.Fields[0].Default, "requesterPays": off.Fields[1].Default}); err != nil {
		t.Fatalf("Turn off: %v", err)
	}
	if a, err := c.Bucket("rp1868").Attrs(ctx); err != nil || a.RequesterPays ||
		(a.Website != nil && (a.Website.MainPageSuffix != "" || a.Website.NotFoundPage != "")) {
		t.Fatalf("after clearing the bucket reads requester pays %v, website %+v (%v)", a.RequesterPays, a.Website, err)
	}
	// A stale metageneration is refused, not overwritten.
	if err := p.ActAt(ctx, "p", []string{"rp1868"}, "requesterpays", map[string]string{
		"metageneration": ids["requesterpays.gen"], "requesterPays": "true"}); err == nil {
		t.Error("Turn on with a stale metageneration was accepted")
	}
	if err := p.ActAt(ctx, "p", []string{"rp1868"}, "requesterpays", map[string]string{"requesterPays": "maybe"}); err == nil {
		t.Error("requesterPays=maybe was accepted")
	}
}
