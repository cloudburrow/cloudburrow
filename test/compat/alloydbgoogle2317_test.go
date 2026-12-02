//go:build compat

package compat

// AlloyDB's own extensions (#2317), whose source Google does not publish:
// CloudBurrow's alloydb_scann, google_columnar_engine, google_db_advisor
// and bigquery_fdw, at the versions Google's extensions page lists
// (docs.cloud.google.com/alloydb/docs/reference/extensions, re-read
// 2026-12-01), each through the SQL its pages document; and round 2's
// google_plan_management (alloydbqpm2317_test.go), parameterized_views
// (alloydbpsv2317_test.go) and external_search_fdw
// (alloydbsearch2317_test.go). TestAlloyDBExtensionsPostgres14
// to 18 (alloydbpostgis2310_test.go) run alloyDBCheckGoogleExtensions on
// each version's primary, whose google_columnar_engine.enabled flag is on,
// as their 2317 subtest.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/bigquery"
	"github.com/jackc/pgx/v5"
	"google.golang.org/api/option"
)

// envAlloyDBBigQuery is the alloydb shard's name for the instance's
// BigQuery, so the BigQuery suites do not run there a second time.
const envAlloyDBBigQuery = "CLOUDBURROW_TEST_ALLOYDB_BIGQUERY"

// alloyDBGoogleExtWant is each built extension's version on version (no
// google_columnar_engine on 14: "Columnar engine is not supported on
// PostgreSQL 14"; 10.5 on 15, 10.6 on 16 and later).
func alloyDBGoogleExtWant(version alloydbpb.DatabaseVersion) map[string]string {
	want := map[string]string{"alloydb_scann": "0.1.3", "google_db_advisor": "1.1", "bigquery_fdw": "1.1", "google_columnar_engine": "10.6"}
	switch version {
	case alloydbpb.DatabaseVersion_POSTGRES_14:
		want["google_columnar_engine"] = "none"
	case alloydbpb.DatabaseVersion_POSTGRES_15:
		want["google_columnar_engine"] = "10.5"
	}
	return want
}

// alloyDBCheckGoogleExtensions checks, on a primary of version (pg,
// connected as postgres; primary, its name), the extensions' versions,
// that a user the official client makes with alloydbsuperuser creates
// each, and then, as that user: a ScaNN index (AUTO and MANUAL modes,
// Google's build errors, pg_stat_ann_indexes, the index used by a nearest
// neighbour search, scann_index_maintenance, a partitioned parent's
// refusal); the columnar engine (google_columnar_engine_add, the plan's
// columnar scan with its Seq Scan never executed, the same sum,
// g_columnar_relations and g_columnar_columns, google_columnar_engine_drop);
// the index advisor's recommendation for a filtered workload and its
// views; and a foreign table over a table the official BigQuery client
// made in the instance's BigQuery, with a filter sent to BigQuery.
func alloyDBCheckGoogleExtensions(ctx context.Context, t *testing.T, h *Harness, pg *pgx.Conn, primary string, version alloydbpb.DatabaseVersion) {
	want := alloyDBGoogleExtWant(version)
	for ext, v := range want {
		if got := alloyDBScalar(ctx, t, pg, "SELECT coalesce(max(default_version), 'none') FROM pg_available_extensions WHERE name = '"+ext+"'"); got != v {
			t.Errorf("%s: pg_available_extensions: %s %s, want %s", version, ext, got, v)
		}
	}

	c := alloyDBClients(t, h)["grpc"]
	cluster := primary[:strings.LastIndex(primary, "/instances/")]
	if _, err := c.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: cluster, UserId: "goog", User: &alloydbpb.User{
		UserType: alloydbpb.User_ALLOYDB_BUILT_IN, Password: "goog-pw", DatabaseRoles: []string{"alloydbsuperuser"}}}); err != nil {
		t.Fatal(err)
	}
	member := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary, "goog", "goog-pw")
	defer member.Close(ctx)
	alloyDBExec(ctx, t, member, "CREATE SCHEMA goog", "SET search_path = goog, public")
	for ext, v := range want {
		if v == "none" {
			if _, err := member.Exec(ctx, "CREATE EXTENSION "+ext); err == nil {
				t.Errorf("%s: CREATE EXTENSION %s made it", version, ext)
			}
			continue
		}
		alloyDBExec(ctx, t, member, "CREATE EXTENSION IF NOT EXISTS "+ext+" CASCADE")
		if got := alloyDBScalar(ctx, t, pg, "SELECT extversion || ' ' || extowner::regrole::text FROM pg_extension WHERE extname = '"+ext+"'"); got != v+" goog" {
			t.Errorf("%s: CREATE EXTENSION %s by alloydbsuperuser's member made %s, want %s goog", version, ext, got, v)
		}
	}

	t.Run("alloydb_scann", func(t *testing.T) { alloyDBCheckScaNN(ctx, t, member) })
	// Round 3 (alloydbgoogle2317c_test.go).
	t.Run("alloydb_scann_maintenance", func(t *testing.T) { alloyDBCheckScaNNMaintenance(ctx, t, member) })
	if want["google_columnar_engine"] != "none" {
		t.Run("google_columnar_engine", func(t *testing.T) { alloyDBCheckColumnar(ctx, t, member) })
		t.Run("google_columnar_engine_3", func(t *testing.T) { alloyDBCheckColumnar3(ctx, t, member, version) })
	}
	t.Run("google_db_advisor", func(t *testing.T) { alloyDBCheckIndexAdvisor(ctx, t, member) })
	t.Run("google_db_advisor_3", func(t *testing.T) {
		alloyDBCheckIndexAdvisor3(ctx, t, member, want["google_columnar_engine"] != "none")
	})
	t.Run("bigquery_fdw", func(t *testing.T) { alloyDBCheckBigQueryFDW(ctx, t, h.For(t), member, primary) })
	// Round 2: query plan management and parameterized secure views,
	// whose flags alloyDBExtensionsPrimary turns on, as postgres.
	t.Run("google_plan_management", func(t *testing.T) { alloyDBCheckPlanManagement(ctx, t, pg, version) })
	t.Run("parameterized_views", func(t *testing.T) { alloyDBCheckParameterizedViews(ctx, t, h.For(t), pg, primary, version) })
	// And external_search_fdw (17 and 18) over a Solr on this machine, as
	// alloydbsuperuser's member.
	t.Run("external_search_fdw", func(t *testing.T) { alloyDBCheckExternalSearch(ctx, t, h.For(t), member, version) })
	// Round 4 (alloydbgoogle2317d_test.go): evaluate_query_recall, ScaNN's
	// filtered vector search, and vector_assist (17 and 18), whose flag
	// subtest updates the primary's flags, so it runs last.
	t.Run("vector_recall", func(t *testing.T) { alloyDBCheckVectorRecall(ctx, t, member) })
	t.Run("filtered_vector_search", func(t *testing.T) { alloyDBCheckFilteredVectorSearch(ctx, t, member) })
	t.Run("vector_assist", func(t *testing.T) {
		if version < alloydbpb.DatabaseVersion_POSTGRES_17 {
			if e := alloyDBExecErr(ctx, member, "CREATE EXTENSION vector_assist"); !strings.Contains(e, "vector_assist") {
				t.Errorf("%s: CREATE EXTENSION vector_assist: %q, want refused", version, e)
			}
			return
		}
		alloyDBCheckVectorAssist(ctx, t, h.For(t), member, primary)
	})
}

// alloyDBExecErr runs sql on pg and answers its error, "" when it ran.
func alloyDBExecErr(ctx context.Context, pg *pgx.Conn, sql string) string {
	if _, err := pg.Exec(ctx, sql); err != nil {
		return err.Error()
	}
	return ""
}

// alloyDBCheckScaNN: create-scann-index, tune-indexes and the ScaNN
// reference pages' errors, views and search.
func alloyDBCheckScaNN(ctx context.Context, t *testing.T, pg *pgx.Conn) {
	alloyDBExec(ctx, t, pg, "CREATE TABLE items (id int, embedding vector(3))")
	if e := alloyDBExecErr(ctx, pg, "CREATE INDEX empty ON items USING scann (embedding l2) WITH (num_leaves=5)"); !strings.Contains(e, `Cannot create ScaNN index "empty" for table "items", error: FAILED_PRECONDITION: Cannot create ScaNN index "empty" with empty table "items"`) {
		t.Errorf("a ScaNN index on an empty table: %s", e)
	}
	alloyDBExec(ctx, t, pg, "INSERT INTO items VALUES (1, '[1,1,1]')")
	if e := alloyDBExecErr(ctx, pg, "CREATE INDEX one ON items USING scann (embedding l2) WITH (num_leaves=5)"); !strings.Contains(e, `INVALID_ARGUMENT: Number of samples "1" must be larger than 1 and the number of leaves "5"`) {
		t.Errorf("a ScaNN index on one row: %s", e)
	}
	if e := alloyDBExecErr(ctx, pg, "CREATE INDEX bad ON items USING scann (embedding l2) WITH (mode='AUTO', num_leaves=5)"); !strings.Contains(e, `parameter "num_leaves" cannot be set with mode AUTO`) {
		t.Errorf("num_leaves in AUTO mode: %s", e)
	}
	alloyDBExec(ctx, t, pg, "INSERT INTO items SELECT i, ARRAY[(i % 97) / 97.0, (i % 89) / 89.0, (i % 83) / 83.0]::vector FROM generate_series(2, 12000) i", "ANALYZE items")
	if e := alloyDBExecErr(ctx, pg, "CREATE INDEX many ON items USING scann (embedding l2) WITH (num_leaves=20000)"); !strings.Contains(e, `INVALID_ARGUMENT: Number of rows (12000) must be larger than (20000).`) {
		t.Errorf("more leaves than rows: %s", e)
	}
	alloyDBExec(ctx, t, pg,
		"CREATE INDEX items_auto ON items USING scann (embedding cosine) WITH (mode='AUTO')",
		"CREATE INDEX items_l2 ON items USING scann (embedding l2) WITH (num_leaves=50, quantizer='SQ8')")
	if s := alloyDBScalar(ctx, t, pg, "SELECT string_agg(indexrelname || ' ' || indexconfig::text || ' ' || partitioncount, '; ' ORDER BY indexrelname) FROM pg_stat_ann_indexes WHERE relid = 'items'::regclass"); s !=
		"items_auto {num_leaves=110,max_num_levels=1,quantizer=SQ8} 110; items_l2 {num_leaves=50,max_num_levels=1,quantizer=SQ8} 50" {
		t.Errorf("pg_stat_ann_indexes: %s", s)
	}
	alloyDBExec(ctx, t, pg, "SET scann.num_leaves_to_search = 50")
	var plan string
	if err := pg.QueryRow(ctx, "EXPLAIN (COSTS off) SELECT id FROM items ORDER BY embedding <-> '[0.5,0.5,0.5]' LIMIT 5").Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if plan != "Limit" {
		t.Errorf("the plan's top: %s", plan)
	}
	rows, err := pg.Query(ctx, "EXPLAIN (COSTS off) SELECT id FROM items ORDER BY embedding <-> '[0.5,0.5,0.5]' LIMIT 5")
	if err != nil {
		t.Fatal(err)
	}
	lines, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	if !strings.Contains(strings.Join(lines, "\n"), "Index Scan using items_l2 on items") {
		t.Errorf("a nearest neighbour search does not use the ScaNN index:\n%s", strings.Join(lines, "\n"))
	}
	// With every leaf searched, the nearest is the row's own vector.
	if s := alloyDBScalar(ctx, t, pg, "SELECT (embedding <-> (SELECT embedding FROM items WHERE id = 500))::text FROM items ORDER BY embedding <-> (SELECT embedding FROM items WHERE id = 500) LIMIT 1"); s != "0" {
		t.Errorf("the nearest neighbour of row 500 is at %s, want 0", s)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM (SELECT id FROM items ORDER BY embedding <=> '[0.2,0.4,0.6]' LIMIT 10) s"); s != "10" {
		t.Errorf("a cosine search answered %s rows, want 10", s)
	}
	alloyDBExec(ctx, t, pg, "SELECT scann_index_maintenance('items_l2')")
	if s := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pg_stat_ann_index_creation WHERE indexrelname IN ('items_auto', 'items_l2') AND index_rows_at_creation_time = 12000"); s != "2" {
		t.Errorf("pg_stat_ann_index_creation has %s of the two indexes", s)
	}
	alloyDBExec(ctx, t, pg, "CREATE TABLE parts (id int, embedding vector(3)) PARTITION BY RANGE (id)")
	if e := alloyDBExecErr(ctx, pg, "CREATE INDEX ON parts USING scann (embedding l2) WITH (num_leaves=5)"); !strings.Contains(e, "for parent partition table \"parts\". Create ScaNN indexes on the child tables instead") {
		t.Errorf("a ScaNN index on a partitioned parent: %s", e)
	}
}

// alloyDBCheckColumnar: columnar-engine's manual columns, the plan
// Google's "Verify columnar engine usage" shows, and its views.
func alloyDBCheckColumnar(ctx context.Context, t *testing.T, pg *pgx.Conn) {
	alloyDBExec(ctx, t, pg, "CREATE TABLE lineitem (id int, qty int, price numeric)",
		"INSERT INTO lineitem SELECT i, i % 50, i * 1.5 FROM generate_series(1, 20000) i", "ANALYZE lineitem")
	before := alloyDBScalar(ctx, t, pg, "SELECT sum(price)::text FROM lineitem WHERE qty < 10")
	if s := alloyDBScalar(ctx, t, pg, "SELECT google_columnar_engine_add(relation => 'goog.lineitem', columns => 'qty,price')::text"); s != "0" {
		t.Errorf("google_columnar_engine_add: %s", s)
	}
	rows, err := pg.Query(ctx, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF, BUFFERS OFF) SELECT sum(price) FROM lineitem WHERE qty < 10")
	if err != nil {
		t.Fatal(err)
	}
	lines, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	plan := strings.Join(lines, "\n")
	for _, w := range []string{"->  Append (actual rows=4000", "->  Custom Scan (columnar scan) on lineitem (actual rows=4000", "Rows Removed by Columnar Filter: 16000",
		"Columnar cache search mode: columnar filter only", "->  Seq Scan on lineitem (never executed)"} {
		if !strings.Contains(plan, w) {
			t.Errorf("the columnar plan has no %q:\n%s", w, plan)
		}
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT sum(price)::text FROM lineitem WHERE qty < 10"); s != before {
		t.Errorf("the columnar scan's sum %s, the heap's %s", s, before)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT relation_name || ' ' || status FROM g_columnar_relations WHERE relation_name = 'lineitem'"); s != "lineitem Usable" {
		t.Errorf("g_columnar_relations: %s", s)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT string_agg(column_name, ',' ORDER BY column_name) FROM g_columnar_columns WHERE relation_name = 'lineitem'"); s != "price,qty" {
		t.Errorf("g_columnar_columns: %s", s)
	}
	alloyDBExec(ctx, t, pg, "SELECT google_columnar_engine_drop(relation => 'goog.lineitem')")
	if s := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM g_columnar_columns WHERE relation_name = 'lineitem'"); s != "0" {
		t.Errorf("g_columnar_columns after google_columnar_engine_drop: %s", s)
	}
}

// alloyDBCheckIndexAdvisor: use-index-advisor's recommendation for a
// workload that filters a table on one column, and its views.
func alloyDBCheckIndexAdvisor(ctx context.Context, t *testing.T, pg *pgx.Conn) {
	// The workload starts here: the primary's earlier statements (#2302 to
	// #2315's) would fill top_k_slowest_statements.
	alloyDBExec(ctx, t, pg, "SELECT google_db_advisor_reset()")
	alloyDBExec(ctx, t, pg, "CREATE TABLE students (id int, age int, grade int, name text)",
		"INSERT INTO students SELECT i, i % 80, i % 12, 'n' || i FROM generate_series(1, 20000) i", "ANALYZE students")
	for i := 0; i < 3; i++ {
		alloyDBScalar(ctx, t, pg, fmt.Sprintf("SELECT count(*)::text FROM students WHERE age = %d", i+5))
	}
	rows, err := pg.Query(ctx, "SELECT index, estimated_storage_size_in_mb FROM google_db_advisor_recommend_indexes()")
	if err != nil {
		t.Fatal(err)
	}
	type rec struct {
		Index string
		MB    int64
	}
	recs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[rec])
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range recs {
		found = found || r.Index == `CREATE INDEX ON "goog"."students"("age")`
	}
	if !found {
		t.Errorf("google_db_advisor_recommend_indexes: %+v, want CREATE INDEX ON \"goog\".\"students\"(\"age\"); the workload: %s", recs,
			alloyDBScalar(ctx, t, pg, "SELECT coalesce(string_agg(query || ' x' || execution_count, ' | '), 'none') FROM google_db_advisor_workload_statements"))
	}
	if s := alloyDBScalar(ctx, t, pg, `SELECT count(*)::text FROM google_db_advisor_recommended_indexes WHERE index = 'CREATE INDEX ON "goog"."students"("age")'`); s != "1" {
		t.Errorf("google_db_advisor_recommended_indexes has the index %s times", s)
	}
	if s := alloyDBScalar(ctx, t, pg, `SELECT count(*)::text FROM google_db_advisor_workload_report r JOIN google_db_advisor_workload_statements s USING (query_id) WHERE s.query LIKE '%students WHERE age%'`); s == "0" {
		t.Error("google_db_advisor_workload_report has no row for the workload's statement")
	}
	alloyDBExec(ctx, t, pg, "SELECT google_db_advisor_reset()")
	if s := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM google_db_advisor_recommended_indexes"); s != "0" {
		t.Errorf("google_db_advisor_recommended_indexes after google_db_advisor_reset: %s rows", s)
	}
}

// alloyDBCheckBigQueryFDW: configure-access-real-time-data's server, user
// mapping and foreign table over a table of the instance's BigQuery,
// which the official client makes and fills.
func alloyDBCheckBigQueryFDW(ctx context.Context, t *testing.T, h *Harness, pg *pgx.Conn, primary string) {
	endpoint := runShardEndpoint(h, envAlloyDBBigQuery, EnvBigQuery)
	project := strings.TrimSpace(os.Getenv(EnvBigQueryProject))
	if project == "" {
		t.Skipf("%s is not set: BigQuery serves the instance's project", EnvBigQueryProject)
	}
	bq, err := bigquery.NewClient(ctx, project, option.WithEndpoint(endpoint), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer bq.Close()
	ds := bq.Dataset(strings.ReplaceAll("fdw_"+h.Project(), "-", "_"))
	if err := ds.Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ds.DeleteWithContents(context.Background()) })
	q := bq.Query("CREATE TABLE `" + project + "." + ds.DatasetID + ".employees` AS SELECT * FROM UNNEST([" +
		"STRUCT(1 AS employeeID, 'Ada' AS name, 'eng' AS dept, TIMESTAMP '2024-01-02 03:04:05+00' AS hired, 120000.5 AS salary, [0.5, 1.5] AS v)," +
		"STRUCT(2, 'Bob', 'ops', TIMESTAMP '2023-06-01 00:00:00+00', 90000.0, [1.0, 2.0])," +
		"STRUCT(3, 'Cy\\tz', 'eng', NULL, 100000.0, [2.0, 3.0])])")
	q.Location = "US"
	if j, err := q.Run(ctx); err != nil {
		t.Fatal(err)
	} else if st, err := j.Wait(ctx); err != nil || st.Err() != nil {
		t.Fatalf("CREATE TABLE: %v %v", err, st.Err())
	}
	alloyDBExec(ctx, t, pg,
		"CREATE SERVER bq_server FOREIGN DATA WRAPPER bigquery_fdw OPTIONS (runtime_project '"+project+"')",
		"CREATE USER MAPPING FOR goog SERVER bq_server",
		`CREATE FOREIGN TABLE employees ("employeeID" bigint, name text, dept varchar, hired timestamptz, salary float8, v vector(2))
		   SERVER bq_server OPTIONS (project '`+project+`', dataset '`+ds.DatasetID+`', table 'employees')`)
	if e := alloyDBExecErr(ctx, pg, "CREATE SERVER bq_bad FOREIGN DATA WRAPPER bigquery_fdw OPTIONS (location 'US')"); !strings.Contains(e, `invalid option "location"`) {
		t.Errorf("a server option bigquery_fdw does not take: %s", e)
	}
	if s := alloyDBScalar(ctx, t, pg, `SELECT string_agg("employeeID" || ':' || name || ':' || coalesce(hired::text, '-') || ':' || salary, ' | ' ORDER BY "employeeID") FROM employees`); s !=
		"1:Ada:2024-01-02 03:04:05+00:120000.5 | 2:Bob:2023-06-01 00:00:00+00:90000 | 3:Cy\tz:-:100000" {
		t.Errorf("the foreign table's rows: %q", s)
	}
	if s := alloyDBScalar(ctx, t, pg, `SELECT string_agg(name, ',' ORDER BY name) FROM employees WHERE dept = 'eng' AND salary > 100000`); s != "Ada" {
		t.Errorf("a filtered scan: %s", s)
	}
	rows, err := pg.Query(ctx, `EXPLAIN (VERBOSE, COSTS off) SELECT name FROM employees WHERE dept = 'eng'`)
	if err != nil {
		t.Fatal(err)
	}
	lines, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	if plan := strings.Join(lines, "\n"); !strings.Contains(plan, "Foreign Scan on goog.employees") || !strings.Contains(plan, "WHERE (`dept` = 'eng')") {
		t.Errorf("the filter is not sent to BigQuery:\n%s", plan)
	}
	if e := alloyDBExecErr(ctx, pg, "SELECT v FROM employees"); !strings.Contains(e, "bigquery_fdw.enable_vector_downcasting") {
		t.Errorf("a vector column without bigquery_fdw.enable_vector_downcasting: %s", e)
	}
	alloyDBExec(ctx, t, pg, "SET bigquery_fdw.enable_vector_downcasting = on")
	if s := alloyDBScalar(ctx, t, pg, `SELECT v::text FROM employees WHERE "employeeID" = 2`); s != "[1,2]" {
		t.Errorf("an ARRAY<FLOAT64> as a vector: %s", s)
	}
	alloyDBExec(ctx, t, pg, `CREATE FOREIGN TABLE missing (a int) SERVER bq_server OPTIONS (project '`+project+`', dataset '`+ds.DatasetID+`', table 'missing')`)
	if e := alloyDBExecErr(ctx, pg, "SELECT * FROM missing"); !strings.Contains(e, "missing") || !strings.Contains(strings.ToLower(e), "not found") {
		t.Errorf("a foreign table over no BigQuery table: %s", e)
	}
	if e := alloyDBExecErr(ctx, pg, "INSERT INTO employees (\"employeeID\") VALUES (9)"); !strings.Contains(e, "cannot insert into foreign table") {
		t.Errorf("an INSERT into the read-only foreign table: %s", e)
	}
}
