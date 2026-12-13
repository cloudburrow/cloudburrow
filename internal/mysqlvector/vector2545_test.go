package mysqlvector

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// queryWithAttributes is a COM_QUERY body with query attributes: a string
// attribute "a", a BIGINT "b" and a NULL "c", then q.
func queryWithAttributes(q string) []byte {
	b := []byte{myComQuery, 3, 1}
	b = append(b, 0x04)                   // NULL bitmap: the third is NULL
	b = append(b, 1)                      // new_params_bind_flag
	b = append(b, 0xfe, 0, 1, 'a')        // MYSQL_TYPE_STRING "a"
	b = append(b, 0x08, 0, 1, 'b')        // MYSQL_TYPE_LONGLONG "b"
	b = append(b, 0x0f, 0, 1, 'c')        // MYSQL_TYPE_VARCHAR "c"
	b = append(b, 3, 'x', 'y', 'z')       // a = 'xyz'
	b = append(b, 7, 0, 0, 0, 0, 0, 0, 0) // b = 7
	return append(b, q...)
}

// TestQueryAttributes2545 (#2545): a COM_QUERY with query attributes that
// have values is rewritten after them, and they are sent as they were.
func TestQueryAttributes2545(t *testing.T) {
	body := queryWithAttributes("CREATE TABLE t (e VECTOR(1) USING VARBINARY)")
	if off := queryOffset(body); off != len(body)-len("CREATE TABLE t (e VECTOR(1) USING VARBINARY)") {
		t.Fatalf("queryOffset = %d", off)
	}
	var up, client bytes.Buffer
	in := bytes.NewBuffer(myPacket(0, body))
	_ = copyVectorCommands(&up, in, &client, myQueryAttributes)
	want := myPacket(0, queryWithAttributes("CREATE TABLE t (e VARBINARY(4) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(e) = 4) COMMENT 'cloudsql_vector VECTOR(1) USING VARBINARY')"))
	if !bytes.Equal(up.Bytes(), want) {
		t.Errorf("sent %q\nwant %q", up.Bytes(), want)
	}
	// Each binary type's value is skipped by its size.
	for _, c := range []struct {
		typ  byte
		val  []byte
		size int
	}{{0x01, []byte{1}, 1}, {0x02, []byte{1, 0}, 2}, {0x03, []byte{1, 0, 0, 0}, 4}, {0x05, make([]byte, 8), 8},
		{0x0c, []byte{4, 1, 2, 3, 4}, 5}, {0x0b, []byte{0}, 1}, {0xf6, []byte{2, '1', '0'}, 3}, {0xfc, []byte{0xfc, 1, 0, 'x'}, 4}} {
		if got := binaryValueSize(c.typ, c.val); got != c.size {
			t.Errorf("type %#x: size %d, want %d", c.typ, got, c.size)
		}
	}
	// Attributes that cannot be read leave the statement alone.
	bad := append([]byte{myComQuery, 1, 1, 0, 0}, "CREATE TABLE t (e VECTOR(1) USING VARBINARY)"...)
	if off := queryOffset(bad); off != -1 {
		t.Errorf("queryOffset without types = %d, want -1", off)
	}
}

// TestPreparedStatements2545 (#2545): COM_STMT_PREPARE is rewritten and
// checked as COM_QUERY is, and what it does on success (here a vector
// index made, an ALTER TABLE that also renames) happens when
// COM_STMT_EXECUTE runs it, not when it is prepared.
func TestPreparedStatements2545(t *testing.T) {
	has := func(db, tbl string) bool { return tbl == "books" }
	var dropped []string
	synced := 0
	h := &hooks{armed: new(atomic.Bool), always: new(atomic.Bool), has: has, stmts: newPreparedArms(),
		beforeRename: func(q string) { dropped = append(dropped, q) }, onIndex: func() { synced++ }}
	send := func(cmd byte, payload []byte) string {
		t.Helper()
		var up, client bytes.Buffer
		in := bytes.NewBuffer(myPacket(0, append([]byte{cmd}, payload...)))
		if err := copyCommands(&up, in, &client, 0, h); err != io.EOF {
			t.Fatal(err)
		}
		if client.Len() != 0 {
			t.Fatalf("answered %q", client.Bytes())
		}
		return up.String()
	}
	reply := func(pkt []byte) {
		t.Helper()
		var out bytes.Buffer
		if err := copyReplies(&out, bytes.NewReader(myPacket(1, pkt)), 0, h); err != io.EOF {
			t.Fatal(err)
		}
	}
	prepOK := func(id uint32) []byte {
		b := []byte{0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(b[1:], id)
		return b
	}
	stmtID := func(id uint32) []byte { return binary.LittleEndian.AppendUint32(nil, id) }
	ok := []byte{0x00, 0, 0, 2, 0, 0, 0}

	sent := send(myComStmtPrepare, []byte("CREATE VECTOR INDEX i ON t(e) USING SCANN DISTANCE_MEASURE=COSINE"))
	if !strings.Contains(sent, "CALL mysql.cloudsql_vector_create_index(") {
		t.Fatalf("prepared index sent as %q", sent)
	}
	reply(prepOK(7))
	if synced != 0 || h.armed.Load() {
		t.Fatalf("the prepare's answer synced the triggers (%d) or armed (%v)", synced, h.armed.Load())
	}
	send(myComStmtExecute, append(stmtID(7), 0, 1, 0, 0, 0))
	reply(ok)
	if synced != 1 {
		t.Fatalf("executing the prepared index synced %d times, want 1", synced)
	}
	// Another statement's execution arms nothing.
	send(myComStmtPrepare, []byte("SELECT 1"))
	reply(prepOK(8))
	send(myComStmtExecute, append(stmtID(8), 0, 1, 0, 0, 0))
	reply(ok)
	if synced != 1 {
		t.Fatalf("SELECT 1 synced the triggers")
	}
	// A guarded ALTER that renames: checked when prepared, the rename hook
	// when executed, and the reply syncs even on an error.
	q := "ALTER TABLE books FORCE, RENAME TO b2"
	if sent := send(myComStmtPrepare, []byte(q)); !strings.Contains(sent, "CALL mysql.cloudsql_vector_alter_renaming(") {
		t.Fatalf("prepared ALTER sent as %q", sent)
	}
	reply(prepOK(9))
	if len(dropped) != 0 {
		t.Fatal("the rename hook ran at prepare")
	}
	send(myComStmtExecute, append(stmtID(9), 0, 1, 0, 0, 0))
	if len(dropped) != 1 || dropped[0] != q {
		t.Fatalf("rename hook: %q", dropped)
	}
	reply(append([]byte{0xff, 0x36, 0x07, '#'}, "0A000refused"...))
	if synced != 2 {
		t.Fatalf("the rename's error reply synced %d times, want 2", synced)
	}
	// A closed statement arms nothing.
	send(myComStmtClose, stmtID(7))
	send(myComStmtExecute, append(stmtID(7), 0, 1, 0, 0, 0))
	reply(ok)
	if synced != 2 {
		t.Fatal("a closed statement synced the triggers")
	}
	// A refused prepared statement is answered, never sent.
	var up, client bytes.Buffer
	in := bytes.NewBuffer(myPacket(0, append([]byte{myComStmtPrepare}, "CREATE TABLE t (e VECTOR(16001) USING VARBINARY)"...)))
	_ = copyCommands(&up, in, &client, 0, h)
	if up.Len() != 0 || client.Len() < 7 || client.Bytes()[4] != 0xff || binary.LittleEndian.Uint16(client.Bytes()[5:]) != 1074 {
		t.Errorf("16001 dimensions prepared: sent %q, answered %q", up.Bytes(), client.Bytes())
	}
}

// TestPrepareFrom2545 (#2545): PREPARE name FROM '...' has its string's
// statement rewritten and checked, and EXECUTE name does what it does.
func TestPrepareFrom2545(t *testing.T) {
	synced := 0
	h := &hooks{armed: new(atomic.Bool), always: new(atomic.Bool), stmts: newPreparedArms(),
		has: func(db, tbl string) bool { return tbl == "books" }, onIndex: func() { synced++ }}
	run := func(q string) string {
		t.Helper()
		var up, client bytes.Buffer
		_ = copyCommands(&up, bytes.NewBuffer(myPacket(0, append([]byte{myComQuery}, q...))), &client, 0, h)
		if up.Len() < 5 {
			return ""
		}
		return up.String()[5:]
	}
	if got := run(`PREPARE s FROM 'CREATE TABLE t (id INT, e VECTOR(2) USING VARBINARY, note VARCHAR(9) DEFAULT ''it\\''s'')'`); got !=
		`PREPARE s FROM 'CREATE TABLE t (id INT, e VARBINARY(8) CONSTRAINT `+"`t_cloudsql_vector`"+` CHECK (octet_length(e) = 8) COMMENT ''cloudsql_vector VECTOR(2) USING VARBINARY'', note VARCHAR(9) DEFAULT ''it\\''s'')'` {
		t.Errorf("PREPARE ... FROM: %s", got)
	}
	if got := run("PREPARE g FROM 'ALTER TABLE books FORCE'"); !strings.HasPrefix(got, "PREPARE g FROM 'CALL mysql.cloudsql_vector_alter(") {
		t.Errorf("guarded PREPARE: %s", got)
	}
	run("PREPARE ix FROM 'CREATE VECTOR INDEX i ON t(e) USING SCANN DISTANCE_MEASURE=COSINE'")
	var out bytes.Buffer
	_ = copyReplies(&out, bytes.NewReader(myPacket(1, []byte{0, 0, 0, 2, 0, 0, 0})), 0, h)
	if synced != 0 {
		t.Fatal("PREPARE synced the triggers")
	}
	run("EXECUTE ix")
	_ = copyReplies(&out, bytes.NewReader(myPacket(1, []byte{0, 0, 0, 2, 0, 0, 0})), 0, h)
	if synced != 1 {
		t.Fatalf("EXECUTE ix synced %d times, want 1", synced)
	}
	run("DEALLOCATE PREPARE ix")
	run("PREPARE ix FROM 'SELECT 1'")
	run("EXECUTE ix")
	_ = copyReplies(&out, bytes.NewReader(myPacket(1, []byte{0, 0, 0, 2, 0, 0, 0})), 0, h)
	if synced != 1 {
		t.Fatal("a statement prepared again under the name armed as the old one")
	}
}

// TestCutRename2545 (#2545): the rename clause of an ALTER TABLE, wherever
// it is in the list, with its comma; RENAME COLUMN, INDEX and KEY are not.
func TestCutRename2545(t *testing.T) {
	for _, c := range []struct{ tail, check, before, after, db, target string }{
		{" FORCE, RENAME TO t2", " FORCE", " FORCE, RENAME TO ", "", "", "t2"},
		{" RENAME AS `x y`, ADD COLUMN c INT", "  ADD COLUMN c INT", " RENAME AS ", ", ADD COLUMN c INT", "", "x y"},
		{" ADD COLUMN c INT, RENAME other.t2, ALGORITHM=INPLACE", " ADD COLUMN c INT, ALGORITHM=INPLACE", " ADD COLUMN c INT, RENAME ", ", ALGORITHM=INPLACE", "other", "t2"},
		{" RENAME COLUMN a TO b, RENAME = t3", " RENAME COLUMN a TO b", " RENAME COLUMN a TO b, RENAME = ", "", "", "t3"},
	} {
		rc := cutRename(c.tail)
		if rc == nil {
			t.Errorf("%q: no rename", c.tail)
			continue
		}
		if rc.check != c.check || rc.before != c.before || rc.after != c.after || rc.targetDB != c.db || rc.target != c.target {
			t.Errorf("%q: %+v", c.tail, *rc)
		}
	}
	for _, tail := range []string{" RENAME COLUMN a TO b", " RENAME INDEX i TO j", " ADD CHECK (x <> 'RENAME TO t')"} {
		if rc := cutRename(tail); rc != nil {
			t.Errorf("%q: rename %+v", tail, *rc)
		}
	}
	has := func(db, tbl string) bool { return tbl == "books" }
	got, ok := guardVectorDDL("ALTER TABLE lib.books ADD COLUMN c INT, RENAME TO lib2.b2", has)
	want := "CALL mysql.cloudsql_vector_alter_renaming(DATABASE(), 'lib', 'books', 'ALTER TABLE ', ' ADD COLUMN c INT', " +
		"CONCAT(' ADD COLUMN c INT, RENAME TO ', '`lib2`', '.', '`b2`', ''), ', ALGORITHM=INSTANT')"
	if !ok || got != want {
		t.Errorf("guard: %s\nwant  %s", got, want)
	}
	// An ALTER TABLE that only renames is not checked.
	if _, ok := guardVectorDDL("ALTER TABLE books RENAME TO b2", has); ok {
		t.Error("a rename alone was guarded")
	}
}

// TestCompressedSides2545 (#2545): packets written to one side of the
// compressed protocol read back the same from the other, zlib and zstd,
// short ones uncompressed; the server's compressed packets restart at 0
// with each command and go on from the last one it sent.
func TestCompressedSides2545(t *testing.T) {
	for _, zstdAlgo := range []bool{false, true} {
		var wire bytes.Buffer
		w, err := newCompSide(bufio.NewReader(&bytes.Buffer{}), &wire, zstdAlgo, true)
		if err != nil {
			t.Fatal(err)
		}
		long := myPacket(0, append([]byte{myComQuery}, strings.Repeat("SELECT 1 ", 200)...))
		short := myPacket(1, []byte{1, 2, 3})
		big := myPacket(0, bytes.Repeat([]byte{'x'}, myMaxPayload+10))
		for _, p := range [][]byte{long, short, big} {
			if _, err := w.Write(p); err != nil {
				t.Fatal(err)
			}
		}
		raw := wire.Bytes()
		// Frames: long (compressed, seq 0), short (as it is, seq 1), big
		// (two frames, seq 0 and 1).
		if raw[3] != 0 || raw[4]|raw[5]|raw[6] == 0 {
			t.Errorf("zstd=%v: the long packet's frame %x", zstdAlgo, raw[:7])
		}
		clen := int(raw[0]) | int(raw[1])<<8 | int(raw[2])<<16
		next := raw[7+clen:]
		if next[3] != 1 || next[4]|next[5]|next[6] != 0 {
			t.Errorf("zstd=%v: the short packet's frame %x", zstdAlgo, next[:7])
		}
		clen2 := int(next[0]) | int(next[1])<<8 | int(next[2])<<16
		if b := next[7+clen2:]; b[3] != 0 {
			t.Errorf("zstd=%v: a command's frame numbered %d, want 0", zstdAlgo, b[3])
		}
		r, err := newCompSide(bufio.NewReader(bytes.NewReader(raw)), io.Discard, zstdAlgo, false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if want := append(append(append([]byte{}, long...), short...), big...); !bytes.Equal(got, want) {
			t.Errorf("zstd=%v: read back %d bytes, want %d", zstdAlgo, len(got), len(want))
		}
		// The client's side answers after the last number it read.
		var out bytes.Buffer
		r.w = &out
		_, _ = r.Write(short)
		if out.Bytes()[3] != 2 {
			t.Errorf("zstd=%v: the reply's frame numbered %d, want 2", zstdAlgo, out.Bytes()[3])
		}
		w.close()
		r.close()
	}
}

// fakeServer is a MySQL server enough for the front's tests: it offers
// TLS, compression and query attributes, signs anyone in, records each
// statement it is sent, and answers COM_STMT_PREPARE with an id and every
// other command with OK.
type fakeServer struct {
	mu    sync.Mutex
	stmts []string
	ln    net.Listener
	tls   *tls.Config
	ids   atomic.Uint32
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := selfSigned()
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{ln: ln, tls: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.stmts...)
}

const fakeCaps = capProtocol41 | capSSL | capCompress | 1<<15 /* secure connection */ | 1<<19 /* plugin auth */ |
	1<<21 /* plugin auth lenenc */ | myQueryAttributes | 1<<3 /* connect with db */ | 1<<17 /* multi results */ | 1<<24 /* deprecate EOF */

func (s *fakeServer) serve(raw net.Conn) {
	defer raw.Close()
	c := newConn(raw)
	g := []byte{10}
	g = append(g, "8.0.46-fake\x00"...)
	g = append(g, 1, 0, 0, 0)
	g = append(g, "abcdefgh\x00"...)
	g = binary.LittleEndian.AppendUint16(g, uint16(fakeCaps&0xffff))
	g = append(g, 0xff, 2, 0)
	g = binary.LittleEndian.AppendUint16(g, uint16(fakeCaps>>16))
	g = append(g, 21)
	g = append(g, make([]byte, 10)...)
	g = append(g, "ijklmnopqrst\x00"...)
	g = append(g, "mysql_native_password\x00"...)
	if _, err := c.Write(myPacket(0, g)); err != nil {
		return
	}
	resp, err := c.readPacket()
	if err != nil {
		return
	}
	caps := binary.LittleEndian.Uint32(resp.payload)
	seq := byte(2)
	if caps&capSSL != 0 && len(resp.payload) == 32 {
		ts := tls.Server(c, s.tls)
		if ts.Handshake() != nil {
			return
		}
		c = newConn(ts)
		if resp, err = c.readPacket(); err != nil {
			return
		}
		caps = binary.LittleEndian.Uint32(resp.payload)
		seq = 3
	}
	if _, err := c.Write(myPacket(seq, []byte{0, 0, 0, 2, 0, 0, 0})); err != nil {
		return
	}
	var r io.Reader = c
	var w io.Writer = c
	if caps&fakeCaps&capCompress != 0 {
		cs, err := newCompSide(c.r, c.Conn, false, false)
		if err != nil {
			return
		}
		r, w = cs, cs
	}
	br := bufio.NewReader(r)
	for {
		var h [4]byte
		if _, err := io.ReadFull(br, h[:]); err != nil {
			return
		}
		n := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
		body := make([]byte, n)
		if _, err := io.ReadFull(br, body); err != nil || n == 0 {
			return
		}
		switch body[0] {
		case 0x01:
			return
		case myComQuery:
			q := body[1:]
			if caps&myQueryAttributes != 0 {
				q = body[queryOffset(body):]
			}
			s.record(string(q))
		case myComStmtPrepare:
			s.record("PREPARE " + string(body[1:]))
			b := []byte{0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
			binary.LittleEndian.PutUint32(b[1:], s.ids.Add(1))
			if _, err := w.Write(myPacket(1, b)); err != nil {
				return
			}
			continue
		case myComStmtClose:
			continue
		}
		if _, err := w.Write(myPacket(1, []byte{0, 0, 0, 2, 0, 0, 0})); err != nil {
			return
		}
	}
}

func (s *fakeServer) record(q string) {
	s.mu.Lock()
	s.stmts = append(s.stmts, q)
	s.mu.Unlock()
}

// fakeMeta is a vector index on books, and counts the triggers' syncs.
type fakeMeta struct{ synced atomic.Int32 }

func (m *fakeMeta) HasIndexNamed(_ context.Context, _, tbl string) (bool, error) {
	return tbl == "books", nil
}

func (m *fakeMeta) HasVectorColumnNamed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (m *fakeMeta) EnsureTriggers(context.Context) error {
	m.synced.Add(1)
	return nil
}

func (m *fakeMeta) DropTriggersFor(context.Context, string) error { return nil }

// TestFrontSessions2545 (#2545): through the front, a standard MySQL
// driver's sessions, plain, over TLS and with the compressed protocol,
// have their statements rewritten and checked: text and prepared
// statements, and a refusal comes back as the driver's error.
func TestFrontSessions2545(t *testing.T) {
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
	meta := &fakeMeta{}
	f := &Front{Upstream: srv.ln.Addr().String(), Meta: meta, TLS: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	go func() { _ = f.Serve(ln) }()
	for _, params := range []string{"", "compress=true", "tls=skip-verify", "tls=skip-verify&compress=true"} {
		t.Run(params, func(t *testing.T) {
			before := len(srv.seen())
			db, err := sql.Open("mysql", fmt.Sprintf("u:p@tcp(%s)/lib?%s&interpolateParams=false", ln.Addr(), params))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := db.ExecContext(ctx, "CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY)"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "ALTER TABLE books FORCE"); err != nil {
				t.Fatal(err)
			}
			st, err := db.PrepareContext(ctx, "CREATE VECTOR INDEX i ON t(e) USING SCANN DISTANCE_MEASURE=COSINE")
			if err != nil {
				t.Fatal(err)
			}
			synced := meta.synced.Load()
			if _, err := st.ExecContext(ctx); err != nil {
				t.Fatal(err)
			}
			_ = st.Close()
			if meta.synced.Load() != synced+1 {
				t.Errorf("the prepared index's execution synced %d times", meta.synced.Load()-synced)
			}
			_, err = db.ExecContext(ctx, "CREATE TABLE big (e VECTOR(16001) USING VARBINARY)")
			var me *mysql.MySQLError
			if !errors.As(err, &me) || me.Number != 1074 {
				t.Errorf("16001 dimensions: %v, want error 1074", err)
			}
			// The session goes on after a refusal.
			if _, err := db.ExecContext(ctx, "SELECT 1"); err != nil {
				t.Fatal(err)
			}
			got := strings.Join(srv.seen()[before:], "\n")
			for _, want := range []string{"CREATE TABLE t (id INT PRIMARY KEY, e VARBINARY(12) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(e) = 12) COMMENT 'cloudsql_vector VECTOR(3) USING VARBINARY')",
				"CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'ALTER TABLE ', ' FORCE', ', ALGORITHM=INSTANT')",
				"PREPARE CALL mysql.cloudsql_vector_create_index(", "SELECT 1"} {
				if !strings.Contains(got, want) {
					t.Errorf("the server was not sent %q; it got\n%s", want, got)
				}
			}
			if strings.Contains(got, "16001") {
				t.Errorf("the refused statement reached the server:\n%s", got)
			}
		})
	}
}
