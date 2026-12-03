package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"google.golang.org/api/iterator"
)

// The placement rows of each instance partition (#2346): "You can view the
// number of placement rows that have been placed in each of your instance
// partitions on the Instance partitions page of the Google Cloud console"
// (<https://docs.cloud.google.com/spanner/docs/geo-partitioning>,
// Limitations, re-read 2026-12-02). The Instance partitions listing has a
// Placement rows column: for each database of the instance, the rows of its
// placement tables (those with a PLACEMENT KEY column) whose placement key
// names a placement in the partition, counted through the official Go
// client. UNVERIFIED (re-read 2026-12-02): the column's name and where
// Google shows it; Google shows no screenshot.

var (
	consolePlacementRe = regexp.MustCompile("(?is)^\\s*CREATE\\s+PLACEMENT\\s+[`\"]?(\\w+)[`\"]?\\s*(?:OPTIONS|WITH)\\s*\\((.*)\\)")
	consolePartitionRe = regexp.MustCompile(`(?is)\binstance_partition\s*=\s*['"]([^'"]+)['"]`)
	consoleTableRe     = regexp.MustCompile("(?is)^\\s*CREATE\\s+TABLE\\s+([`\"\\w.]+)\\s*\\(")
	consoleKeyColRe    = regexp.MustCompile("(?im)^\\s*[`\"]?(\\w+)[`\"]?\\s[^,\\n]*\\bPLACEMENT\\s+KEY\\b")
)

// placementLayout is a database's placements' partitions, by placement
// name, and its placement tables' placement key columns, by table.
func placementLayout(ddl []string) (partitions, keys map[string]string) {
	partitions, keys = map[string]string{}, map[string]string{}
	for _, st := range ddl {
		if m := consolePlacementRe.FindStringSubmatch(st); m != nil {
			if p := consolePartitionRe.FindStringSubmatch(m[2]); p != nil {
				partitions[m[1]] = p[1]
			}
			continue
		}
		t := consoleTableRe.FindStringSubmatch(st)
		if t == nil {
			continue
		}
		// the column definitions, one a line as GetDatabaseDdl prints
		// them, or all on one line
		body := strings.ReplaceAll(st, ",", ",\n")
		if k := consoleKeyColRe.FindStringSubmatch(body[len(t[0]):]); k != nil {
			keys[strings.Trim(t[1], "`\"")] = k[1]
		}
	}
	return partitions, keys
}

// spannerPlacementRows is the placement rows of each partition of the
// instance instName, by partition ID; nil when they can't be read.
func (p spannerProvider) spannerPlacementRows(ctx context.Context, instName string) map[string]int64 {
	dbAdmin, err := database.NewDatabaseAdminClient(ctx, localOpts(p.endpoint)...)
	if err != nil {
		return nil
	}
	defer dbAdmin.Close()
	out := map[string]int64{}
	it := dbAdmin.ListDatabases(ctx, &databasepb.ListDatabasesRequest{Parent: instName})
	for {
		db, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			return nil
		}
		ddl, err := dbAdmin.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db.GetName()})
		if err != nil {
			continue
		}
		partitions, keys := placementLayout(ddl.GetStatements())
		if len(partitions) == 0 || len(keys) == 0 {
			continue
		}
		pg := db.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL
		client, err := newConsoleSpannerClient(ctx, p.endpoint, db.GetName())
		if err != nil {
			continue
		}
		for table, key := range keys {
			q := "`"
			if pg {
				q = `"`
			}
			sql := fmt.Sprintf("SELECT %s%s%s, COUNT(*) FROM %s%s%s GROUP BY 1", q, key, q, q, table, q)
			_ = client.Single().Query(ctx, spanner.Statement{SQL: sql}).Do(func(r *spanner.Row) error {
				var placement string
				var n int64
				if err := r.Columns(&placement, &n); err != nil {
					return err
				}
				if part, ok := partitions[placement]; ok {
					out[part] += n
				}
				return nil
			})
		}
		client.Close()
	}
}
