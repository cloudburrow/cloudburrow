package sqladmin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestRewriteVectorSQL2453(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"CREATE TABLE books (id INT PRIMARY KEY, title TEXT, embedding VECTOR(3) USING VARBINARY)",
			"CREATE TABLE books (id INT PRIMARY KEY, title TEXT, embedding VARBINARY(12) CONSTRAINT `books_cloudsql_vector` CHECK (octet_length(embedding) = 12))"},
		{"alter table t add column `my col` vector( 768 )  using varbinary not null",
			"alter table t add column `my col` VARBINARY(3072) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(`my col`) = 3072) not null"},
		{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(16000) USING VARBINARY)",
			"CREATE TABLE t (id INT PRIMARY KEY, e VARBINARY(64000) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(e) = 64000))"},
	} {
		got, changed, err := RewriteVectorSQL(c.in)
		if err != nil || !changed || got != c.want {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want %q", c.in, got, changed, err, c.want)
		}
	}
	// Strings, quoted names and comments are not rewritten.
	for _, q := range []string{
		"SELECT 'e VECTOR(3) USING VARBINARY'",
		"SELECT \"x VECTOR(3) USING VARBINARY\"",
		"SELECT 1 /* e VECTOR(3) USING VARBINARY */",
		"SELECT 1 -- e VECTOR(3) USING VARBINARY",
		"SELECT vector_to_string(embedding) FROM books",
		"INSERT INTO books VALUES (1, string_to_vector('[1,2,3]'))",
	} {
		if got, changed, err := RewriteVectorSQL(q); changed || err != nil || got != q {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want it unchanged", q, got, changed, err)
		}
	}
	for _, c := range []struct {
		in   string
		code uint16
		msg  string
	}{
		{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(16001) USING VARBINARY)", 1074, "Column length too big for column 'e' (max = 16000)"},
		{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(0) USING VARBINARY)", 1064, "Invalid vector dimension 0"},
		{"CREATE TABLE t (id INT PRIMARY KEY, a VECTOR(3) USING VARBINARY, b VECTOR(3) USING VARBINARY)", 1235, "more than one vector column"},
		// #2460: vector indexes are built (TestRewriteVectorIndex2460);
		// another index type is refused.
		{"CREATE VECTOR INDEX i ON books(embedding) USING IVF DISTANCE_MEASURE = COSINE", 1235, "SCANN is the only supported value"},
	} {
		_, _, err := RewriteVectorSQL(c.in)
		if err == nil || err.Code != c.code || !strings.Contains(err.Message, c.msg) {
			t.Errorf("RewriteVectorSQL(%q) error = %v; want %d %q", c.in, err, c.code, c.msg)
		}
	}
}

func TestCopyVectorCommands2453(t *testing.T) {
	var in bytes.Buffer
	// Handshake-phase packet (sequence 1) and an auth continuation are
	// copied as they are; commands (sequence 0) are rewritten.
	in.Write(myPacket(1, []byte("handshake VECTOR(3) USING VARBINARY")))
	in.Write(myPacket(0, append([]byte{myComQuery}, "CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(2) USING VARBINARY)"...)))
	in.Write(myPacket(0, append([]byte{myComStmtPrepare}, "ALTER TABLE t ADD f VECTOR(1) USING VARBINARY"...)))
	in.Write(myPacket(0, append([]byte{myComQuery}, "CREATE VECTOR INDEX i ON t(e) USING HNSW DISTANCE_MEASURE=COSINE"...)))
	in.Write(myPacket(0, append([]byte{myComQuery}, "SELECT 1"...)))
	var up, client bytes.Buffer
	if err := copyVectorCommands(&up, &in, &client, 0); err != io.EOF {
		t.Fatalf("copyVectorCommands: %v", err)
	}
	var want bytes.Buffer
	want.Write(myPacket(1, []byte("handshake VECTOR(3) USING VARBINARY")))
	want.Write(myPacket(0, append([]byte{myComQuery}, "CREATE TABLE t (id INT PRIMARY KEY, e VARBINARY(8) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(e) = 8))"...)))
	want.Write(myPacket(0, append([]byte{myComStmtPrepare}, "ALTER TABLE t ADD f VARBINARY(4) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(f) = 4)"...)))
	want.Write(myPacket(0, append([]byte{myComQuery}, "SELECT 1"...)))
	if !bytes.Equal(up.Bytes(), want.Bytes()) {
		t.Errorf("sent to the server:\n%q\nwant\n%q", up.Bytes(), want.Bytes())
	}
	// An index type other than SCANN is refused with an error packet, sequence 1.
	got := client.Bytes()
	if len(got) < 13 || got[3] != 1 || got[4] != 0xff || got[5] != 0xd3 || got[6] != 0x04 || string(got[8:13]) != "42000" {
		t.Errorf("answer to the client: %q", got)
	}

	// With query attributes, the statement follows count 0 and set 1.
	in.Reset()
	up.Reset()
	in.Write(myPacket(0, append([]byte{myComQuery, 0, 1}, "CREATE TABLE t (e VECTOR(1) USING VARBINARY)"...)))
	_ = copyVectorCommands(&up, &in, &client, myQueryAttributes)
	if want := myPacket(0, append([]byte{myComQuery, 0, 1}, "CREATE TABLE t (e VARBINARY(4) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(e) = 4))"...)); !bytes.Equal(up.Bytes(), want) {
		t.Errorf("with query attributes: %q", up.Bytes())
	}

	// The compressed protocol is copied unchanged.
	in.Reset()
	up.Reset()
	raw := myPacket(0, append([]byte{myComQuery}, "CREATE TABLE t (e VECTOR(1) USING VARBINARY)"...))
	in.Write(raw)
	_ = copyVectorCommands(&up, &in, &client, myCompress)
	if !bytes.Equal(up.Bytes(), raw) {
		t.Errorf("compressed: %q", up.Bytes())
	}
}

func TestVectorFlag2453(t *testing.T) {
	on := []Flag{{Name: VectorFlag, Value: "on"}}
	for _, c := range []struct {
		version string
		ok      bool
	}{{"MYSQL_8_0", true}, {"MYSQL_8_0_36", true}, {"MYSQL_8_0_41", true}, {"MYSQL_8_4", true},
		{"MYSQL_8_0_35", false}, {"MYSQL_8_0_18", false}, {"MYSQL_5_7", false}, {"MYSQL_5_6", false}, {"POSTGRES_16", false}} {
		err := vectorRefusal(Spec{DatabaseVersion: c.version, Flags: on})
		if (err == nil) != c.ok {
			t.Errorf("%s: vectorRefusal = %v", c.version, err)
		}
		if err != nil && (!strings.Contains(err.Error(), "8.0.36") || statusOf(err) != http.StatusBadRequest) {
			t.Errorf("%s: refusal %v", c.version, err)
		}
	}
	if !(Spec{DatabaseVersion: "MYSQL_8_0", Flags: on}).VectorOn() || (Spec{DatabaseVersion: "MYSQL_8_0", Flags: []Flag{{Name: VectorFlag, Value: "off"}}}).VectorOn() ||
		(Spec{DatabaseVersion: "MYSQL_8_0"}).VectorOn() || (Spec{DatabaseVersion: "POSTGRES_16", Flags: on}).VectorOn() {
		t.Error("VectorOn")
	}
	body := func(name, value string) instanceBody {
		var b instanceBody
		if err := json.Unmarshal([]byte(`{"settings":{"databaseFlags":[{"name":"`+name+`","value":"`+value+`"}]}}`), &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, v := range []string{"on", "OFF"} {
		if err := body(VectorFlag, v).unsupported(); err != nil {
			t.Errorf("cloudsql_vector=%s: %v", v, err)
		}
	}
	if err := body(VectorFlag, "yes").unsupported(); err == nil || statusOf(err) != http.StatusBadRequest {
		t.Errorf("cloudsql_vector=yes: %v", err)
	}
	// Its memory flag is served since #2460 (TestVectorFlags2460).
	if err := body("cloudsql_vector_max_mem_size", "1073741824").unsupported(); err != nil {
		t.Errorf("cloudsql_vector_max_mem_size: %v", err)
	}
}
