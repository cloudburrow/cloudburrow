package main

import (
	"fmt"
	"strconv"
	"strings"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// Heterogeneous SQL Server to PostgreSQL migrations in the console (#2257
// round 7): Google's "Create a migration job" for a SQL Server source
// and a PostgreSQL destination, its conversion workspace, objects and
// "Customize full dump and CDC" settings
// (sqlserver-to-csql-pgsql/create-migration-job, read 2026-12-02).

// dmsHeteroJob fills a heterogeneous job from the form.
func dmsHeteroJob(j *dmspb.MigrationJob, v map[string]string) error {
	j.Type = dmspb.MigrationJob_CONTINUOUS
	if v["hsType"] == "ONE_TIME" {
		j.Type = dmspb.MigrationJob_ONE_TIME
	}
	ws := strings.TrimSpace(v["conversionWorkspace"])
	if ws == "" {
		return fmt.Errorf("choose the job's conversion workspace")
	}
	j.ConversionWorkspace = &dmspb.ConversionWorkspaceInfo{Name: ws}
	j.Filter = strings.TrimSpace(v["hsFilter"])
	num := func(name string) int {
		n, _ := strconv.Atoi(strings.TrimSpace(v[name]))
		return n
	}
	src := map[string]any{}
	if n := num("hsFullDumpConns"); n != 0 {
		src["maxConcurrentFullDumpConnections"] = n
	}
	if n := num("hsCdcConns"); n != 0 {
		src["maxConcurrentCdcConnections"] = n
	}
	if dmsChecked(v["hsSkipFullDump"]) {
		src["skipFullDump"] = true
		src["cdcStartPosition"] = strings.TrimSpace(v["hsCdcStart"])
	}
	dst := map[string]any{}
	if n := num("hsDestConns"); n != 0 {
		dst["maxConcurrentConnections"] = n
	}
	if n := num("hsTimeout"); n != 0 {
		dst["transactionTimeout"] = strconv.Itoa(n) + "s"
	}
	return datamigration.SetHeteroConfig(j, map[string]any{"sqlserverSourceConfig": src, "postgresDestinationConfig": dst})
}

// dmsHeteroDetail is a heterogeneous job's page: its workspace, filter,
// settings and progress, the tables it migrates and those it skips.
func dmsHeteroDetail(j *dmspb.MigrationJob, hj datamigration.HeteroJob) console.Detail {
	errText := "-"
	if e := j.GetError(); e != nil {
		errText = e.GetMessage()
	}
	skip, cdcStart, fd, cdc, dc, timeout := datamigration.HeteroConfig(j)
	dump := "Managed by Database Migration Service"
	if skip {
		dump = "Customer-managed: CDC from " + cdcStart
	}
	tables := console.Listing{Columns: []string{"Status"}, NameColumn: "Table", Noun: "tables"}
	for _, t := range hj.Tables {
		tables.Items = append(tables.Items, console.Resource{Name: t, Fields: map[string]string{"Table": t, "Status": "Migrating"}})
	}
	for _, t := range hj.Skipped {
		tables.Items = append(tables.Items, console.Resource{Name: t, Fields: map[string]string{"Table": t, "Status": "Not migrated: no primary key"}})
	}
	tables.Total = len(tables.Items)
	return console.Detail{
		Summary: []console.Property{{Label: "Status", Value: dmsStatus(j)}, {Label: "Type", Value: dmsType(j.GetType())}, {Label: "Region", Value: kmsLocation(j.GetName())}},
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{
			{Heading: "Migration job", Properties: []console.Property{
				{Label: "Migration job ID", Value: lastSegment(j.GetName())}, {Label: "Migration job name", Value: kmsOrDash(j.GetDisplayName())},
				{Label: "Status", Value: dmsStatus(j)}, {Label: "Type", Value: dmsType(j.GetType())}, {Label: "Error", Value: errText},
				{Label: "Duration", Value: dmsDuration(j)}, {Label: "Created", Value: kmsTime(j.GetCreateTime())}, {Label: "Ended", Value: kmsTime(j.GetEndTime())}}},
			{Heading: "Conversion workspace", Properties: []console.Property{{Label: "Conversion workspace", Value: hj.Workspace},
				{Label: "Commit", Value: kmsOrDash(hj.Commit)}, {Label: "Objects to migrate", Value: kmsOrDash(hj.Filter)}}},
			{Heading: "Source", Properties: []console.Property{{Label: "Connection profile", Value: j.GetSource()},
				{Label: "Database engine", Value: "SQL Server"}, {Label: "Database", Value: hj.Database},
				{Label: "Full dump", Value: dump}, {Label: "Rows copied by the full dump", Value: strconv.FormatInt(hj.Rows, 10)},
				{Label: "Replicated up to (LSN)", Value: kmsOrDash(hj.LSN)},
				{Label: "Max concurrent full dump connections", Value: strconv.Itoa(fd)}, {Label: "Max concurrent CDC connections", Value: strconv.Itoa(cdc)}}},
			{Heading: "Destination", Properties: []console.Property{{Label: "Connection profile", Value: j.GetDestination()},
				{Label: "Database engine", Value: "PostgreSQL"}, {Label: "Max concurrent destination connections", Value: strconv.Itoa(dc)},
				{Label: "Transaction timeout", Value: timeout}}},
		}}, {ID: "objects", Label: "Tables", Listing: tables}},
	}
}
