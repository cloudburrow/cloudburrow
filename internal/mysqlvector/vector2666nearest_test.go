package mysqlvector

import (
	"context"
	"crypto/tls"
	"database/sql"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// testLookup is a server with a COSINE index of num_neighbors 7 on
// lib.books, whose tables named in cols have the column embedding.
func testLookup(session string, cols ...string) (nearestLookup, *[]string) {
	var asked []string
	return nearestLookup{
		sessionDB: session,
		info: func(db, tbl string) nearestInfo {
			asked = append(asked, db+"."+tbl)
			if db == "lib" && tbl == "books" {
				return nearestInfo{Measure: "COSINE", Neighbors: 7}
			}
			return nearestDefault
		},
		withColumn: func(tables []vecTable, col string) []vecTable {
			var has []vecTable
			for _, t := range tables {
				for _, c := range cols {
					if c == t.DB+"."+t.Table && col == "embedding" {
						has = append(has, t)
					}
				}
			}
			return has
		},
	}, &asked
}

// TestNearestRewrite2666 (#2666): Google's three NEAREST..TO forms
// (work-with-vectors-preview, read 2026-12-13) become a derived table of
// the predicate's rows, searched with the index's measure and
// num_neighbors (or the query's), whose approx_distance then goes through
// the search decision; a join's, an alias's and a qualified table's.
func TestNearestRewrite2666(t *testing.T) {
	derived := func(from, col, opts string, k int, name string) string {
		return fmt.Sprintf("(SELECT * FROM %s ORDER BY approx_distance(%s, string_to_vector('[1,2,3]'), '%s') LIMIT %d) AS `%s`", from, col, opts, k, name)
	}
	for _, c := range []struct{ q, want, asked string }{
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]'));",
			"SELECT title FROM " + derived("books", "embedding", "distance_measure=cosine", 7, "books") + " WHERE TRUE;", "lib.books"},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]'), 'num_neighbors=10');",
			"SELECT title FROM " + derived("books", "embedding", "distance_measure=cosine", 10, "books") + " WHERE TRUE;", "lib.books"},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]')) AND printyear > 1991;",
			"SELECT title FROM " + derived("books", "embedding", "distance_measure=cosine", 7, "books") + " WHERE TRUE AND printyear > 1991;", "lib.books"},
		{"select title from books b where nearest(b.embedding) to (string_to_vector('[1,2,3]'), ' NUM_PARTITIONS = 3 , num_neighbors=2') or b.id = 1 order by title",
			"select title from " + derived("books b", "b.embedding", "distance_measure=cosine,num_leaves_to_search=3", 2, "b") + " where TRUE or b.id = 1 order by title", "lib.books"},
		{"SELECT * FROM other.docs AS d WHERE NEAREST(d.embedding) TO (string_to_vector('[1,2,3]'))",
			"SELECT * FROM " + derived("other.docs AS d", "d.embedding", "distance_measure=l2_squared", 10, "d") + " WHERE TRUE", "other.docs"},
		{"SELECT a.name, title FROM authors a JOIN books ON books.author = a.id WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]'))",
			"SELECT a.name, title FROM authors a JOIN " + derived("books", "embedding", "distance_measure=cosine", 7, "books") + " ON books.author = a.id WHERE TRUE", "lib.books"},
		{"SELECT title FROM books FORCE INDEX (PRIMARY) WHERE (NEAREST(`embedding`) TO (string_to_vector('[1,2,3]')))",
			"SELECT title FROM " + derived("books FORCE INDEX (PRIMARY)", "`embedding`", "distance_measure=cosine", 7, "books") + " WHERE (TRUE)", "lib.books"},
	} {
		l, asked := testLookup("lib", "lib.books")
		got, ok, verr := rewriteNearest(c.q, l)
		if verr != nil || !ok || got != c.want {
			t.Errorf("rewriteNearest(%q)\n= %q, %v, %v\nwant %q", c.q, got, ok, verr, c.want)
		}
		if strings.Join(*asked, ",") != c.asked {
			t.Errorf("rewriteNearest(%q) looked up %v, want %s", c.q, *asked, c.asked)
		}
		out, changed, err := RewriteVectorSQL(got)
		if err != nil || !changed || !strings.Contains(out, "mysql.cloudsql_vector_search(") {
			t.Errorf("the approx_distance of %q is not searched: %q", got, out)
		}
	}
	// The derived table's LIMIT is the search's.
	l, _ := testLookup("lib", "lib.books")
	got, _, _ := rewriteNearest("SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]'), 'num_neighbors=10')", l)
	out, _, _ := RewriteVectorSQL(got)
	if !strings.Contains(out, "'distance_measure=cosine', 10, 1)") {
		t.Errorf("the search decision does not have the LIMIT 10: %s", out)
	}
	// Without NEAREST..TO, nothing changes; a function named nearest is not it.
	for _, q := range []string{"SELECT nearest(1)", "SELECT 'NEAREST(e) TO (v)' FROM t WHERE x = 1", "SELECT nearest FROM t"} {
		if got, ok, verr := rewriteNearest(q, l); ok || verr != nil || got != q {
			t.Errorf("rewriteNearest(%q) = %q, %v, %v", q, got, ok, verr)
		}
	}
}

// TestNearestRefusals2666: the forms Google says NEAREST..TO does not
// support (only SELECT, no subqueries), and bad options.
func TestNearestRefusals2666(t *testing.T) {
	const v = "string_to_vector('[1,2,3]')"
	for _, c := range []struct {
		q    string
		code uint16
	}{
		{"DELETE FROM books WHERE NEAREST(embedding) TO (" + v + ")", 1235},
		{"UPDATE books SET x = 1 WHERE NEAREST(embedding) TO (" + v + ")", 1235},
		{"INSERT INTO t SELECT id FROM books WHERE NEAREST(embedding) TO (" + v + ")", 1235},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (" + v + ") AND id IN (SELECT id FROM likes)", 1235},
		{"SELECT * FROM (SELECT * FROM books WHERE NEAREST(embedding) TO (" + v + ")) x", 1235},
		{"WITH b AS (SELECT * FROM books) SELECT * FROM b WHERE NEAREST(embedding) TO (" + v + ")", 1235},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (" + v + ") OR NEAREST(embedding) TO (" + v + ")", 1235},
		{"SELECT title FROM books ORDER BY NEAREST(embedding) TO (" + v + ")", 1235},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (" + v + ", 'num_neighbors=0')", 1231},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (" + v + ", 'num_neighbors=ten')", 1231},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (" + v + ", 'distance_measure=cosine')", 1231},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (" + v + ", @opts)", 1235},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO (" + v + ", ?)", 1235},
		{"SELECT title FROM books WHERE NEAREST(LOWER(embedding)) TO (" + v + ")", 1235},
		{"SELECT title FROM books WHERE NEAREST(embedding) TO ()", 1064},
		{"SELECT title FROM books JOIN likes ON likes.b = books.id WHERE x = ? AND NEAREST(books.embedding) TO (string_to_vector(?))", 1235},
		{"SELECT title FROM books, likes WHERE NEAREST(embedding) TO (" + v + ")", 1052},
		{"SELECT title FROM books, likes WHERE NEAREST(nothing) TO (" + v + ")", 1054},
		{"SELECT 1 WHERE NEAREST(embedding) TO (" + v + ")", 1054},
	} {
		l, _ := testLookup("lib", "lib.books", "lib.likes")
		if c.q == "SELECT title FROM books, likes WHERE NEAREST(nothing) TO ("+v+")" {
			l, _ = testLookup("lib")
		}
		got, ok, verr := rewriteNearest(c.q, l)
		if verr == nil || verr.Code != c.code || ok {
			t.Errorf("rewriteNearest(%q) = %q, %v, %v; want error %d", c.q, got, ok, verr, c.code)
		}
	}
	// A placeholder in the vector is kept in its place when none comes
	// before it.
	l, _ := testLookup("lib", "lib.books")
	got, ok, verr := rewriteNearest("SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector(?)) AND printyear > ?", l)
	if verr != nil || !ok || !strings.Contains(got, "approx_distance(embedding, string_to_vector(?), 'distance_measure=cosine') LIMIT 7) AS `books` WHERE TRUE AND printyear > ?") {
		t.Errorf("placeholders: %q, %v, %v", got, ok, verr)
	}
}

// TestSessionDatabase2666: the handshake's database, USE's and
// COM_CHANGE_USER's, as the front follows them for NEAREST..TO's lookups.
func TestSessionDatabase2666(t *testing.T) {
	for q, want := range map[string]string{"USE lib": "lib", "use `my db`;": "my db", " USE x ": "x"} {
		if got, ok := useDB(q); !ok || got != want {
			t.Errorf("useDB(%q) = %q, %v", q, got, ok)
		}
	}
	for _, q := range []string{"USE", "SELECT 1", "USE a b", "USER x"} {
		if got, ok := useDB(q); ok {
			t.Errorf("useDB(%q) = %q", q, got)
		}
	}
	// HandshakeResponse41: caps, max packet, charset, 23 bytes filler,
	// user, auth (lenenc), database.
	resp := func(caps uint32, db string) []byte {
		p := []byte{byte(caps), byte(caps >> 8), byte(caps >> 16), byte(caps >> 24), 0, 0, 0, 1, 33}
		p = append(p, make([]byte, 23)...)
		p = append(p, "u\x00"...)
		p = append(p, 3, 'a', 'b', 'c')
		return append(p, db+"\x00caching_sha2_password\x00"...)
	}
	if got := handshakeDB(resp(capProtocol41|capConnectWithDB|capPluginAuthLenencCD|capSecureConnection, "lib")); got != "lib" {
		t.Errorf("handshakeDB = %q, want lib", got)
	}
	if got := handshakeDB(resp(capProtocol41|capPluginAuthLenencCD, "lib")); got != "" {
		t.Errorf("handshakeDB without CLIENT_CONNECT_WITH_DB = %q", got)
	}
	if got := handshakeDB(resp(capProtocol41|capConnectWithDB|capSecureConnection, "x")); got != "x" {
		t.Errorf("handshakeDB, secure connection = %q", got)
	}
	cu := append([]byte{myComChangeUser}, "u\x00"...)
	cu = append(cu, 2, 'p', 'w')
	cu = append(cu, "other\x00"...)
	if db, ok := changeUserDB(cu, capSecureConnection); !ok || db != "other" {
		t.Errorf("changeUserDB = %q, %v", db, ok)
	}
	s := &sessionDB{db: "lib"}
	s.change("x")
	s.reply(false)
	if s.get() != "lib" {
		t.Errorf("a refused USE changed the database to %q", s.get())
	}
	s.change("x")
	s.reply(true)
	if s.get() != "x" {
		t.Errorf("an OK USE left the database %q", s.get())
	}
}

// nearestFakeMeta is fakeMeta with NEAREST..TO's lookups.
type nearestFakeMeta struct {
	fakeMeta
	mu    sync.Mutex
	asked []string
}

func (m *nearestFakeMeta) NearestIndex(_ context.Context, db, tbl string) (string, int, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.asked = append(m.asked, db+"."+tbl)
	return "DOT_PRODUCT", 3, true, nil
}

func (m *nearestFakeMeta) TablesWithColumn(_ context.Context, tables []vecTable, _ string) ([]vecTable, error) {
	return tables[:1], nil
}

// TestFrontNearest2666: through the front, a driver's NEAREST..TO reaches
// the server as the derived table, with the index of the table in the
// session's database: the one the driver connected with, then USE's.
func TestFrontNearest2666(t *testing.T) {
	srv := newFakeServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cert, err := selfSigned()
	if err != nil {
		t.Fatal(err)
	}
	meta := &nearestFakeMeta{}
	f := &Front{Upstream: srv.ln.Addr().String(), Meta: meta, TLS: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	go func() { _ = f.Serve(ln) }()
	for _, params := range []string{"", "compress=true", "tls=skip-verify"} {
		t.Run(params, func(t *testing.T) {
			meta.mu.Lock()
			meta.asked = nil
			meta.mu.Unlock()
			before := len(srv.seen())
			db, err := sql.Open("mysql", fmt.Sprintf("u:p@tcp(%s)/lib?%s&interpolateParams=false", ln.Addr(), params))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			const q = "SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]')) AND printyear > 1991"
			for _, stmt := range []string{q, "USE other", q} {
				if _, err := conn.ExecContext(ctx, stmt); err != nil {
					t.Fatal(err)
				}
			}
			got := strings.Join(srv.seen()[before:], "\n")
			want := "(SELECT * FROM books ORDER BY IF(cloudsql_vector_first() <> 0 AND cloudsql_vector_note(mysql.cloudsql_vector_search(DATABASE(), NULL, 'books', 'distance_measure=dot_product', 3, 1), 1) <> 0, NULL, approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=dot_product')) LIMIT 3) AS `books` WHERE TRUE AND printyear > 1991"
			if !strings.Contains(got, want) {
				t.Errorf("the server was not sent %q; it got\n%s", want, got)
			}
			meta.mu.Lock()
			asked := strings.Join(meta.asked, ",")
			meta.mu.Unlock()
			if asked != "lib.books,other.books" {
				t.Errorf("the front looked up %s, want lib.books,other.books", asked)
			}
		})
	}
}
