//go:build compat

package compat

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLVectorIndex2460 (#2460): Cloud SQL for MySQL's vector
// indexes, as docs.cloud.google.com/sql/docs/mysql/create-manage-vector-indexes,
// vector-search, search-filter-vector-embeddings and flags give them (read
// 2026-12-03). The official sqladmin client is refused the
// cloudsql_vector_* flags outside the flags page's ranges and creates a
// MySQL 8.0 instance with them; gcloud lists their ranges and describes
// them. Through the official Go connector, CREATE VECTOR INDEX is refused
// below 1,000 embeddings, for NUM_LEAVES above the row count, for a
// VARBINARY primary key and for a second index on the table; at 1,000
// rows it is made, information_schema.innodb_vector_indexes and
// innodb_all_vector_indexes show it with Google's columns, approx_distance
// returns the nearest neighbours computed here, DROP INDEX drops it, and
// ALTER TABLE ... ADD VECTOR INDEX makes it again. A second vector column
// in a later statement is refused. Turned off and on again, which
// restarts the server on its data directory, the flag makes the index
// procedure again.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.flags.list
func TestCloudSQLMySQLVectorIndex2460(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	g := newGcloudSession(t, h)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)

	// The flags' ranges.
	out := g.must("sql", "flags", "list", "--database-version=MYSQL_8_0", "--filter=name~cloudsql_vector", "--format=csv[no-heading](name,minValue,maxValue)")
	for _, want := range []string{"cloudsql_vector_max_mem_size,1073741824,", "cloudsql_vector_iterative_filtering_max_neighbors,10,1000", "cloudsql_vector_iterative_filtering,,"} {
		if !strings.Contains(out, want) {
			t.Errorf("gcloud sql flags list = %q, want a line %q", out, want)
		}
	}
	for _, f := range []sqladmin.DatabaseFlags{{Name: "cloudsql_vector_iterative_filtering_max_neighbors", Value: "9"},
		{Name: "cloudsql_vector_iterative_filtering_max_neighbors", Value: "1001"},
		{Name: "cloudsql_vector_max_mem_size", Value: "1073741823"},
		{Name: "cloudsql_vector_iterative_filtering", Value: "maybe"}} {
		_, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "myvecix-bad-" + sfx, DatabaseVersion: "MYSQL_8_0",
			Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
				DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}, &f}}}).Do()
		wantHTTP(t, f.Name+"="+f.Value, err, http.StatusBadRequest)
	}

	name := "myvecix-" + sfx
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0",
		Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"},
				{Name: "cloudsql_vector_max_mem_size", Value: "1073741824"},
				{Name: "cloudsql_vector_iterative_filtering", Value: "on"},
				{Name: "cloudsql_vector_iterative_filtering_max_neighbors", Value: "600"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQLOp(t, svc, project, d)
		}
	})
	waitSQLOp(t, svc, project, op)
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	if out := g.must("sql", "instances", "describe", name, "--project", project, "--format=json(settings.databaseFlags)"); !strings.Contains(out, "cloudsql_vector_iterative_filtering_max_neighbors") || !strings.Contains(out, "600") {
		t.Errorf("gcloud describe's flags = %q", out)
	}

	drv := "cloudsql-myvecix-" + sfx
	cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/", drv, in.ConnectionName))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	exec := func(q string, args ...any) error {
		t.Helper()
		_, err := db.ExecContext(ctx, q, args...)
		return err
	}
	wantErr := func(what string, err error, sub string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), sub) {
			t.Errorf("%s: %v, want an error with %q", what, err, sub)
		}
	}
	for _, q := range []string{"CREATE DATABASE vec", "USE vec",
		"CREATE TABLE books (id INT PRIMARY KEY, title VARCHAR(64), embedding VECTOR(4) USING VARBINARY)"} {
		if err := exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	vec := func(i int) []float32 {
		return []float32{float32(i % 7), float32(i % 11), float32(i % 13), float32(i) / 100}
	}
	insert := func(lo, hi int) {
		t.Helper()
		var parts []string
		var args []any
		for i := lo; i < hi; i++ {
			parts = append(parts, "(?, ?, string_to_vector(?))")
			args = append(args, i, fmt.Sprint("book ", i), vecString(vec(i)))
		}
		if err := exec("INSERT INTO books (id, title, embedding) VALUES "+strings.Join(parts, ","), args...); err != nil {
			t.Fatalf("insert %d..%d: %v", lo, hi, err)
		}
	}
	for lo := 1; lo < 1000; lo += 333 {
		insert(lo, lo+333)
	}
	// 999 embeddings and a NULL one: "at least 1,000 rows" with non-NULL
	// embeddings.
	if err := exec("INSERT INTO books (id, title) VALUES (5000, 'no embedding')"); err != nil {
		t.Fatal(err)
	}
	wantErr("CREATE VECTOR INDEX at 999 embeddings", exec("CREATE VECTOR INDEX books_idx ON vec.books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED"), "at least 1000 rows")
	wantErr("CREATE VECTOR INDEX without DISTANCE_MEASURE", exec("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN"), "DISTANCE_MEASURE")
	insert(1000, 1001)
	if err := exec("DELETE FROM books WHERE id = 5000"); err != nil {
		t.Fatal(err)
	}
	wantErr("NUM_LEAVES above the row count", exec("CREATE VECTOR INDEX books_idx ON books(embedding) DISTANCE_MEASURE = L2_SQUARED NUM_LEAVES = 1001"), "NUM_LEAVES")
	wantErr("a vector index on a column that is not a vector", exec("CREATE VECTOR INDEX books_idx ON books(title) DISTANCE_MEASURE = L2_SQUARED"), "not a vector embedding column")
	if err := exec("CREATE VECTOR INDEX books_idx ON vec.books(embedding) USING SCANN QUANTIZER = SQ8 DISTANCE_MEASURE = L2_SQUARED NUM_LEAVES = 20"); err != nil {
		t.Fatalf("CREATE VECTOR INDEX at 1000 embeddings: %v", err)
	}
	wantErr("a second vector index", exec("CREATE VECTOR INDEX books_idx2 ON books(embedding) DISTANCE_MEASURE = COSINE"), "one vector index per table")
	wantErr("a second vector column", exec("ALTER TABLE books ADD COLUMN embedding2 VECTOR(4) USING VARBINARY"), "Error 3822")

	// The views.
	type row struct {
		index, table, typ, measure, status, state string
		dim, leaves, toSearch, queries, mutations int64
		tree                                      int64
	}
	views := func(view string) []row {
		t.Helper()
		rs, err := db.QueryContext(ctx, "SELECT INDEX_NAME, TABLE_NAME, INDEX_TYPE, DIMENSION, DIST_MEASURE, STATUS, STATE, NUM_LEAVES, NUM_LEAVES_TO_SEARCH, QUERIES, MUTATIONS, TREE_MEMORY FROM information_schema."+view)
		if err != nil {
			t.Fatalf("%s: %v", view, err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.index, &r.table, &r.typ, &r.dim, &r.measure, &r.status, &r.state, &r.leaves, &r.toSearch, &r.queries, &r.mutations, &r.tree); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	if got := views("innodb_vector_indexes"); len(got) != 1 || got[0].index != "books_idx" || got[0].table != "vec.books" || got[0].typ != "TREE_SQ" || got[0].dim != 4 ||
		got[0].measure != "L2_SQUARED" || got[0].status != "Ready" || got[0].state != "INDEX_READY_TO_USE" || got[0].leaves != 20 || got[0].toSearch != 20 || got[0].tree != 20*4*4*2 {
		t.Errorf("innodb_vector_indexes = %+v", got)
	}
	// #2471: innodb_all_vector_indexes has Google's own columns: id (as
	// innodb_indexes.index_id), table_id, sub_table_id, state, corrupted
	// and config, whose values are marked C (user-specified), G
	// (generated) or D (static default).
	allIndexes := func(index string) (cols []string, cfg map[string]map[string]any) {
		t.Helper()
		var wantID, wantTable int64
		if err := db.QueryRowContext(ctx, "SELECT i.INDEX_ID, t.TABLE_ID FROM information_schema.INNODB_INDEXES i JOIN information_schema.INNODB_TABLES t ON t.TABLE_ID = i.TABLE_ID WHERE t.NAME = 'vec/books' AND i.NAME = ?", index).
			Scan(&wantID, &wantTable); err != nil {
			t.Fatalf("innodb_indexes: %v", err)
		}
		rs, err := db.QueryContext(ctx, "SELECT * FROM information_schema.innodb_all_vector_indexes")
		if err != nil {
			t.Fatalf("innodb_all_vector_indexes: %v", err)
		}
		defer rs.Close()
		cols, _ = rs.Columns()
		n := 0
		for rs.Next() {
			var id, table, sub, corrupted int64
			var state, config string
			if err := rs.Scan(&id, &table, &sub, &state, &corrupted, &config); err != nil {
				t.Fatal(err)
			}
			if id != wantID || table != wantTable || state != "INDEX_READY_TO_USE" || corrupted != 0 {
				t.Errorf("innodb_all_vector_indexes = %d %d %d %s %d, want id %d, table_id %d", id, table, sub, state, corrupted, wantID, wantTable)
			}
			if err := json.Unmarshal([]byte(config), &cfg); err != nil {
				t.Errorf("innodb_all_vector_indexes.config %q: %v", config, err)
			}
			n++
		}
		if n != 1 {
			t.Errorf("innodb_all_vector_indexes has %d rows, want 1", n)
		}
		return cols, cfg
	}
	cols, cfg := allIndexes("books_idx")
	if strings.Join(cols, ",") != "id,table_id,sub_table_id,state,corrupted,config" {
		t.Errorf("innodb_all_vector_indexes columns = %v", cols)
	}
	if fmt.Sprint(cfg["DISTANCE_MEASURE"]) != "map[source:C value:L2_SQUARED]" || fmt.Sprint(cfg["NUM_LEAVES"]) != "map[source:C value:20]" ||
		fmt.Sprint(cfg["INDEX_TYPE"]) != "map[source:D value:TREE_SQ]" || fmt.Sprint(cfg["NUM_LEAVES_TO_SEARCH"]) != "map[source:G value:20]" {
		t.Errorf("innodb_all_vector_indexes.config = %v", cfg)
	}

	// Nearest neighbours with the index.
	q := []float32{3, 5, 7, 4}
	type hit struct {
		id int
		d  float64
	}
	var want []hit
	for i := 1; i <= 1000; i++ {
		var d float64
		for k, x := range vec(i) {
			d += float64(x-q[k]) * float64(x-q[k])
		}
		want = append(want, hit{i, d})
	}
	sort.SliceStable(want, func(a, b int) bool {
		if want[a].d != want[b].d {
			return want[a].d < want[b].d
		}
		return want[a].id < want[b].id
	})
	rs, err := db.QueryContext(ctx, "SELECT id, approx_distance(embedding, string_to_vector(?), 'distance_measure=l2_squared') AS d FROM books ORDER BY d, id LIMIT 5", vecString(q))
	if err != nil {
		t.Fatal(err)
	}
	var got []hit
	for rs.Next() {
		var h hit
		if err := rs.Scan(&h.id, &h.d); err != nil {
			t.Fatal(err)
		}
		got = append(got, h)
	}
	_ = rs.Close()
	if len(got) != 5 {
		t.Fatalf("approx_distance's nearest neighbours: %v", got)
	}
	for i := range got {
		if got[i].id != want[i].id || got[i].d-want[i].d > 1e-4 || want[i].d-got[i].d > 1e-4 {
			t.Errorf("neighbour %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// DROP INDEX drops it; ALTER TABLE ... ADD VECTOR INDEX makes it again.
	if err := exec("DROP INDEX books_idx ON books"); err != nil {
		t.Fatal(err)
	}
	if got := views("innodb_vector_indexes"); len(got) != 0 {
		t.Errorf("innodb_vector_indexes after DROP INDEX = %+v", got)
	}
	if err := exec("ALTER TABLE books ADD VECTOR INDEX books_cos(embedding) USING SCANN DISTANCE_MEASURE = cosine"); err != nil {
		t.Fatalf("ALTER TABLE ... ADD VECTOR INDEX: %v", err)
	}
	if got := views("innodb_vector_indexes"); len(got) != 1 || got[0].index != "books_cos" || got[0].measure != "COSINE" || got[0].leaves < 1 || got[0].leaves > 1000 {
		t.Errorf("innodb_vector_indexes after ADD VECTOR INDEX = %+v", got)
	}
	if _, cfg := allIndexes("books_cos"); fmt.Sprint(cfg["DISTANCE_MEASURE"]) != "map[source:C value:COSINE]" || fmt.Sprint(cfg["NUM_LEAVES"]["source"]) != "G" {
		t.Errorf("innodb_all_vector_indexes.config without NUM_LEAVES = %v", cfg)
	}
	if err := exec("ALTER TABLE books DROP INDEX books_cos"); err != nil {
		t.Fatal(err)
	}

	// The primary key's types.
	if err := exec("CREATE TABLE bin_pk (id VARBINARY(16) PRIMARY KEY, e VECTOR(2) USING VARBINARY)"); err != nil {
		t.Fatal(err)
	}
	wantErr("a VARBINARY primary key", exec("CREATE VECTOR INDEX bin_idx ON bin_pk(e) DISTANCE_MEASURE = COSINE"), "primary key")

	// The flag turned on for a data directory that exists: off, then on
	// again, restarts the server on its data directory, whose start makes
	// the functions, the views and the index procedure again.
	for _, v := range []string{"off", "on"} {
		pop, err := svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: v}}}}).Do()
		if err != nil {
			t.Fatalf("cloudsql_vector=%s: %v", v, err)
		}
		waitSQLOp(t, svc, project, pop)
		again, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/vec", drv, in.ConnectionName))
		if err != nil {
			t.Fatal(err)
		}
		again.SetMaxOpenConns(1)
		defer again.Close()
		db = again
		var s sql.NullString
		err = db.QueryRowContext(ctx, "SELECT vector_to_string(embedding) FROM books WHERE id = 1").Scan(&s)
		if v == "off" && (err == nil || !strings.Contains(err.Error(), "does not exist")) {
			t.Errorf("vector_to_string with the flag off: %v %v", s, err)
		}
		if v == "on" && (err != nil || !s.Valid) {
			t.Errorf("vector_to_string with the flag on again: %v %v", s, err)
		}
	}
	if err := exec("CREATE VECTOR INDEX books_idx ON books(embedding) DISTANCE_MEASURE = DOT_PRODUCT NUM_LEAVES = 10"); err != nil {
		t.Fatalf("CREATE VECTOR INDEX after the flag is turned on again: %v", err)
	}
	if got := views("innodb_vector_indexes"); len(got) != 1 || got[0].index != "books_idx" || got[0].measure != "DOT_PRODUCT" || got[0].leaves != 10 {
		t.Errorf("innodb_vector_indexes after the flag is turned on again = %+v", got)
	}
	wantErr("a VARBINARY primary key after the flag is turned on again", exec("CREATE VECTOR INDEX bin_idx ON bin_pk(e) DISTANCE_MEASURE = COSINE"), "primary key")
}
