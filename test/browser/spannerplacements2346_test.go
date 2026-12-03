//go:build browser

package browser

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"github.com/chromedp/chromedp"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// TestSpannerInstancePartitionsPlacementRows2346 (#2346), in the emulators
// shard: "You can view the number of placement rows that have been placed
// in each of your instance partitions on the Instance partitions page of the
// Google Cloud console" (Geo-partitioning, Limitations, re-read
// 2026-12-02). An Enterprise Plus instance with two partitions, a database
// with a placement in each and a placement table, written through the
// official Go client: two rows in europeplacement, one in westplacement and
// one in default. The instance page's Instance partitions tab shows each
// partition's Placement rows (2 and 1; the default placement's row is in
// no listed partition), as the console API does, and meets the WCAG audit.
func TestSpannerInstancePartitionsPlacementRows2346(t *testing.T) {
	f := newSpannerExplorerFixtureEdition(t, "browser-prow", instancepb.Instance_ENTERPRISE_PLUS)
	ctx := context.Background()
	instName := "projects/" + f.project + "/instances/" + f.inst
	for _, p := range []struct{ id, config string }{{"europe-partition", "eur3"}, {"west-partition", "emulator-config"}} {
		op, err := f.ia.CreateInstancePartition(ctx, &instancepb.CreateInstancePartitionRequest{Parent: instName, InstancePartitionId: p.id,
			InstancePartition: &instancepb.InstancePartition{Name: instName + "/instancePartitions/" + p.id,
				Config: "projects/" + f.project + "/instanceConfigs/" + p.config, DisplayName: p.id,
				ComputeCapacity: &instancepb.InstancePartition_NodeCount{NodeCount: 1}}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("CreateInstancePartition %s: %v", p.id, err)
		}
	}
	name := f.create(t, "placerows", databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL, []string{
		`CREATE PLACEMENT europeplacement OPTIONS (instance_partition="europe-partition")`,
		`CREATE PLACEMENT westplacement OPTIONS (instance_partition="west-partition")`,
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (SingerId)",
	})
	dc, err := localclient.Spanner(ctx, name, f.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	var ms []*spanner.Mutation
	for i, loc := range []string{"europeplacement", "europeplacement", "westplacement", "default"} {
		ms = append(ms, spanner.Insert("Singers", []string{"SingerId", "Location"}, []any{int64(i + 1), loc}))
	}
	if _, err := dc.Apply(ctx, ms); err != nil {
		t.Fatalf("writing the placement rows: %v", err)
	}

	parts := readDataPage(t, "spanner", f.project, f.inst).rows("partitions")
	if parts["europe-partition"]["Placement rows"] != "2" || parts["west-partition"]["Placement rows"] != "1" {
		t.Errorf("the console API's partitions = %v; want Placement rows 2 and 1", parts)
	}

	q := "?project=" + f.project
	p := open(t)
	p.navigate("/spanner" + q)
	p.clickText("#view tbody a", f.inst)
	p.waitFor(`document.querySelector("#tab-partitions") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-partitions`)))
	const shown = `[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("europe-partition"))`
	p.waitFor(shown)
	var headers []string
	p.eval(`[...document.querySelectorAll("#view thead th")].map((h) => h.textContent.trim())`, &headers)
	col := -1
	for i, h := range headers {
		if h == "Placement rows" {
			col = i
		}
	}
	if col < 0 {
		t.Fatalf("the Instance partitions tab's columns are %q; want Placement rows among them", headers)
	}
	var rows [][]string
	p.eval(`[...document.querySelectorAll("#view tbody tr")].map((r) => [...r.querySelectorAll("th, td")].map((c) => c.textContent.trim()))`, &rows)
	got := map[string]string{}
	for _, r := range rows {
		if col < len(r) {
			for _, c := range r {
				if strings.HasSuffix(c, "-partition") {
					got[c] = r[col]
				}
			}
		}
	}
	if got["europe-partition"] != "2" || got["west-partition"] != "1" {
		t.Errorf("the Instance partitions tab shows Placement rows %v; want europe-partition 2, west-partition 1 (rows %q)", got, rows)
	}

	auditScreens(t, []a11yPage{
		{"the Instance partitions tab with placement rows", "/spanner/" + f.inst + q, settled,
			`document.querySelector("#tab-partitions").click()`},
	})
}
