package mysqlvector

import (
	"io"
	"regexp"
	"strings"
)

// Cloud SQL for MySQL 9.7's vector syntax (#3027), as
// docs.cloud.google.com/sql/docs/mysql/vector-search ("Version
// differences") and generate-manage-vector-embeddings give it (read
// 2026-12-16): an embedding column is MySQL's own VECTOR type, written
// "VECTOR([VECTOR_DIMENSIONS]) [USING VARBINARY]" ("declaring the
// VARBINARY keyword is optional and supported for backward
// compatibility"; the dimensions default to 2,048, up to 16,383, which
// mysqld 9.7 itself enforces), with no COMMENT or CONSTRAINT, and a table
// may have several unless it has a vector index (the server's
// mysql.cloudsql_vector_* procedures check that). mysqld 9.7 parses
// VECTOR(n) but not USING VARBINARY, so the front takes the clause off,
// with or without cloudsql_vector: "you aren't required to enable the
// cloudsql_vector to create and store vector embeddings". Vector indexes,
// approx_distance and NEAREST..TO are rewritten only with cloudsql_vector
// on ("you must enable the cloudsql_vector database flag ... to create
// vector indexes and perform ANN searches"); with it off they reach mysqld
// as they are, which refuses them.

// vectorType97 is a column of the VECTOR type: its name, the type with its
// dimensions, and USING VARBINARY when it is there.
var vectorType97 = regexp.MustCompile("(?i)(`(?:[^`]|``)+`|[A-Za-z0-9_$]+)(\\s+)VECTOR\\b(\\s*\\(\\s*[0-9]*\\s*\\))?(\\s*USING\\s+VARBINARY\\b)?")

// vectorIndexWord follows VECTOR in CREATE VECTOR INDEX and ADD VECTOR KEY.
var vectorIndexWord = regexp.MustCompile(`(?i)^\s*(?:INDEX|KEY)\b`)

// rewriteVectorColumns97 takes USING VARBINARY off q's VECTOR columns, and
// refuses a generated vector column or one in a statement that
// partitions its table, as 8.0/8.4's columns are (vectorColumnRefusal:
// the vector-search page's limitations name no version).
func rewriteVectorColumns97(q string) (string, bool, *VectorError) {
	if !strings.Contains(strings.ToUpper(q), "VECTOR") {
		return q, false, nil
	}
	code := codeMask(q)
	var b strings.Builder
	last, changed := 0, false
	for _, m := range vectorType97.FindAllStringSubmatchIndex(q, -1) {
		v := m[5] // VECTOR, after the name and its space
		if v >= len(q) || !code[v] || !code[m[1]-1] {
			continue
		}
		typeEnd := v + len("VECTOR")
		if m[6] >= 0 {
			typeEnd = m[7]
		}
		if m[8] < 0 && vectorIndexWord.MatchString(q[typeEnd:]) {
			continue
		}
		if verr := vectorColumnRefusal(q, code, m[1]); verr != nil {
			return q, false, verr
		}
		if m[8] >= 0 {
			b.WriteString(q[last:m[8]])
			last, changed = m[9], true
		}
	}
	if !changed {
		return q, false, nil
	}
	b.WriteString(q[last:])
	return b.String(), true, nil
}

// rewriteStatement97 is rewriteStatement on MySQL 9.7: the columns
// (rewriteVectorColumns97), then, with cloudsql_vector on, NEAREST..TO,
// approx_distance, the vector index statements and views, and the DDL a
// table with a vector index refuses, as on 8.0/8.4.
func (h *hooks) rewriteStatement97(q string) (string, bool, *VectorError) {
	src, changed, err := rewriteVectorColumns97(q)
	if err != nil {
		return q, false, err
	}
	if h.noVector {
		return src, changed, nil
	}
	nq, near, nerr := rewriteNearest(src, nearestLookup{sessionDB: h.session.get(), info: h.nearest, withColumn: h.withColumn})
	if nerr != nil {
		return q, false, nerr
	}
	if near {
		src, changed = nq, true
	}
	out, ch, verr := RewriteVectorSQL(src)
	if verr != nil {
		return q, false, verr
	}
	if ch || near {
		return out, true, nil
	}
	if h.has != nil {
		if g, ok := guardVectorDDL(src, h.guarded(src)); ok {
			return g, true, nil
		}
	}
	return src, changed, nil
}

// skipHandshakeSQL is what MySQL's server does for a client when it runs
// with --skip-character-set-client-handshake (#3027): it ignores the
// character set the client asks for and gives the session the global
// character_set_client, collation_connection and character_set_results
// (sql/auth/sql_authentication.cc's thd_init_client_charset, MySQL 8.0).
// mysqld 8.3 and later have no such option, and Cloud SQL lists the flag
// for every MySQL version (the flags page, re-read 2026-12-16), so on 8.4
// and 9.7 the front gives each session those values once the server has
// signed it in, and again after each COM_CHANGE_USER, whose character
// set mysqld would ignore the same way.
const skipHandshakeSQL = "SET SESSION character_set_client = @@GLOBAL.character_set_client, " +
	"collation_connection = @@GLOBAL.collation_connection, character_set_results = @@GLOBAL.character_set_results"

// skipHandshakeCommand is skipHandshakeSQL's COM_QUERY body: with
// CLIENT_QUERY_ATTRIBUTES, no attributes (parameter_count and
// parameter_set_count 0).
func skipHandshakeCommand(caps uint32) []byte {
	b := []byte{myComQuery}
	if caps&myQueryAttributes != 0 {
		b = append(b, 0, 1)
	}
	return append(b, skipHandshakeSQL...)
}

// readRawPacket reads one packet (its frames, headers included) from r.
func readRawPacket(r io.Reader) ([]byte, error) {
	var out []byte
	for {
		var h [4]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return nil, err
		}
		n := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
		buf := make([]byte, 4+n)
		copy(buf, h[:])
		if _, err := io.ReadFull(r, buf[4:]); err != nil {
			return nil, err
		}
		out = append(out, buf...)
		if n < myMaxPayload {
			return out, nil
		}
	}
}

// skipHandshake sends skipHandshakeSQL to the server on up and reads its
// answer from r: nil for its OK, the server's error message otherwise.
func skipHandshake(up io.Writer, r io.Reader, caps uint32) error {
	if _, err := up.Write(myPacket(0, skipHandshakeCommand(caps))); err != nil {
		return err
	}
	p, err := readRawPacket(r)
	if err != nil {
		return err
	}
	if len(p) > 4 && p[4] == 0xff {
		msg := ""
		if len(p) > 13 {
			msg = string(p[13:])
		}
		return &VectorError{Code: uint16(p[5]) | uint16(p[6])<<8, Message: "skip_character_set_client_handshake: " + msg}
	}
	return nil
}
