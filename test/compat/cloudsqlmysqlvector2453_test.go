//go:build compat

package compat

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLVector2453 (#2453): Cloud SQL for MySQL's vector
// search, as docs.cloud.google.com/sql/docs/mysql/enable-vector-search,
// work-with-vectors, search-filter-vector-embeddings and functions give it
// (read 2026-12-03). The official sqladmin client is refused
// cloudsql_vector on MySQL 5.7 (8.0.36 and later only) and creates a MySQL
// 8.0 instance without it; through the official Go connector, a VECTOR
// column is MySQL's syntax error and string_to_vector does not exist.
// gcloud sets the flag; then a VECTOR(3) USING VARBINARY table takes
// vectors from string_to_vector, gives them back from vector_to_string and
// as float32 values, and every distance function and approx_distance's
// nearest-neighbour search give the distances computed here. A vector of
// the wrong dimension, more than 16,000 dimensions and a vector index are
// refused (a vector index, below 1,000 embeddings). With the flag patched off, the functions are gone and the
// stored vectors stay.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete
func TestCloudSQLMySQLVector2453(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	g := newGcloudSession(t, h)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)

	_, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "myvec-old-" + sfx, DatabaseVersion: "MYSQL_5_7",
		Region: "us-central1", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}}}}).Do()
	wantHTTP(t, "cloudsql_vector on MYSQL_5_7", err, http.StatusBadRequest)
	if err == nil || !strings.Contains(err.Error(), "8.0.36") {
		t.Errorf("MYSQL_5_7's refusal: %v", err)
	}

	name := "myvec-" + sfx
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0",
		Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}}).Do()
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

	drv := "cloudsql-myvec-" + sfx
	cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/", drv, in.ConnectionName))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	const table = "CREATE TABLE vec.books (id INT PRIMARY KEY, title VARCHAR(64), embedding VECTOR(3) USING VARBINARY)"
	before := open()
	if _, err := before.ExecContext(ctx, "CREATE DATABASE vec"); err != nil {
		t.Fatal(err)
	}
	if _, err := before.ExecContext(ctx, table); err == nil || !strings.Contains(err.Error(), "Error 1064") {
		t.Errorf("a VECTOR column with cloudsql_vector off: %v", err)
	}
	// With a default database, as an unknown function is otherwise MySQL's
	// "No database selected".
	if _, err := before.ExecContext(ctx, "USE vec"); err != nil {
		t.Fatal(err)
	}
	var s sql.NullString
	if err := before.QueryRowContext(ctx, "SELECT vector_to_string(string_to_vector('[1,2,3]'))").Scan(&s); err == nil ||
		!strings.Contains(err.Error(), "does not exist") {
		t.Errorf("string_to_vector with cloudsql_vector off: %v %v", s, err)
	}
	_ = before.Close()

	// gcloud turns the flag on; the instance restarts.
	g.must("sql", "instances", "patch", name, "--project", project, "--database-flags=cloudsql_vector=on", "--quiet")
	if out := g.must("sql", "instances", "describe", name, "--project", project, "--format=value(settings.databaseFlags[0].name,settings.databaseFlags[0].value)"); !strings.Contains(out, "cloudsql_vector") || !strings.Contains(out, "on") {
		t.Errorf("gcloud describe's flags = %q", out)
	}

	db := open()
	if _, err := db.ExecContext(ctx, table); err != nil {
		t.Fatalf("CREATE TABLE with a VECTOR column: %v", err)
	}
	rows := map[int][]float32{1: {1, 2, 3}, 2: {3, 1, 2}, 3: {-1, 0.5, 4}, 4: {10, 10, 10}, 5: {0.25, -2, 1}}
	for id, v := range rows {
		if _, err := db.ExecContext(ctx, "INSERT INTO vec.books (id, title, embedding) VALUES (?, ?, string_to_vector(?))", id, fmt.Sprint("book ", id), vecString(v)); err != nil {
			t.Fatalf("insert %d: %v", id, err)
		}
	}
	if err := db.QueryRowContext(ctx, "SELECT vector_to_string(embedding) FROM vec.books WHERE id = 3").Scan(&s); err != nil || s.String != "[-1,0.5,4]" {
		t.Errorf("vector_to_string = %v, %v", s, err)
	}
	var raw []byte
	if err := db.QueryRowContext(ctx, "SELECT embedding FROM vec.books WHERE id = 5").Scan(&raw); err != nil || len(raw) != 12 ||
		math.Float32frombits(binary.LittleEndian.Uint32(raw[4:])) != -2 {
		t.Errorf("the stored vector: %x, %v", raw, err)
	}

	q := []float32{1, 2, 2}
	l2 := func(a []float32) float64 {
		var d float64
		for i := range a {
			d += float64(a[i]-q[i]) * float64(a[i]-q[i])
		}
		return d
	}
	dot := func(a []float32) float64 {
		var d float64
		for i := range a {
			d += float64(a[i]) * float64(q[i])
		}
		return d
	}
	cos := func(a []float32) float64 {
		var na, nq float64
		for i := range a {
			na += float64(a[i]) * float64(a[i])
			nq += float64(q[i]) * float64(q[i])
		}
		return 1 - dot(a)/(math.Sqrt(na)*math.Sqrt(nq))
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-6 }
	for id, v := range rows {
		var dl2, dcos, ddot, dvd, dvdc, dvdd float64
		err := db.QueryRowContext(ctx, `SELECT l2_squared_distance(embedding, string_to_vector(?)), cosine_distance(embedding, string_to_vector(?)),
			dot_product(embedding, string_to_vector(?)), vector_distance(embedding, string_to_vector(?)),
			vector_distance(embedding, string_to_vector(?), 'Distance_Measure=cosine'), vector_distance(embedding, string_to_vector(?), 'distance_measure=dot_product')
			FROM vec.books WHERE id = ?`, vecString(q), vecString(q), vecString(q), vecString(q), vecString(q), vecString(q), id).Scan(&dl2, &dcos, &ddot, &dvd, &dvdc, &dvdd)
		if err != nil {
			t.Fatalf("distances of %d: %v", id, err)
		}
		if !near(dl2, l2(v)) || !near(dcos, cos(v)) || !near(ddot, dot(v)) || !near(dvd, l2(v)) || !near(dvdc, cos(v)) || !near(dvdd, dot(v)) {
			t.Errorf("row %d: l2 %v cos %v dot %v vector_distance %v %v %v; want %v %v %v", id, dl2, dcos, ddot, dvd, dvdc, dvdd, l2(v), cos(v), dot(v))
		}
	}

	// Nearest neighbours: exact (KNN) and approx_distance's ANN syntax.
	ids := make([]int, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	for _, c := range []struct {
		query string
		dist  func([]float32) float64
	}{
		{"SELECT id, l2_squared_distance(embedding, string_to_vector(?)) dist FROM vec.books ORDER BY dist LIMIT 3", l2},
		{"SELECT id, cosine_distance(embedding, string_to_vector(?)) dist FROM vec.books ORDER BY dist LIMIT 3", cos},
		{"SELECT id, approx_distance(embedding, string_to_vector(?), 'distance_measure=l2_squared') dist FROM vec.books ORDER BY dist LIMIT 3", l2},
		{"SELECT id, approx_distance(embedding, string_to_vector(?), 'distance_measure=cosine,num_leaves_to_search=10') dist FROM vec.books ORDER BY dist LIMIT 3", cos},
	} {
		want := append([]int(nil), ids...)
		sort.Slice(want, func(i, j int) bool { return c.dist(rows[want[i]]) < c.dist(rows[want[j]]) })
		rs, err := db.QueryContext(ctx, c.query, vecString(q))
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		var got []int
		for rs.Next() {
			var id int
			var d float64
			if err := rs.Scan(&id, &d); err != nil {
				t.Fatal(err)
			}
			if !near(d, c.dist(rows[id])) {
				t.Errorf("%s: row %d's distance %v, want %v", c.query, id, d, c.dist(rows[id]))
			}
			got = append(got, id)
		}
		_ = rs.Close()
		if fmt.Sprint(got) != fmt.Sprint(want[:3]) {
			t.Errorf("%s: nearest %v, want %v", c.query, got, want[:3])
		}
	}
	var titles []string
	rs, err := db.QueryContext(ctx, "SELECT title FROM vec.books ORDER BY approx_distance(embedding, string_to_vector('[10,10,9]'), 'distance_measure=l2_squared') LIMIT 1")
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var title string
		_ = rs.Scan(&title)
		titles = append(titles, title)
	}
	_ = rs.Close()
	if fmt.Sprint(titles) != "[book 4]" {
		t.Errorf("approx_distance's nearest title: %v", titles)
	}

	// Refusals.
	if _, err := db.ExecContext(ctx, "INSERT INTO vec.books VALUES (9, 'x', string_to_vector('[1,2]'))"); err == nil || !strings.Contains(err.Error(), "Check constraint") {
		t.Errorf("a 2-dimension vector in a VECTOR(3) column: %v", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT l2_squared_distance(string_to_vector('[1,2]'), string_to_vector('[1,2,3]'))").Scan(new(sql.NullFloat64)); err == nil ||
		!strings.Contains(err.Error(), "different dimensions") {
		t.Errorf("distance of different dimensions: %v", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT approx_distance(embedding, string_to_vector('[1,2,3]'), 'num_leaves_to_search=3') FROM vec.books LIMIT 1").Scan(new(sql.NullFloat64)); err == nil ||
		!strings.Contains(err.Error(), "distance_measure") {
		t.Errorf("approx_distance without distance_measure: %v", err)
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE vec.big (id INT PRIMARY KEY, e VECTOR(16001) USING VARBINARY)"); err == nil || !strings.Contains(err.Error(), "Error 1074") {
		t.Errorf("VECTOR(16001): %v", err)
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE vec.max (id INT PRIMARY KEY, e VECTOR(16000) USING VARBINARY)"); err != nil {
		t.Errorf("VECTOR(16000): %v", err)
	}
	// #2460: an index needs at least 1,000 embeddings.
	if _, err := db.ExecContext(ctx, "CREATE VECTOR INDEX books_idx ON vec.books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED"); err == nil ||
		!strings.Contains(err.Error(), "at least 1000 rows") {
		t.Errorf("CREATE VECTOR INDEX: %v", err)
	}

	// The flag off: the functions are gone, the vectors stay.
	pop, err := svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "off"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, pop)
	off := open()
	if _, err := off.ExecContext(ctx, "USE vec"); err != nil {
		t.Fatal(err)
	}
	if err := off.QueryRowContext(ctx, "SELECT vector_to_string(embedding) FROM vec.books WHERE id = 1").Scan(&s); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("vector_to_string with the flag off: %v %v", s, err)
	}
	if err := off.QueryRowContext(ctx, "SELECT embedding FROM vec.books WHERE id = 5").Scan(&raw); err != nil || len(raw) != 12 {
		t.Errorf("the stored vector with the flag off: %x, %v", raw, err)
	}
}

func vecString(v []float32) string {
	p := make([]string, len(v))
	for i, f := range v {
		p[i] = fmt.Sprint(f)
	}
	return "[" + strings.Join(p, ",") + "]"
}
