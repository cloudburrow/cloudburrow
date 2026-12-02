//go:build browser

package browser

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
)

// TestSpannerExplorerPostgreSQLRolesAndPlacements (#2343, #2346), in the
// emulators shard: an Enterprise Plus instance with the instance partition
// europe-partition, made through the official instance admin client, and a
// PostgreSQL database made through the official database admin client with
// Google's PostgreSQL statements: CREATE ROLE analyst and hr_manager, GRANT
// SELECT ON TABLE singers TO analyst, GRANT analyst TO hr_manager, CREATE
// PLACEMENT europeplacement WITH (instance_partition='europe-partition') and
// a table with a PLACEMENT KEY column. Google's emulator refused all of
// them in PostgreSQL; CloudBurrow's patched emulator keeps them. Spanner
// Studio's Explorer lists the roles with the system roles and the
// placements (the default placement and europeplacement), the database
// page's Database roles lists the roles, and the Studio with the table
// singers open meets the WCAG audit.
func TestSpannerExplorerPostgreSQLRolesAndPlacements(t *testing.T) {
	f := newSpannerExplorerFixtureEdition(t, "browser-pgrp", instancepb.Instance_ENTERPRISE_PLUS)
	ctx := context.Background()
	instName := "projects/" + f.project + "/instances/" + f.inst
	pop, err := f.ia.CreateInstancePartition(ctx, &instancepb.CreateInstancePartitionRequest{Parent: instName, InstancePartitionId: "europe-partition",
		InstancePartition: &instancepb.InstancePartition{Name: instName + "/instancePartitions/europe-partition",
			Config: "projects/" + f.project + "/instanceConfigs/emulator-config", DisplayName: "Europe",
			ComputeCapacity: &instancepb.InstancePartition_NodeCount{NodeCount: 1}}})
	if err == nil {
		_, err = pop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateInstancePartition: %v", err)
	}
	q := "?project=" + f.project
	f.create(t, "pgrolesplace", databasepb.DatabaseDialect_POSTGRESQL, []string{
		"CREATE PLACEMENT europeplacement WITH (instance_partition='europe-partition')",
		"CREATE TABLE singers (singerid bigint PRIMARY KEY, singername varchar(1024), location varchar(1024) NOT NULL PLACEMENT KEY)",
		"CREATE ROLE analyst",
		"CREATE ROLE hr_manager",
		"GRANT SELECT ON TABLE singers TO analyst",
		"GRANT analyst TO hr_manager",
	})

	studio := "/spanner/" + f.inst + "/pgrolesplace" + q + "&tab=studio"
	singers := `#spanner-explorer li.spanner-explorer-table[data-object=singers] > details`
	ready := `document.querySelector("` + singers + `") !== null && ` +
		`document.querySelector("#spanner-explorer-queries") !== null`
	p := open(t)
	p.navigate(studio)
	p.waitFor(ready)
	checkGroups(t, "the PostgreSQL database", explorerGroups(p, "#spanner-explorer"), []string{
		"Tables (1): singers",
		"Views (0): ",
		"Indexes (0): ",
		"Change streams (0): ",
		"Sequences (0): ",
		"Roles (5): analyst,hr_manager,public,spanner_info_reader,spanner_sys_reader",
		"Placements (2): default Default placement,europeplacement instance partition europe-partition",
		"Queries (0): ",
	})
	if got, want := strings.Join(explorerList(p, "#spanner-explorer", "Placements"), " | "),
		"default — Default placement | europeplacement — instance partition europe-partition"; got != want {
		t.Errorf("Placements lists %q; want %q", got, want)
	}

	roles := readDataPage(t, "spanner", f.project, f.inst, "pgrolesplace").rows("database-roles")
	for _, r := range []string{"analyst", "hr_manager", "public", "spanner_info_reader", "spanner_sys_reader"} {
		if _, ok := roles[r]; !ok {
			t.Errorf("the database page's Database roles are %v; want %s among them", roles, r)
		}
	}

	auditScreens(t, []a11yPage{
		{"PostgreSQL Spanner Studio's Explorer with roles, placements and a PLACEMENT KEY table", studio, settled + " && " + ready,
			`document.querySelector("` + singers + `").open = true`},
	})
}
