package mysqlvector

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

// TestNoVectorRewritesNothing3047: the front of a MySQL 8.4 server with
// only skip_character_set_client_handshake on (cloudsql_vector off)
// rewrites no statement, and asks the server's metadata nothing.
func TestNoVectorRewritesNothing3047(t *testing.T) {
	h := (&Front{Meta: &fakeMeta{}, NoVector: true}).hooks()
	h.session = &sessionDB{}
	if h.has != nil || h.vecCol != nil || h.nearest != nil || h.onIndex != nil || h.beforeRename != nil {
		t.Error("the front of a server with cloudsql_vector off reads or syncs the vector metadata")
	}
	for _, q := range []string{"CREATE TABLE t (e VECTOR(3) USING VARBINARY)",
		"CREATE VECTOR INDEX i ON books(e) USING SCANN DISTANCE_MEASURE=COSINE",
		"ALTER TABLE books ADD COLUMN x INT"} {
		if got, ch, err := h.rewriteStatement(q); ch || err != nil || got != q {
			t.Errorf("%q rewritten to %q (%v, %v)", q, got, ch, err)
		}
	}
	// With cloudsql_vector on, the same statement still is.
	on := (&Front{Meta: &fakeMeta{}}).hooks()
	on.session = &sessionDB{}
	if _, ch, err := on.rewriteStatement("CREATE TABLE t (e VECTOR(3) USING VARBINARY)"); !ch || err != nil {
		t.Errorf("with cloudsql_vector on the column was not rewritten (%v, %v)", ch, err)
	}
}

// TestSkipHandshakeChangeUser3047: with skip_character_set_client_handshake
// emulated, a COM_CHANGE_USER's OK is passed on only after the server has
// been sent skipHandshakeSQL again and has answered it; an ERR sends
// nothing.
func TestSkipHandshakeChangeUser3047(t *testing.T) {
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
	// Without the flag a COM_CHANGE_USER asks for nothing.
	h := &hooks{session: &sessionDB{}}
	cu := append([]byte{myComChangeUser}, "u\x00\x00db\x00"...)
	if err := copyCommands(io.Discard, bytes.NewReader(myPacket(0, cu)), io.Discard, 0, h); err != io.EOF || h.reinit.Load() {
		t.Errorf("without the flag: %v, reinit %v", err, h.reinit.Load())
	}
	if b := skipHandshakeCommand(myQueryAttributes); !bytes.Equal(b[:3], []byte{myComQuery, 0, 1}) || queryOffset(b) != 3 {
		t.Errorf("with query attributes: %q", b)
	}
}

// TestSkipHandshakeServerError3047: a server that refuses skipHandshakeSQL
// ends the session with its error.
func TestSkipHandshakeServerError3047(t *testing.T) {
	var up bytes.Buffer
	errPkt := myPacket(1, append([]byte{0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0'}, "denied"...))
	err := skipHandshake(&up, bytes.NewReader(errPkt), 0)
	var ve *VectorError
	if e, ok := err.(*VectorError); ok {
		ve = e
	}
	if ve == nil || ve.Code != 1045 || ve.Message != "skip_character_set_client_handshake: denied" {
		t.Errorf("%v", err)
	}
	if err := skipHandshake(io.Discard, bytes.NewReader(myPacket(1, []byte{0x00, 0, 0, 2, 0, 0, 0})), 0); err != nil {
		t.Errorf("an OK: %v", err)
	}
}

// TestFrontSkipHandshake3047: through the front, a MySQL 8.4 server with
// only skip_character_set_client_handshake on (NoVector), each session of
// a standard driver, plain, over TLS and compressed, is given the
// server's character sets once it is signed in, before its own first
// statement, which is sent as it is; without the flag, nothing is sent.
func TestFrontSkipHandshake3047(t *testing.T) {
	for _, skip := range []bool{true, false} {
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
		f := &Front{Upstream: srv.ln.Addr().String(), Meta: &fakeMeta{}, NoVector: true, SkipCharsetHandshake: skip,
			TLS: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
		go func() { _ = f.Serve(ln) }()
		for _, params := range []string{"", "compress=true", "tls=skip-verify", "tls=skip-verify&compress=true"} {
			t.Run(fmt.Sprintf("skip=%v/%s", skip, params), func(t *testing.T) {
				before := len(srv.seen())
				db, err := sql.Open("mysql", fmt.Sprintf("u:p@tcp(%s)/lib?%s&interpolateParams=false&charset=latin1", ln.Addr(), params))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				db.SetMaxOpenConns(1)
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				const q = "CREATE TABLE t (e VECTOR(3) USING VARBINARY)"
				if _, err := db.ExecContext(ctx, q); err != nil {
					t.Fatal(err)
				}
				got := srv.seen()[before:]
				if len(got) < 1 || got[len(got)-1] != q {
					t.Fatalf("the server got %q", got)
				}
				// The driver's own SET NAMES (charset=) comes after the front's.
				if first := got[0] == skipHandshakeSQL; first != skip {
					t.Errorf("the server got %q", got)
				}
				for _, s := range got[1:] {
					if s == skipHandshakeSQL {
						t.Errorf("the character sets were set twice: %q", got)
					}
				}
			})
		}
	}
}
