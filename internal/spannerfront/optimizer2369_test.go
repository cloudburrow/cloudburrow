package spannerfront

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOptimizerHints2369(t *testing.T) {
	for _, c := range []struct {
		sql          string
		pg           bool
		version, pkg string
		rest         string
		found        bool
	}{
		{"@{OPTIMIZER_VERSION=7} SELECT 1", false, "7", "", " SELECT 1", true},
		{"@{optimizer_version=latest_version} SELECT 1", false, "latest_version", "", " SELECT 1", true},
		{"@{OPTIMIZER_VERSION=default_version, OPTIMIZER_STATISTICS_PACKAGE=auto_20191128_14_47_22UTC} SELECT * FROM MyTable", false,
			"default_version", "auto_20191128_14_47_22UTC", " SELECT * FROM MyTable", true},
		{"@{USE_ADDITIONAL_PARALLELISM=TRUE, OPTIMIZER_VERSION=7} SELECT 1", false, "7", "", "@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT 1", true},
		{"-- note\n@{OPTIMIZER_STATISTICS_PACKAGE=latest} SELECT 1", false, "", "latest", "-- note\n SELECT 1", true},
		{"/*@OPTIMIZER_VERSION=9*/ SELECT 1", true, "9", "", " SELECT 1", true},
		{"/*@OPTIMIZER_VERSION=default_version, OPTIMIZER_STATISTICS_PACKAGE=auto_20191128_14_47_22UTC*/ SELECT * FROM KeyValue", true,
			"default_version", "auto_20191128_14_47_22UTC", " SELECT * FROM KeyValue", true},
		{"/*@ OPTIMIZER_VERSION=7, USE_ADDITIONAL_PARALLELISM=TRUE */ SELECT 1", true, "7", "", "/*@ USE_ADDITIONAL_PARALLELISM=TRUE */ SELECT 1", true},
		{"SELECT '@{OPTIMIZER_VERSION=7}'", false, "", "", "SELECT '@{OPTIMIZER_VERSION=7}'", false},
		{"@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT 1", false, "", "", "@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT 1", false},
		{"SELECT 1 /*@OPTIMIZER_VERSION=7*/", true, "", "", "SELECT 1 /*@OPTIMIZER_VERSION=7*/", false},
	} {
		v, p, rest, found := optimizerHints(c.sql, c.pg)
		if v != c.version || p != c.pkg || rest != c.rest || found != c.found {
			t.Errorf("optimizerHints(%q) = %q, %q, %q, %v; want %q, %q, %q, %v", c.sql, v, p, rest, found, c.version, c.pkg, c.rest, c.found)
		}
	}
}

func TestParseOptimizerVersion2369(t *testing.T) {
	for _, c := range []struct {
		v    string
		hint bool
		want string
		ok   bool
	}{
		{"", false, "", true}, {"7", true, "7", true}, {"latest_version", true, "9", true}, {"default_version", true, "8", true},
		{"latest", false, "9", true}, {"latest", true, "", false}, {"10", true, "", false}, {"0", false, "", false}, {"abc", true, "", false},
	} {
		got, err := parseOptimizerVersion(c.v, c.hint)
		if got != c.want || (err == nil) != c.ok {
			t.Errorf("parseOptimizerVersion(%q, %v) = %q, %v", c.v, c.hint, got, err)
		}
		if err != nil && (status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "Query optimizer version: "+c.v+" is not supported")) {
			t.Errorf("parseOptimizerVersion(%q): %v; want INVALID_ARGUMENT Query optimizer version: %s is not supported", c.v, err, c.v)
		}
	}
}

func TestStatisticsPackages2369(t *testing.T) {
	since := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	o := &dbOptimizer{Since: since}
	if ps := o.packages(since.Add(time.Hour)); len(ps) != 0 {
		t.Fatalf("a new database has packages: %v", ps)
	}
	// every three days; kept 30 days
	now := since.Add(40 * 24 * time.Hour)
	ps := o.packages(now)
	if len(ps) != 10 || ps[0].name != "auto_20261013_12_00_00UTC" || ps[9].name != "auto_20261109_12_00_00UTC" {
		t.Fatalf("packages after 40 days: %v", ps)
	}
	// pinned or exempt packages are kept
	o.Package = "auto_20261004_12_00_00UTC"
	o.AllowGC = map[string]bool{"auto_20261007_12_00_00UTC": false}
	o.Analyzed = []string{"auto_20261105_08_30_00UTC"}
	ps = o.packages(now)
	if len(ps) != 13 || ps[0].name != "auto_20261004_12_00_00UTC" || ps[1].name != "auto_20261007_12_00_00UTC" || ps[1].allowGC {
		t.Fatalf("packages with a pinned, an exempt and an analyzed one: %v", ps)
	}
	if p, ok := o.pkg("auto_20261105_08_30_00UTC", now); !ok || !p.allowGC {
		t.Errorf("the analyzed package: %v %v", p, ok)
	}
}

func TestSplitOptimizerDDL2369(t *testing.T) {
	for _, c := range []struct {
		stmt    string
		pg      bool
		forward string
		acts    []optDDL
		err     string
	}{
		{"CREATE TABLE T (K INT64) PRIMARY KEY (K)", false, "CREATE TABLE T (K INT64) PRIMARY KEY (K)", nil, ""},
		{"ALTER DATABASE db SET OPTIONS (optimizer_version = 6)", false, "", []optDDL{{setVersion: true, version: 6}}, ""},
		{"ALTER DATABASE db SET OPTIONS (optimizer_version = 9, optimizer_statistics_package = \"auto_20191128_14_47_22UTC\")", false, "",
			[]optDDL{{setVersion: true, version: 9}, {setPackage: true, pkg: "auto_20191128_14_47_22UTC"}}, ""},
		{"ALTER DATABASE db SET OPTIONS (version_retention_period = '2d', optimizer_version = NULL)", false,
			"ALTER DATABASE db SET OPTIONS (version_retention_period = '2d')", []optDDL{{setVersion: true}}, ""},
		{"ALTER DATABASE db SET OPTIONS (version_retention_period = '2d')", false, "ALTER DATABASE db SET OPTIONS (version_retention_period = '2d')", nil, ""},
		{"ALTER DATABASE db SET OPTIONS (optimizer_version = 10)", false, "", nil, "Query optimizer version: 10 is not supported"},
		{"ALTER DATABASE db SET OPTIONS (optimizer_version = 'x')", false, "", nil, "Error parsing Spanner DDL statement"},
		{"ALTER DATABASE db SET spanner.optimizer_version = 5", true, "", []optDDL{{setVersion: true, version: 5}}, ""},
		{"ALTER DATABASE db SET spanner.optimizer_version TO DEFAULT", true, "", []optDDL{{setVersion: true}}, ""},
		{"ALTER DATABASE db RESET spanner.optimizer_statistics_package", true, "", []optDDL{{setPackage: true}}, ""},
		{`ALTER DATABASE db SET spanner.optimizer_statistics_package = "auto_20191128_14_47_22UTC"`, true, "",
			[]optDDL{{setPackage: true, pkg: "auto_20191128_14_47_22UTC"}}, ""},
		{"ALTER DATABASE db SET spanner.optimizer_statistics_package = 'p'", true, "", []optDDL{{setPackage: true, pkg: "p"}}, ""},
		{`ALTER DATABASE db SET "spanner.optimizer_version" = 6`, true, "", []optDDL{{setVersion: true, version: 6}}, ""},
		{"ALTER DATABASE db SET spanner.version_retention_period = '2d'", true, "ALTER DATABASE db SET spanner.version_retention_period = '2d'", nil, ""},
		{"ALTER DATABASE db SET spanner.optimizer_version = 0", true, "", nil, "Query optimizer version: 0 is not supported"},
		{"ALTER STATISTICS auto_20191128_14_47_22UTC SET OPTIONS (allow_gc=false)", false, "", []optDDL{{gcPackage: "auto_20191128_14_47_22UTC"}}, ""},
		{"ALTER STATISTICS auto_20191128_14_47_22UTC SET OPTIONS (allow_gc = true)", false, "", []optDDL{{gcPackage: "auto_20191128_14_47_22UTC", allowGC: true}}, ""},
		{`ALTER STATISTICS spanner."analyze_20191128_14_47_22UTC" SET OPTIONS (allow_gc = false)`, true, "", []optDDL{{gcPackage: "analyze_20191128_14_47_22UTC"}}, ""},
		{"ALTER STATISTICS p SET OPTIONS (allow_gc = maybe)", false, "", nil, "allow_gc takes true or false"},
		{"ALTER STATISTICS p SET OPTIONS (other = true)", false, "", nil, "Error parsing Spanner DDL statement"},
		{"ANALYZE", false, "", []optDDL{{analyze: true}}, ""},
		{"ANALYZE", true, "", []optDDL{{analyze: true}}, ""},
	} {
		fwd, acts, err := splitOptimizerDDL(c.stmt, c.pg)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("splitOptimizerDDL(%q): %v; want %q", c.stmt, err, c.err)
			}
			continue
		}
		if err != nil || fwd != c.forward || len(acts) != len(c.acts) {
			t.Errorf("splitOptimizerDDL(%q) = %q, %v, %v; want %q, %v", c.stmt, fwd, acts, err, c.forward, c.acts)
			continue
		}
		for k := range acts {
			if acts[k] != c.acts[k] {
				t.Errorf("splitOptimizerDDL(%q) act %d = %+v; want %+v", c.stmt, k, acts[k], c.acts[k])
			}
		}
	}
}

func TestOptimizerDDL2369(t *testing.T) {
	o := &dbOptimizer{Version: 6, Package: "auto_20191128_14_47_22UTC"}
	got := optimizerDDL("projects/p/instances/i/databases/db", false, o, []string{"ALTER DATABASE db SET OPTIONS (version_retention_period = '2d')", "CREATE TABLE T"})
	if want := "ALTER DATABASE db SET OPTIONS (optimizer_statistics_package = 'auto_20191128_14_47_22UTC', optimizer_version = 6, version_retention_period = '2d')"; got[0] != want || len(got) != 2 {
		t.Errorf("merged: %q; want %q", got, want)
	}
	got = optimizerDDL("projects/p/instances/i/databases/db", false, &dbOptimizer{Version: 6}, []string{"CREATE TABLE T"})
	if got[0] != "ALTER DATABASE db SET OPTIONS (optimizer_version = 6)" || got[1] != "CREATE TABLE T" {
		t.Errorf("added: %q", got)
	}
	got = optimizerDDL("projects/p/instances/i/databases/db", true, o, []string{"CREATE TABLE t"})
	if len(got) != 3 || got[1] != `ALTER DATABASE db SET "spanner.optimizer_version" = 6` ||
		got[2] != `ALTER DATABASE db SET "spanner.optimizer_statistics_package" = 'auto_20191128_14_47_22UTC'` {
		t.Errorf("PostgreSQL: %q", got)
	}
	// what GetDatabaseDdl lists runs again (a restore)
	_, _, acts, err := splitDDL(got, true)
	if err != nil || len(acts[1]) != 1 || acts[1][0].version != 6 || acts[2][0].pkg != "auto_20191128_14_47_22UTC" {
		t.Errorf("PostgreSQL round trip: %v %v", acts, err)
	}
}

func TestOptimizerViews2369(t *testing.T) {
	s := &Instances{now: func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }}
	o := &dbOptimizer{Version: 6, Since: time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)}
	got := s.optimizerViews("SELECT * FROM SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS WHERE IS_DEFAULT", false, o)
	if !strings.HasPrefix(got, "SELECT * FROM (SELECT 1 AS VERSION, DATE '2019-06-18' AS RELEASE_DATE, FALSE AS IS_DEFAULT UNION ALL SELECT 2, ") ||
		!strings.Contains(got, "SELECT 8, DATE '2024-10-28', TRUE UNION ALL SELECT 9, DATE '2026-07-21', FALSE) AS supported_optimizer_versions WHERE IS_DEFAULT") {
		t.Errorf("SUPPORTED_OPTIMIZER_VERSIONS: %s", got)
	}
	got = s.optimizerViews("SELECT s.OPTION_VALUE FROM INFORMATION_SCHEMA.DATABASE_OPTIONS s WHERE s.OPTION_NAME = 'optimizer_version'", false, o)
	if got != "SELECT s.OPTION_VALUE FROM (SELECT * FROM INFORMATION_SCHEMA.DATABASE_OPTIONS UNION ALL SELECT '', '', 'optimizer_version', 'INT64', '6') s WHERE s.OPTION_NAME = 'optimizer_version'" {
		t.Errorf("DATABASE_OPTIONS: %s", got)
	}
	// no optimizer option: the engine's view
	if got := s.optimizerViews("SELECT * FROM INFORMATION_SCHEMA.DATABASE_OPTIONS", false, &dbOptimizer{}); got != "SELECT * FROM INFORMATION_SCHEMA.DATABASE_OPTIONS" {
		t.Errorf("DATABASE_OPTIONS with no optimizer option: %s", got)
	}
	got = s.optimizerViews("select package_name, allow_gc from information_schema.spanner_statistics", true, o)
	if got != "select package_name, allow_gc from (SELECT * FROM information_schema.spanner_statistics UNION ALL SELECT CAST('' AS character varying), CAST('public' AS character varying), CAST('auto_20261129_00_00_00UTC' AS character varying), CAST('YES' AS character varying)) AS spanner_statistics" {
		t.Errorf("spanner_statistics: %s", got)
	}
	// a string that names a view is left
	if got := s.optimizerViews("SELECT 'SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS'", false, o); got != "SELECT 'SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS'" {
		t.Errorf("a string: %s", got)
	}
}

func TestPrepareQueryPrecedence2369(t *testing.T) {
	s := &Instances{now: func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }, optimizers: map[string]*dbOptimizer{}}
	db := "projects/p/instances/i/databases/db"
	s.optimizers[db] = &dbOptimizer{Version: 6, Since: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
		AllowGC: map[string]bool{"auto_20261123_00_00_00UTC": false}}
	ctx := context.Background()
	run := func(sql, opt, pkg string) (optimizerInEffect, string, error) {
		r, eff, err := s.prepareQuery(ctx, &spannerpb.ExecuteSqlRequest{Session: db + "/sessions/x", Sql: sql,
			QueryMode:    spannerpb.ExecuteSqlRequest_PROFILE,
			QueryOptions: &spannerpb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: opt, OptimizerStatisticsPackage: pkg}})
		return eff, r.GetSql(), err
	}
	for _, c := range []struct{ sql, opt, want string }{
		{"SELECT 1", "", "6"},                         // the database option
		{"SELECT 1", "7", "7"},                        // the query option over it
		{"@{OPTIMIZER_VERSION=5} SELECT 1", "7", "5"}, // the hint over both
		{"@{OPTIMIZER_VERSION=latest_version} SELECT 1", "", "9"},
	} {
		eff, sql, err := run(c.sql, c.opt, "")
		if err != nil || eff.version != c.want || sql != strings.TrimPrefix(strings.TrimPrefix(c.sql, "@{OPTIMIZER_VERSION=5}"), "@{OPTIMIZER_VERSION=latest_version}") {
			t.Errorf("%q with option %q: %+v %q %v; want version %s", c.sql, c.opt, eff, sql, err, c.want)
		}
	}
	if _, _, err := run("@{OPTIMIZER_VERSION=10} SELECT 1", "7", ""); status.Code(err) != codes.InvalidArgument {
		t.Errorf("hint 10: %v", err)
	}
	// packages: the latest by default; an exempt one by name; a
	// collectable or unknown one refused
	if eff, _, err := run("SELECT 1", "", ""); err != nil || eff.pkg != "auto_20261129_00_00_00UTC" {
		t.Errorf("default package: %+v %v", eff, err)
	}
	if eff, _, err := run("SELECT 1", "", "auto_20261123_00_00_00UTC"); err != nil || eff.pkg != "auto_20261123_00_00_00UTC" {
		t.Errorf("exempt package: %+v %v", eff, err)
	}
	if eff, _, err := run("@{OPTIMIZER_STATISTICS_PACKAGE=latest} SELECT 1", "", "auto_20261123_00_00_00UTC"); err != nil || eff.pkg != "auto_20261129_00_00_00UTC" {
		t.Errorf("hint latest over the option: %+v %v", eff, err)
	}
	for _, p := range []string{"auto_20261126_00_00_00UTC", "nope"} {
		if _, _, err := run("SELECT 1", "", p); status.Code(err) != codes.InvalidArgument {
			t.Errorf("package %s: %v; want INVALID_ARGUMENT", p, err)
		}
	}
}
