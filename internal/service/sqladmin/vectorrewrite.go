package sqladmin

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
)

// Cloud SQL for MySQL's vector columns (#2453). Google's
// "EMBEDDING_COLUMN_NAME VECTOR(VECTOR_DIMENSIONS) USING VARBINARY"
// (work-with-vectors, read 2026-12-03) is Cloud SQL's own grammar, which
// stock mysqld does not parse. Cloud SQL 8.0/8.4 stores such a column "in
// VARBINARY format", one float32 per dimension, and "adds a ... CONSTRAINT
// to the column": so the connector, which every Cloud SQL connector and
// the Auth Proxy reach, rewrites the type, on a server with cloudsql_vector
// on, to VARBINARY(4n) with a CHECK that each vector has exactly n
// dimensions, before mysqld parses the statement. Nothing else in the
// statement changes. Vector indexes (CREATE VECTOR INDEX, ADD VECTOR
// INDEX, #2460) become a call of the server's
// mysql.cloudsql_vector_create_index (vectorindex.go).

// VectorMaxDims is Cloud SQL 8.0/8.4's limit: "restricted to 16,000
// dimensions with no default."
const VectorMaxDims = 16000

const (
	myCompress        = 0x20
	myQueryAttributes = 1 << 27
	myComQuery        = 0x03
	myComStmtPrepare  = 0x16
	myMaxPayload      = 0xffffff
)

// VectorError is a statement the connector refuses itself, as MySQL's
// error packet gives it.
type VectorError struct {
	Code     uint16
	SQLState string
	Message  string
}

func (e *VectorError) Error() string { return e.Message }

func (e *VectorError) packet() []byte {
	b := []byte{0xff, byte(e.Code), byte(e.Code >> 8), '#'}
	b = append(b, e.SQLState...)
	return append(b, e.Message...)
}

var (
	vectorColumn = regexp.MustCompile("(?i)(`(?:[^`]|``)+`|[A-Za-z0-9_$]+)(\\s+)VECTOR\\s*\\(\\s*([0-9]+)\\s*\\)\\s*USING\\s+VARBINARY\\b")
	vectorIndex  = regexp.MustCompile(`(?i)\b(?:CREATE|ADD)\s+VECTOR\s+(?:INDEX|KEY)\b`)
)

// codeMask marks the bytes of q outside string literals, quoted
// identifiers and comments; executable comments (/*! ... */) are code.
func codeMask(q string) []bool {
	m := make([]bool, len(q))
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(q) {
				if q[j] == '\\' && c != '`' {
					j += 2
					continue
				}
				if q[j] == c {
					if j+1 < len(q) && q[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			i = j + 1
		case c == '#' || (c == '-' && strings.HasPrefix(q[i:], "-- ")):
			for i < len(q) && q[i] != '\n' {
				i++
			}
		case c == '/' && strings.HasPrefix(q[i:], "/*") && !strings.HasPrefix(q[i:], "/*!"):
			j := strings.Index(q[i+2:], "*/")
			if j < 0 {
				i = len(q)
			} else {
				i += j + 4
			}
		default:
			m[i] = true
			i++
		}
	}
	return m
}

// RewriteVectorSQL rewrites q's VECTOR(n) USING VARBINARY columns to the
// VARBINARY columns Cloud SQL stores them in. changed is false when q has
// none; err is set for a statement CloudBurrow refuses: a column of more
// than 16,000 dimensions, two vector columns in one statement ("one
// vector column per table"), a generated or partitioned vector column,
// or a vector index of an unsupported type (#2460).
func RewriteVectorSQL(q string) (out string, changed bool, err *VectorError) {
	upper := strings.ToUpper(q)
	if strings.Contains(upper, "APPROX_DISTANCE") {
		if out, ok := rewriteApproxDistance(q); ok {
			// #2463: approx_distance's search decision; the statement
			// has no vector DDL to rewrite, but may name the views.
			if out2, ok := rewriteVectorViews(out, codeMask(out)); ok {
				out = out2
			}
			return out, true, nil
		}
	}
	if !strings.Contains(upper, "VECTOR") {
		return q, false, nil
	}
	code := codeMask(q)
	for _, loc := range vectorIndex.FindAllStringIndex(q, -1) {
		if code[loc[0]] {
			return rewriteVectorIndex(q)
		}
	}
	if out, changed := rewriteVectorViews(q, code); changed {
		return out, true, nil
	}
	var b strings.Builder
	last, n := 0, 0
	table := vectorTableName(q)
	for _, m := range vectorColumn.FindAllStringSubmatchIndex(q, -1) {
		if !code[m[4]] || !code[m[4]+len("VECTOR")-1] {
			continue
		}
		if verr := vectorColumnRefusal(q, code, m[1]); verr != nil {
			return q, false, verr
		}
		name := q[m[2]:m[3]]
		dims, convErr := strconv.Atoi(q[m[6]:m[7]])
		if convErr != nil || dims > VectorMaxDims {
			return q, false, &VectorError{Code: 1074, SQLState: "42000",
				Message: fmt.Sprintf("Column length too big for column '%s' (max = %d)", strings.Trim(name, "`"), VectorMaxDims)}
		}
		if dims < 1 {
			return q, false, &VectorError{Code: 1064, SQLState: "42000",
				Message: fmt.Sprintf("Invalid vector dimension %d for column '%s': it must be between 1 and %d", dims, strings.Trim(name, "`"), VectorMaxDims)}
		}
		if n++; n > 1 {
			return q, false, &VectorError{Code: 1235, SQLState: "42000",
				Message: "This version of MySQL doesn't yet support 'more than one vector column in a table'"}
		}
		b.WriteString(q[last:m[0]])
		fmt.Fprintf(&b, "%s%sVARBINARY(%d) %sCHECK (octet_length(%s) = %d)", name, q[m[4]:m[5]], 4*dims, vectorConstraint(table), name, 4*dims)
		last = m[1]
	}
	if n == 0 {
		return q, false, nil
	}
	b.WriteString(q[last:])
	return b.String(), true, nil
}

// myClientConn is a MySQL client's connection after its handshake
// response, with the capabilities it asked for.
type myClientConn struct {
	net.Conn
	caps uint32
}

// copyVectorCommands copies a MySQL client's packets from client to up,
// rewriting its COM_QUERY and COM_STMT_PREPARE statements with
// RewriteVectorSQL; a statement it refuses is answered on toClient with
// an error packet and never sent. caps are the client's capabilities: a
// compressed protocol is copied unchanged.
func copyVectorCommands(up io.Writer, client io.Reader, toClient io.Writer, caps uint32) error {
	return copyVectorCommandsArmed(up, client, toClient, caps, nil)
}

// copyVectorCommandsArmed is copyVectorCommands, which also sets armed
// when it sends a vector index's creation (#2470), a DROP INDEX or an
// ALTER TABLE (#2475), for copyVectorReplies.
func copyVectorCommandsArmed(up io.Writer, client io.Reader, toClient io.Writer, caps uint32, armed *atomic.Bool) error {
	return copyVectorCommandsHooked(up, client, toClient, caps, armed, nil, nil)
}

// copyVectorCommandsHooked is copyVectorCommandsArmed, which, before it
// sends a statement renaming a table, runs beforeRename with it and sets
// always, so the reply, OK or error, syncs the triggers (#2506).
func copyVectorCommandsHooked(up io.Writer, client io.Reader, toClient io.Writer, caps uint32, armed, always *atomic.Bool, beforeRename func(string)) error {
	return copyVectorCommandsGuarded(up, client, toClient, caps, armed, always, beforeRename, nil)
}

// copyVectorCommandsGuarded is copyVectorCommandsHooked, which sends a
// statement altering a table whose name has a vector index (has) as the
// server's mysql.cloudsql_vector_alter call, which refuses the DDL Cloud
// SQL refuses on such a table (#2464).
func copyVectorCommandsGuarded(up io.Writer, client io.Reader, toClient io.Writer, caps uint32, armed, always *atomic.Bool, beforeRename func(string), has func(db, tbl string) bool) error {
	if caps&myCompress != 0 {
		_, err := io.Copy(up, client)
		return err
	}
	r := bufio.NewReader(client)
	var hdr [4]byte
	continued := false
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
		seq := hdr[3]
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return err
		}
		big := n == myMaxPayload
		if !continued && !big && seq == 0 && n > 0 && (body[0] == myComQuery || body[0] == myComStmtPrepare) {
			off := 1
			if body[0] == myComQuery && caps&myQueryAttributes != 0 {
				// parameter_count 0 and parameter_set_count 1: a query
				// with attributes is copied unchanged.
				if n >= 3 && body[1] == 0 && body[2] == 1 {
					off = 3
				} else {
					off = -1
				}
			}
			if off > 0 {
				out, changed, verr := RewriteVectorSQL(string(body[off:]))
				if verr != nil {
					if _, err := toClient.Write(myPacket(1, verr.packet())); err != nil {
						return err
					}
					continue
				}
				orig := ""
				if !changed && has != nil && body[0] == myComQuery {
					if g, ok := guardVectorDDL(out, has); ok {
						orig, out, changed = out, g, true
					}
				}
				if changed && len(out)+off < myMaxPayload {
					body = append(append([]byte{}, body[:off]...), out...)
				}
				if armed != nil && body[0] == myComQuery && (armsVectorTriggers(string(body[off:])) || (orig != "" && armsVectorTriggers(orig))) {
					armed.Store(true)
					if always != nil && isVectorRename(string(body[off:])) {
						if beforeRename != nil {
							beforeRename(string(body[off:]))
						}
						always.Store(true)
					}
				}
			}
		}
		continued = big
		if _, err := up.Write(myPacket(seq, body)); err != nil {
			return err
		}
	}
}
