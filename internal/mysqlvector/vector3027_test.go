package mysqlvector

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// TestRewriteVectorColumns97_3027: on MySQL 9.7 a VECTOR column's USING
// VARBINARY is taken off, with or without dimensions, and nothing else
// changes (no VARBINARY, COMMENT or CHECK); several vector columns are
// taken; a generated or partitioned one is refused; CREATE VECTOR INDEX and
// literals are left alone.
func TestRewriteVectorColumns97_3027(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY)", "CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(3))"},
		{"CREATE TABLE t (e vector using varbinary, f VECTOR(16383) USING VARBINARY NOT NULL)", "CREATE TABLE t (e vector, f VECTOR(16383) NOT NULL)"},
		{"ALTER TABLE books ADD COLUMN embedding\n  VECTOR(3)\nUSING VARBINARY;", "ALTER TABLE books ADD COLUMN embedding\n  VECTOR(3);"},
		{"CREATE TABLE t (e VECTOR(3), f VECTOR)", "CREATE TABLE t (e VECTOR(3), f VECTOR)"},
		{"SELECT 'e VECTOR(3) USING VARBINARY'", "SELECT 'e VECTOR(3) USING VARBINARY'"},
		{"CREATE VECTOR INDEX i ON t(e) USING SCANN DISTANCE_MEASURE=COSINE", "CREATE VECTOR INDEX i ON t(e) USING SCANN DISTANCE_MEASURE=COSINE"},
	} {
		got, _, err := rewriteVectorColumns97(c.in)
		if err != nil || got != c.want {
			t.Errorf("%q: %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, q := range []string{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(3)) PARTITION BY HASH(id) PARTITIONS 2",
		"CREATE TABLE t (e VECTOR(3) AS (string_to_vector('[1,2,3]')))",
		"CREATE TABLE t (e VECTOR(3) USING VARBINARY GENERATED ALWAYS AS (string_to_vector('[1,2,3]')))"} {
		if _, _, err := rewriteVectorColumns97(q); err == nil || err.Code != 1235 {
			t.Errorf("%q: %v, want 1235", q, err)
		}
	}
}

// TestRewriteStatement97_3027: with cloudsql_vector on, 9.7's vector
// indexes and ANN search are rewritten as 8.0/8.4's, and the DDL of a
// table with a vector index is checked; with it off they are sent as they
// are (mysqld refuses them), and only USING VARBINARY is taken off.
func TestRewriteStatement97_3027(t *testing.T) {
	has := func(db, tbl string) bool { return tbl == "books" }
	on := &hooks{v97: true, has: has, session: &sessionDB{}}
	off := &hooks{v97: true, noVector: true, session: &sessionDB{}}
	for _, c := range []struct {
		h        *hooks
		q, wantS string
	}{
		{on, "CREATE VECTOR INDEX i ON t(e) USING SCANN DISTANCE_MEASURE=COSINE", "CALL mysql.cloudsql_vector_create_index(DATABASE(), NULL, 't', 'e', 'i', 'COSINE', NULL)"},
		{on, "ALTER TABLE books ADD COLUMN e2 VECTOR(3) USING VARBINARY", "CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'ALTER TABLE ', ' ADD COLUMN e2 VECTOR(3)', ', ALGORITHM=INSTANT')"},
		{on, "SELECT id FROM t ORDER BY approx_distance(e, string_to_vector('[1,2,3]'), 'distance_measure=cosine') LIMIT 3", "mysql.cloudsql_vector_search"},
		{on, "SELECT * FROM information_schema.innodb_vector_indexes", "mysql.cloudsql_innodb_vector_indexes"},
		{off, "CREATE VECTOR INDEX i ON t(e) USING SCANN DISTANCE_MEASURE=COSINE", "CREATE VECTOR INDEX i ON t(e) USING SCANN DISTANCE_MEASURE=COSINE"},
		{off, "ALTER TABLE books ADD COLUMN e2 VECTOR(3) USING VARBINARY", "ALTER TABLE books ADD COLUMN e2 VECTOR(3)"},
		{off, "SELECT vector_distance(e, string_to_vector('[1,2,3]')) FROM t", "SELECT vector_distance(e, string_to_vector('[1,2,3]')) FROM t"},
	} {
		got, _, err := c.h.rewriteStatement(c.q)
		if err != nil || !strings.Contains(got, c.wantS) {
			t.Errorf("noVector=%v %q: %q, %v; want %q", c.h.noVector, c.q, got, err, c.wantS)
		}
	}
	// 8.4 with only skip_character_set_client_handshake: nothing rewritten.
	h84 := &hooks{noVector: true, session: &sessionDB{}}
	if got, ch, err := h84.rewriteStatement("CREATE TABLE t (e VECTOR(3) USING VARBINARY)"); ch || err != nil || got != "CREATE TABLE t (e VECTOR(3) USING VARBINARY)" {
		t.Errorf("8.4 without cloudsql_vector rewrote %q (%v, %v)", got, ch, err)
	}
}

// TestSkipHandshakeChangeUser3027: with skip_character_set_client_handshake
// emulated, a COM_CHANGE_USER's OK is passed on only after the server has
// been sent skipHandshakeSQL again and has answered it; an ERR sends
// nothing.
func TestSkipHandshakeChangeUser3027(t *testing.T) {
	for _, reply := range [][]byte{{0x00, 0, 0, 2, 0, 0, 0}, {0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0', 'n', 'o'}} {
		var up bytes.Buffer
		h := &hooks{session: &sessionDB{}, skipHandshake: skipHandshakeCommand(0), up: &up}
		var sent bytes.Buffer
		cu := append([]byte{myComChangeUser}, "u\x00\x00db\x00"...)
		if err := copyCommands(&sent, bytes.NewReader(myPacket(0, cu)), io.Discard, 0, h); err != io.EOF {
			t.Fatal(err)
		}
		if !h.reinit.Load() {
			t.Fatal("COM_CHANGE_USER did not ask for the character sets again")
		}
		// The server's answer, then the OK of the SET the front sends.
		in := append(myPacket(1, reply), myPacket(1, []byte{0x00, 0, 0, 2, 0, 0, 0})...)
		var client bytes.Buffer
		if err := copyReplies(&client, bytes.NewReader(in), 0, h); err != io.EOF {
			t.Fatal(err)
		}
		if reply[0] == 0x00 {
			if want := myPacket(0, skipHandshakeCommand(0)); !bytes.Equal(up.Bytes(), want) {
				t.Errorf("sent the server %q, want %q", up.Bytes(), want)
			}
			if !bytes.Equal(client.Bytes(), myPacket(1, reply)) {
				t.Errorf("the client got %q", client.Bytes())
			}
		} else if up.Len() != 0 {
			t.Errorf("after an ERR the front sent %q", up.Bytes())
		}
		if h.reinit.Load() {
			t.Error("still waiting for a COM_CHANGE_USER's answer")
		}
	}
	if b := skipHandshakeCommand(myQueryAttributes); !bytes.Equal(b[:3], []byte{myComQuery, 0, 1}) || queryOffset(b) != 3 {
		t.Errorf("with query attributes: %q", b)
	}
}

// TestFrontSkipHandshake3027: through the front, a MySQL 8.4 server with
// only skip_character_set_client_handshake on (NoVector), each session of
// a standard driver, plain, over TLS and compressed, is given the
// server's character sets once it is signed in, before its own first
// statement, which is sent as it is.
func TestFrontSkipHandshake3027(t *testing.T) {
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
	f := &Front{Upstream: srv.ln.Addr().String(), Meta: &fakeMeta{}, NoVector: true, SkipCharsetHandshake: true,
		TLS: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	go func() { _ = f.Serve(ln) }()
	for _, params := range []string{"", "compress=true", "tls=skip-verify", "tls=skip-verify&compress=true"} {
		t.Run(params, func(t *testing.T) {
			before := len(srv.seen())
			db, err := sql.Open("mysql", fmt.Sprintf("u:p@tcp(%s)/lib?%s&interpolateParams=false&charset=latin1", ln.Addr(), params))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := db.ExecContext(ctx, "CREATE TABLE t (e VECTOR(3) USING VARBINARY)"); err != nil {
				t.Fatal(err)
			}
			got := srv.seen()[before:]
			// The driver's own SET NAMES (charset=) comes after the front's.
			if len(got) < 2 || got[0] != skipHandshakeSQL || got[len(got)-1] != "CREATE TABLE t (e VECTOR(3) USING VARBINARY)" {
				t.Errorf("the server got %q", got)
			}
		})
	}
}

// TestFront97_3027: through the front of a MySQL 9.7 server with
// cloudsql_vector off, a session's VECTOR columns lose USING VARBINARY and
// a generated one is refused with the driver's error, and the session goes
// on.
func TestFront97_3027(t *testing.T) {
	srv := newFakeServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	f := &Front{Upstream: srv.ln.Addr().String(), Meta: &fakeMeta{}, MySQL97: true, NoVector: true}
	go func() { _ = f.Serve(ln) }()
	db, err := sql.Open("mysql", fmt.Sprintf("u:p@tcp(%s)/lib?interpolateParams=false", ln.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "CREATE TABLE t (e VECTOR(3) USING VARBINARY, f VECTOR USING VARBINARY)"); err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, "CREATE TABLE g (e VECTOR(3) AS (string_to_vector('[1,2,3]')))")
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != 1235 {
		t.Errorf("a generated vector column: %v, want 1235", err)
	}
	if _, err := db.ExecContext(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(srv.seen(), "\n")
	if !strings.Contains(got, "CREATE TABLE t (e VECTOR(3), f VECTOR)") || strings.Contains(got, "VARBINARY") || strings.Contains(got, "CREATE TABLE g") {
		t.Errorf("the server got\n%s", got)
	}
}
