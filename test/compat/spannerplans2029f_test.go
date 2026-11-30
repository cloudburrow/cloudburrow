//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
)

// TestSpannerQueryPlansOfNamedSchemas (#2029) drives the official Go
// client's Query (NORMAL), AnalyzeQuery (PLAN) and QueryWithStats (PROFILE)
// over a named schema's tables, index and view, in both dialects. Google
// documents named schemas (<https://docs.cloud.google.com/spanner/docs/named-schemas>,
// read 2026-11-29): CREATE SCHEMA, then tables, indexes and views written
// schema.name, read as schema.name and hinted FORCE_INDEX=schema.index. The
// planner read only the default schema, so it refused every query of
// them; now a named schema's table plans as any table does: a Table Scan
// (scan_target schema.table; UNVERIFIED, re-read 2026-11-29
// <https://docs.cloud.google.com/spanner/docs/query-execution-plans>:
// Google's plan pages show no named schema's scan), a seek on its key, an Index Scan of its
// index, a co-located Cross Apply to the table interleaved in it, its view
// read as its definition, a join to the default schema's table, and
// UPDATE, INSERT and DELETE. FORCE_INDEX names the index qualified or, as
// the engine also takes it, bare.
// PostgreSQL's public.t is the default schema's t.
//
// covers: google.spanner.v1.Spanner/ExecuteSql, google.spanner.v1.Spanner/ExecuteStreamingSql
func TestSpannerQueryPlansOfNamedSchemas(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	ctx := h.Context()
	for _, pg := range []bool{false, true} {
		dialect, dbID := "GoogleSQL", "schemasgsql"
		if pg {
			dialect, dbID = "PostgreSQL", "schemaspg"
		}
		t.Run(dialect, func(t *testing.T) {
			client := plansDB(t, ctx, addr, h.Project(), dbID, pg)
			q := func(gsql, pgsql string) string {
				if pg {
					return pgsql
				}
				return gsql
			}
			ddl := []string{
				`CREATE SCHEMA mus`,
				q(`CREATE TABLE mus.Artists (ArtistId INT64 NOT NULL, Name STRING(MAX), Country STRING(MAX)) PRIMARY KEY (ArtistId)`,
					`CREATE TABLE mus.artists (artistid bigint NOT NULL, name varchar, country varchar, PRIMARY KEY (artistid))`),
				q(`CREATE INDEX mus.ArtistsByName ON mus.Artists(Name)`, `CREATE INDEX artistsbyname ON mus.artists(name)`),
				q(`CREATE TABLE mus.Records (ArtistId INT64 NOT NULL, RecordId INT64 NOT NULL, Title STRING(MAX)) PRIMARY KEY (ArtistId, RecordId), INTERLEAVE IN PARENT mus.Artists ON DELETE CASCADE`,
					`CREATE TABLE mus.records (artistid bigint NOT NULL, recordid bigint NOT NULL, title varchar, PRIMARY KEY (artistid, recordid)) INTERLEAVE IN PARENT mus.artists ON DELETE CASCADE`),
				q(`CREATE VIEW mus.ArtistNames SQL SECURITY INVOKER AS SELECT a.ArtistId AS ArtistId, a.Name AS Name FROM mus.Artists AS a`,
					`CREATE VIEW mus.artistnames SQL SECURITY INVOKER AS SELECT a.artistid AS artistid, a.name AS name FROM mus.artists AS a`),
			}
			a, err := database.NewDatabaseAdminClient(ctx, spannerOpts(addr)...)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			op, err := a.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: client.DatabaseName(), Statements: ddl})
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatalf("CREATE SCHEMA and its tables: %v", err)
			}
			if _, err := client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
				for _, s := range []string{
					q(`INSERT INTO mus.Artists (ArtistId, Name, Country) VALUES (1, 'Marc', 'FR'), (2, 'Catalina', 'ES'), (3, 'Alice', 'US')`,
						`INSERT INTO mus.artists (artistid, name, country) VALUES (1, 'Marc', 'FR'), (2, 'Catalina', 'ES'), (3, 'Alice', 'US')`),
					q(`INSERT INTO mus.Records (ArtistId, RecordId, Title) VALUES (1, 1, 'One'), (1, 2, 'Two'), (2, 1, 'Three')`,
						`INSERT INTO mus.records (artistid, recordid, title) VALUES (1, 1, 'One'), (1, 2, 'Two'), (2, 1, 'Three')`),
				} {
					if _, err := tx.Update(ctx, spanner.Statement{SQL: s}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("INSERT: %v", err)
			}
			target := func(n *sppb.PlanNode) string { return strings.ToLower(md(n, "scan_target")) }
			index := func(t *testing.T, p planView) {
				t.Helper()
				is := p.scans("IndexScan")
				if len(is) != 1 || target(is[0]) != "mus.artistsbyname" || md(is[0], "Full scan") != "" || len(p.scans("TableScan")) != 0 {
					t.Errorf("want one Index Scan of mus.ArtistsByName, seeking, and no Table Scan:\n%s", p)
				}
			}
			shapes := []planShape{
				{name: "full scan", sql: q(`SELECT a.Name FROM mus.Artists AS a`, `SELECT a.name FROM mus.artists AS a`), rows: 3,
					check: func(t *testing.T, p planView) {
						ts := p.scans("TableScan")
						if len(ts) != 1 || target(ts[0]) != "mus.artists" || md(ts[0], "Full scan") != "true" {
							t.Errorf("want a full Table Scan of mus.Artists:\n%s", p)
						}
					}},
				{name: "seek", sql: q(`SELECT Name FROM mus.Artists WHERE ArtistId = 2`, `SELECT name FROM mus.artists WHERE artistid = 2`), rows: 1,
					check: func(t *testing.T, p planView) {
						fs := p.named("Filter Scan")
						if len(fs) != 1 || !p.linkTypes(fs[0])["Seek Condition"] || len(p.scans("TableScan")) != 1 || target(p.scans("TableScan")[0]) != "mus.artists" {
							t.Errorf("want a seek on mus.Artists' key:\n%s", p)
						}
					}},
				{name: "index", sql: q("SELECT a.ArtistId FROM mus.Artists@{FORCE_INDEX=`mus.ArtistsByName`} AS a WHERE a.Name = 'Alice'",
					`SELECT a.artistid FROM mus.artists /*@ FORCE_INDEX='mus.artistsbyname' */ AS a WHERE a.name = 'Alice'`), rows: 1, check: index},
				// the engine finds the index by its bare name, in its table's schema
				{name: "index, bare name", sql: q(`SELECT a.ArtistId FROM mus.Artists@{FORCE_INDEX=ArtistsByName} AS a WHERE a.Name = 'Alice'`,
					`SELECT a.artistid FROM mus.artists /*@ FORCE_INDEX=artistsbyname */ AS a WHERE a.name = 'Alice'`), rows: 1, check: index},
				{name: "interleaved join", sql: q(`SELECT a.Name, r.Title FROM mus.Artists AS a JOIN mus.Records AS r ON a.ArtistId = r.ArtistId`,
					`SELECT a.name, r.title FROM mus.artists AS a JOIN mus.records AS r ON a.artistid = r.artistid`), rows: 3,
					check: func(t *testing.T, p planView) {
						ca := p.named("Cross Apply")
						ts := p.scans("TableScan")
						if len(ca) != 1 || !p.linkTypes(ca[0])["Input"] || !p.linkTypes(ca[0])["Map"] || len(ts) != 2 {
							t.Errorf("want a Cross Apply (Input, Map) over two Table Scans:\n%s", p)
						}
						if len(p.named("Distributed Cross Apply")) != 0 {
							t.Errorf("mus.Records is interleaved in mus.Artists, so the join is co-located, not distributed:\n%s", p)
						}
					}},
				{name: "view", sql: q(`SELECT n.Name FROM mus.ArtistNames AS n WHERE n.ArtistId > 1`, `SELECT n.name FROM mus.artistnames AS n WHERE n.artistid > 1`), rows: 2,
					check: func(t *testing.T, p planView) {
						if ts := p.scans("TableScan"); len(ts) != 1 || target(ts[0]) != "mus.artists" {
							t.Errorf("want the view read as its definition, a Table Scan of mus.Artists:\n%s", p)
						}
					}},
				{name: "default schema and named schema", sql: q(`SELECT s.FirstName, a.Name FROM Singers AS s JOIN mus.Artists AS a ON s.SingerId = a.ArtistId`,
					`SELECT s.firstname, a.name FROM public.singers AS s JOIN mus.artists AS a ON s.singerid = a.artistid`), rows: 3,
					check: func(t *testing.T, p planView) {
						got := map[string]bool{}
						for _, n := range p.scans("TableScan") {
							got[target(n)] = true
						}
						if !got["singers"] || !got["mus.artists"] {
							t.Errorf("want Table Scans of Singers and mus.Artists:\n%s", p)
						}
					}},
				{name: "UPDATE", sql: q(`UPDATE mus.Artists SET Country = 'DE' WHERE ArtistId = 1`, `UPDATE mus.artists SET country = 'DE' WHERE artistid = 1`),
					rows: 1, dml: true, rw: true, check: func(t *testing.T, p planView) {
						if len(p.named("Apply Mutations")) != 1 {
							t.Errorf("want Apply Mutations:\n%s", p)
						}
						if ts := p.scans("TableScan"); len(ts) != 1 || target(ts[0]) != "mus.artists" {
							t.Errorf("want the rows to change read from mus.Artists:\n%s", p)
						}
					}},
				{name: "INSERT", sql: q(`INSERT INTO mus.Records (ArtistId, RecordId, Title) VALUES (3, 1, 'Four')`,
					`INSERT INTO mus.records (artistid, recordid, title) VALUES (3, 1, 'Four')`), rows: 1, dml: true, rw: true,
					check: func(t *testing.T, p planView) {
						if len(p.named("Apply Mutations")) != 1 {
							t.Errorf("want Apply Mutations:\n%s", p)
						}
					}},
				{name: "DELETE", sql: q(`DELETE FROM mus.Records WHERE ArtistId = 1`, `DELETE FROM mus.records WHERE artistid = 1`), rows: 2, dml: true, rw: true,
					check: func(t *testing.T, p planView) {
						if ts := p.scans("TableScan"); len(p.named("Apply Mutations")) != 1 || len(ts) != 1 || target(ts[0]) != "mus.records" {
							t.Errorf("want Apply Mutations over a Table Scan of mus.Records:\n%s", p)
						}
					}},
			}
			for _, s := range shapes {
				runPlanShape(t, ctx, client, s)
			}
		})
	}
}
