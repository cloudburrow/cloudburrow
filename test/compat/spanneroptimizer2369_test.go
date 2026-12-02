//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sp "cloud.google.com/go/spanner/apiv1"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
)

// optimizerDB is a database of plansDB's schema for #2369's tests, its
// client and an admin client, in either dialect.
type optimizerDB struct {
	ctx    context.Context
	client *spanner.Client
	admin  *database.DatabaseAdminClient
	name   string
	pg     bool
}

func newOptimizerDB(t *testing.T, ctx context.Context, addr, project, dbID string, pg bool) *optimizerDB {
	t.Helper()
	c := plansDB(t, ctx, addr, project, dbID, pg)
	a, err := database.NewDatabaseAdminClient(ctx, spannerOpts(addr)...)
	if err != nil {
		t.Fatalf("NewDatabaseAdminClient: %v", err)
	}
	t.Cleanup(func() { a.Close() })
	return &optimizerDB{ctx: ctx, client: c, admin: a, name: c.DatabaseName(), pg: pg}
}

// ddl runs statements, returning the call's or the operation's error.
func (d *optimizerDB) ddl(stmts ...string) error {
	op, err := d.admin.UpdateDatabaseDdl(d.ctx, &databasepb.UpdateDatabaseDdlRequest{Database: d.name, Statements: stmts})
	if err != nil {
		return err
	}
	return op.Wait(d.ctx)
}

func (d *optimizerDB) mustDDL(t *testing.T, stmts ...string) {
	t.Helper()
	if err := d.ddl(stmts...); err != nil {
		t.Fatalf("UpdateDatabaseDdl %q: %v", stmts, err)
	}
}

// query runs sql and returns its rows, each a row's columns as strings,
// and PROFILE's statistics when mode is PROFILE.
func (d *optimizerDB) query(sql string, mode sppb.ExecuteSqlRequest_QueryMode, opts *sppb.ExecuteSqlRequest_QueryOptions) ([][]string, map[string]any, error) {
	it := d.client.Single().QueryWithOptions(d.ctx, spanner.Statement{SQL: sql}, spanner.QueryOptions{Mode: &mode, Options: opts})
	defer it.Stop()
	var rows [][]string
	for {
		r, err := it.Next()
		if err == iterator.Done {
			return rows, it.QueryStats, nil
		}
		if err != nil {
			return nil, nil, err
		}
		var row []string
		for i := 0; i < r.Size(); i++ {
			var v spanner.GenericColumnValue
			if err := r.Column(i, &v); err != nil {
				return nil, nil, err
			}
			row = append(row, genericString(v))
		}
		rows = append(rows, row)
	}
}

// genericString is a column value as a string: its JSON form without
// quotes, "NULL" for null.
func genericString(v spanner.GenericColumnValue) string {
	if v.Value == nil {
		return "NULL"
	}
	if s := v.Value.GetStringValue(); s != "" || v.Value.GetKind() == nil {
		return s
	}
	b, _ := json.Marshal(v.Value.AsInterface())
	return strings.Trim(string(b), `"`)
}

// TestSpannerOptimizerOptions2369 (#2369) drives the official Go client
// through every query optimizer control Google documents, in both dialects
// (Manage the query optimizer, Query optimizer versions, Optimizer version
// statistics, Query optimizer overview, the DDL references and
// QueryOptions, all read 2026-12-01):
//   - the OPTIMIZER_VERSION statement hint (`@{OPTIMIZER_VERSION=5}`,
//     PostgreSQL `/*@OPTIMIZER_VERSION=5*/`), latest_version and
//     default_version, alone or beside another hint, wins over the query
//     option, which wins over the database option, which wins over the
//     default 8, as PROFILE's optimizer_version reports; a hint of 10
//     fails INVALID_ARGUMENT "Query optimizer version: 10 is not
//     supported", in a query, a DML statement and a batch of DML;
//   - the optimizer_version and optimizer_statistics_package database
//     options (GoogleSQL `ALTER DATABASE db SET OPTIONS (...)`, beside
//     version_retention_period, cleared by NULL; PostgreSQL `ALTER DATABASE
//     db SET spanner.optimizer_version = 5`, DEFAULT and RESET), in
//     DATABASE_OPTIONS by Google's query and in GetDatabaseDdl; 10 is
//     refused;
//   - SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS: versions 1 to 9 with Google's
//     release dates, 8 the default;
//   - statistics packages: ANALYZE builds one, auto_<UTC time>UTC
//     (PostgreSQL analyze_...), listed in INFORMATION_SCHEMA.SPANNER_STATISTICS
//     with ALLOW_GC true; a query naming it fails INVALID_ARGUMENT until
//     `ALTER STATISTICS ... SET OPTIONS (allow_gc=false)` (PostgreSQL
//     `spanner."<name>"`) exempts it, or the database option pins it; the
//     OPTIMIZER_STATISTICS_PACKAGE hint and query option, `latest`, and
//     PROFILE's optimizer_statistics_package;
//   - the hints in PartitionQuery (the client's BatchReadOnlyTransaction)
//     and, over the official REST client, executeBatchDml and
//     partitionQuery.
//
// covers: google.spanner.v1.Spanner/ExecuteSql, google.spanner.v1.Spanner/ExecuteStreamingSql, google.spanner.v1.Spanner/ExecuteBatchDml, google.spanner.v1.Spanner/PartitionQuery, google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl, google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl
func TestSpannerOptimizerOptions2369(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	rest := h.Endpoint(EnvSpannerREST)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	ctx := h.Context()
	for _, pg := range []bool{false, true} {
		dialect, dbID := "GoogleSQL", "opt2369g"
		if pg {
			dialect, dbID = "PostgreSQL", "opt2369p"
		}
		t.Run(dialect, func(t *testing.T) {
			d := newOptimizerDB(t, ctx, addr, h.Project(), dbID, pg)
			id := d.name[strings.LastIndex(d.name, "/")+1:]
			sql := "SELECT LastName FROM Singers WHERE SingerId = 1"
			hint := func(h string) string { return "@{" + h + "} " + sql }
			if pg {
				sql = "SELECT lastname FROM singers WHERE singerid = 1"
				hint = func(h string) string { return "/*@" + h + "*/ " + sql }
			}
			profile := sppb.ExecuteSqlRequest_PROFILE
			version := func(q string, opt string) (string, error) {
				var o *sppb.ExecuteSqlRequest_QueryOptions
				if opt != "" {
					o = &sppb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: opt}
				}
				rows, qs, err := d.query(q, profile, o)
				if err != nil {
					return "", err
				}
				if len(rows) != 1 {
					return "", fmt.Errorf("%d rows", len(rows))
				}
				v, _ := qs["optimizer_version"].(string)
				return v, nil
			}
			check := func(what, q, opt, want string) {
				t.Helper()
				if got, err := version(q, opt); err != nil || got != want {
					t.Errorf("%s: optimizer_version %q, err %v; want %s", what, got, err, want)
				}
			}

			// the hint, over the query option and the default
			check("no hint", sql, "", "8")
			check("hint 5", hint("OPTIMIZER_VERSION=5"), "", "5")
			check("hint 5 over the query option 7", hint("OPTIMIZER_VERSION=5"), "7", "5")
			check("hint latest_version", hint("OPTIMIZER_VERSION=latest_version"), "3", "9")
			check("hint default_version", hint("OPTIMIZER_VERSION=default_version"), "3", "8")
			check("hint beside another", hint("USE_ADDITIONAL_PARALLELISM=TRUE, OPTIMIZER_VERSION=4"), "", "4")
			// NORMAL and streaming
			if rows, _, err := d.query(hint("OPTIMIZER_VERSION=6"), sppb.ExecuteSqlRequest_NORMAL, nil); err != nil || len(rows) != 1 {
				t.Errorf("NORMAL with the hint: %v rows, %v", rows, err)
			}
			for _, q := range []string{hint("OPTIMIZER_VERSION=10"), hint("OPTIMIZER_VERSION=0")} {
				_, _, err := d.query(q, sppb.ExecuteSqlRequest_NORMAL, nil)
				if spanner.ErrCode(err) != codes.InvalidArgument || !regexp.MustCompile(`Query optimizer version: (10|0) is not supported`).MatchString(err.Error()) {
					t.Errorf("%s: %v; want INVALID_ARGUMENT Query optimizer version: ... is not supported", q, err)
				}
			}
			// DML: one statement and a batch
			upd := "UPDATE Singers SET LastName = 'x' WHERE SingerId = 1"
			dmlHint := "@{OPTIMIZER_VERSION=7} " + upd
			badHint := "@{OPTIMIZER_VERSION=10} " + upd
			if pg {
				upd = "UPDATE singers SET lastname = 'x' WHERE singerid = 1"
				dmlHint, badHint = "/*@OPTIMIZER_VERSION=7*/ "+upd, "/*@OPTIMIZER_VERSION=10*/ "+upd
			}
			_, err := d.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
				if n, err := tx.Update(ctx, spanner.Statement{SQL: dmlHint}); err != nil || n != 1 {
					return fmt.Errorf("Update: %d, %w", n, err)
				}
				if n, err := tx.BatchUpdate(ctx, []spanner.Statement{{SQL: dmlHint}, {SQL: upd}}); err != nil || len(n) != 2 {
					return fmt.Errorf("BatchUpdate: %v, %w", n, err)
				}
				return nil
			})
			if err != nil {
				t.Errorf("DML with the hint: %v", err)
			}
			_, err = d.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
				_, err := tx.BatchUpdate(ctx, []spanner.Statement{{SQL: badHint}})
				return err
			})
			if spanner.ErrCode(err) != codes.InvalidArgument {
				t.Errorf("BatchUpdate with the hint 10: %v; want INVALID_ARGUMENT", err)
			}
			// PartitionQuery, through the client's batch transaction
			brt, err := d.client.BatchReadOnlyTransaction(ctx, spanner.StrongRead())
			if err != nil {
				t.Fatalf("BatchReadOnlyTransaction: %v", err)
			}
			if ps, err := brt.PartitionQuery(ctx, spanner.Statement{SQL: hint("OPTIMIZER_VERSION=6")}, spanner.PartitionOptions{}); err != nil || len(ps) == 0 {
				t.Errorf("PartitionQuery with the hint: %d partitions, %v", len(ps), err)
			}
			if _, err := brt.PartitionQuery(ctx, spanner.Statement{SQL: hint("OPTIMIZER_VERSION=10")}, spanner.PartitionOptions{}); spanner.ErrCode(err) != codes.InvalidArgument {
				t.Errorf("PartitionQuery with the hint 10: %v; want INVALID_ARGUMENT", err)
			}
			brt.Close()
			// REST executeBatchDml and partitionQuery
			rc, err := sp.NewRESTClient(ctx, option.WithEndpoint(rest), option.WithoutAuthentication())
			if err != nil {
				t.Fatalf("spanner.NewRESTClient: %v", err)
			}
			defer rc.Close()
			sess, err := rc.CreateSession(ctx, &sppb.CreateSessionRequest{Database: d.name})
			if err != nil {
				t.Fatalf("REST CreateSession: %v", err)
			}
			ro := &sppb.TransactionSelector{Selector: &sppb.TransactionSelector_Begin{Begin: &sppb.TransactionOptions{
				Mode: &sppb.TransactionOptions_ReadOnly_{ReadOnly: &sppb.TransactionOptions_ReadOnly{}}}}}
			for v, ok := range map[string]bool{"6": true, "10": false} {
				_, err := rc.PartitionQuery(ctx, &sppb.PartitionQueryRequest{Session: sess.GetName(), Sql: hint("OPTIMIZER_VERSION=" + v), Transaction: ro})
				if ok != (err == nil) || (!ok && spanner.ErrCode(err) != codes.InvalidArgument) {
					t.Errorf("REST partitionQuery with the hint %s: %v", v, err)
				}
			}
			for v, ok := range map[string]bool{"7": true, "10": false} {
				tx, err := rc.BeginTransaction(ctx, &sppb.BeginTransactionRequest{Session: sess.GetName(), Options: &sppb.TransactionOptions{
					Mode: &sppb.TransactionOptions_ReadWrite_{ReadWrite: &sppb.TransactionOptions_ReadWrite{}}}})
				if err != nil {
					t.Fatalf("REST BeginTransaction: %v", err)
				}
				stmt := strings.Replace(dmlHint, "=7", "="+v, 1)
				r, err := rc.ExecuteBatchDml(ctx, &sppb.ExecuteBatchDmlRequest{Session: sess.GetName(), Seqno: 1,
					Transaction: &sppb.TransactionSelector{Selector: &sppb.TransactionSelector_Id{Id: tx.GetId()}},
					Statements:  []*sppb.ExecuteBatchDmlRequest_Statement{{Sql: stmt}}})
				if ok && (err != nil || r.GetStatus().GetCode() != 0 || len(r.GetResultSets()) != 1) {
					t.Errorf("REST executeBatchDml with the hint %s: %v, %v", v, r, err)
				}
				if !ok && spanner.ErrCode(err) != codes.InvalidArgument {
					t.Errorf("REST executeBatchDml with the hint %s: %v; want INVALID_ARGUMENT", v, err)
				}
				_ = rc.Rollback(ctx, &sppb.RollbackRequest{Session: sess.GetName(), TransactionId: tx.GetId()})
			}

			// the database option
			optVersion := func(v string) string {
				if pg {
					return "ALTER DATABASE " + id + " SET spanner.optimizer_version = " + v
				}
				return "ALTER DATABASE " + id + " SET OPTIONS (optimizer_version = " + v + ")"
			}
			if pg {
				d.mustDDL(t, optVersion("6"))
			} else {
				d.mustDDL(t, "ALTER DATABASE "+id+" SET OPTIONS (version_retention_period = '2d', optimizer_version = 6)")
			}
			check("database option 6", sql, "", "6")
			check("query option 7 over the database option 6", sql, "7", "7")
			check("hint 5 over both", hint("OPTIMIZER_VERSION=5"), "7", "5")
			if err := d.ddl(optVersion("10")); spanner.ErrCode(err) != codes.InvalidArgument {
				t.Errorf("optimizer_version 10: %v; want INVALID_ARGUMENT", err)
			}
			optionsSQL := `SELECT s.OPTION_NAME, s.OPTION_VALUE FROM INFORMATION_SCHEMA.DATABASE_OPTIONS s
				WHERE s.SCHEMA_NAME = "" AND s.OPTION_NAME IN ('optimizer_version', 'optimizer_statistics_package')`
			if pg {
				optionsSQL = `SELECT s.option_name, s.option_value FROM information_schema.database_options s
					WHERE s.schema_name = 'public' AND s.option_name IN ('optimizer_version', 'optimizer_statistics_package')`
			}
			options := func() string {
				rows, _, err := d.query(optionsSQL, sppb.ExecuteSqlRequest_NORMAL, nil)
				if err != nil {
					t.Fatalf("DATABASE_OPTIONS: %v", err)
				}
				var out []string
				for _, r := range rows {
					out = append(out, strings.Join(r, "="))
				}
				return strings.Join(out, ",")
			}
			if got := options(); got != "optimizer_version=6" {
				t.Errorf("DATABASE_OPTIONS: %q; want optimizer_version=6", got)
			}
			ddlHas := func(want string) bool {
				r, err := d.admin.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: d.name})
				if err != nil {
					t.Fatalf("GetDatabaseDdl: %v", err)
				}
				return strings.Contains(strings.Join(r.GetStatements(), "\n"), want)
			}
			wantDDL := "optimizer_version = 6"
			if pg {
				wantDDL = `SET "spanner.optimizer_version" = 6`
			}
			if !ddlHas(wantDDL) {
				t.Errorf("GetDatabaseDdl has no %q", wantDDL)
			}

			// SUPPORTED_OPTIMIZER_VERSIONS
			versionsSQL := "SELECT * FROM SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS ORDER BY VERSION"
			if pg {
				versionsSQL = "SELECT * FROM spanner_sys.supported_optimizer_versions ORDER BY version"
			}
			rows, _, err := d.query(versionsSQL, sppb.ExecuteSqlRequest_NORMAL, nil)
			want := "1 2019-06-18 false|2 2020-03-01 false|3 2021-08-01 false|4 2022-03-01 false|5 2022-07-15 false|" +
				"6 2023-09-11 false|7 2024-05-22 false|8 2024-10-28 true|9 2026-07-21 false"
			var got []string
			for _, r := range rows {
				got = append(got, strings.Join(r, " "))
			}
			if err != nil || strings.Join(got, "|") != want {
				t.Errorf("SUPPORTED_OPTIMIZER_VERSIONS: %q, %v; want %q", strings.Join(got, "|"), err, want)
			}

			// statistics packages
			statsSQL := "SELECT PACKAGE_NAME, ALLOW_GC FROM INFORMATION_SCHEMA.SPANNER_STATISTICS"
			if pg {
				statsSQL = "SELECT package_name, allow_gc FROM information_schema.spanner_statistics"
			}
			stats := func() [][]string {
				rows, _, err := d.query(statsSQL, sppb.ExecuteSqlRequest_NORMAL, nil)
				if err != nil {
					t.Fatalf("SPANNER_STATISTICS: %v", err)
				}
				return rows
			}
			if rows := stats(); len(rows) != 0 {
				t.Errorf("a new database's packages: %v; want none", rows)
			}
			before := time.Now().UTC().Truncate(time.Second)
			d.mustDDL(t, "ANALYZE")
			rows = stats()
			prefix, yes, no := "auto_", "true", "false"
			if pg {
				prefix, yes, no = "analyze_", "YES", "NO"
			}
			if len(rows) != 1 || !strings.HasPrefix(rows[0][0], prefix) || rows[0][1] != yes {
				t.Fatalf("after ANALYZE: %v; want one %s package, allow_gc %s", rows, prefix, yes)
			}
			pkg := rows[0][0]
			if at, err := time.Parse(prefix+"20060102_15_04_05UTC", pkg); err != nil || at.Before(before.Add(-time.Minute)) || at.After(time.Now().Add(time.Minute)) {
				t.Errorf("package %s: its time %v, %v; want about %v", pkg, at, err, before)
			}
			pkgOpt := func(p string) *sppb.ExecuteSqlRequest_QueryOptions {
				return &sppb.ExecuteSqlRequest_QueryOptions{OptimizerStatisticsPackage: p}
			}
			if _, _, err := d.query(sql, profile, pkgOpt(pkg)); spanner.ErrCode(err) != codes.InvalidArgument {
				t.Errorf("a collectable package by query option: %v; want INVALID_ARGUMENT", err)
			}
			if _, _, err := d.query(hint("OPTIMIZER_STATISTICS_PACKAGE="+pkg), profile, nil); spanner.ErrCode(err) != codes.InvalidArgument {
				t.Errorf("a collectable package by hint: %v; want INVALID_ARGUMENT", err)
			}
			if _, _, err := d.query(sql, profile, pkgOpt("auto_20191128_14_47_22UTC")); spanner.ErrCode(err) != codes.InvalidArgument {
				t.Errorf("an unknown package: %v; want INVALID_ARGUMENT", err)
			}
			// latest, and the latest by default, in PROFILE
			for _, o := range []*sppb.ExecuteSqlRequest_QueryOptions{nil, pkgOpt("latest")} {
				if _, qs, err := d.query(sql, profile, o); err != nil || qs["optimizer_statistics_package"] != pkg {
					t.Errorf("the latest package (%v): %v, %v; want %s", o, qs["optimizer_statistics_package"], err, pkg)
				}
			}
			alter := "ALTER STATISTICS " + pkg + " SET OPTIONS (allow_gc=false)"
			if pg {
				alter = `ALTER STATISTICS spanner."` + pkg + `" SET OPTIONS (allow_gc=false)`
			}
			d.mustDDL(t, alter)
			if rows := stats(); len(rows) != 1 || rows[0][1] != no {
				t.Errorf("after ALTER STATISTICS: %v; want allow_gc %s", rows, no)
			}
			for what, q := range map[string]string{"query option": sql, "hint": hint("OPTIMIZER_STATISTICS_PACKAGE=" + pkg),
				"both hints": hint("OPTIMIZER_VERSION=default_version, OPTIMIZER_STATISTICS_PACKAGE=" + pkg)} {
				o := pkgOpt(pkg)
				if what != "query option" {
					o = nil
				}
				if _, qs, err := d.query(q, profile, o); err != nil || qs["optimizer_statistics_package"] != pkg {
					t.Errorf("an exempt package by %s: %v, %v; want %s", what, qs["optimizer_statistics_package"], err, pkg)
				}
			}
			badAlter := "ALTER STATISTICS auto_20191128_14_47_22UTC SET OPTIONS (allow_gc=false)"
			if pg {
				badAlter = `ALTER STATISTICS spanner."auto_20191128_14_47_22UTC" SET OPTIONS (allow_gc=false)`
			}
			if err := d.ddl(badAlter); err == nil {
				t.Errorf("ALTER STATISTICS of no package: no error")
			}
			// pinned by the database option
			setPkg := "ALTER DATABASE " + id + " SET OPTIONS (optimizer_statistics_package = '" + pkg + "')"
			if pg {
				setPkg = "ALTER DATABASE " + id + " SET spanner.optimizer_statistics_package = '" + pkg + "'"
			}
			d.mustDDL(t, setPkg)
			if got := options(); got != "optimizer_version=6,optimizer_statistics_package="+pkg && got != "optimizer_statistics_package="+pkg+",optimizer_version=6" {
				t.Errorf("DATABASE_OPTIONS with a package: %q", got)
			}
			if !ddlHas(pkg) {
				t.Errorf("GetDatabaseDdl has no %s", pkg)
			}

			// cleared: NULL, DEFAULT, RESET
			if pg {
				d.mustDDL(t, "ALTER DATABASE "+id+" SET spanner.optimizer_version TO DEFAULT", "ALTER DATABASE "+id+" RESET spanner.optimizer_statistics_package")
			} else {
				d.mustDDL(t, "ALTER DATABASE "+id+" SET OPTIONS (optimizer_version = NULL, optimizer_statistics_package = NULL)")
			}
			check("the database option cleared", sql, "", "8")
			if got := options(); got != "" {
				t.Errorf("DATABASE_OPTIONS cleared: %q", got)
			}
			if ddlHas("optimizer_") {
				t.Errorf("GetDatabaseDdl still has an optimizer option")
			}
		})
	}
}
