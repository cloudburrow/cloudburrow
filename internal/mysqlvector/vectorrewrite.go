package mysqlvector

import (
	"fmt"
	"io"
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
	if verr := vectorConstraintChange(q, code); verr != nil {
		return q, false, verr
	}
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
		// The COMMENT goes last in the column's definition: mysqld keeps
		// a column's last COMMENT, so a COMMENT of the user's cannot
		// replace it ("You can't modify or delete the comment or
		// constraint", vector-search, read 2026-12-12).
		end := columnDefinitionEnd(q, code, m[1])
		b.WriteString(q[m[1]:end])
		fmt.Fprintf(&b, " COMMENT '%s'", vectorComment(dims))
		last = end
	}
	if n == 0 {
		return q, false, nil
	}
	b.WriteString(q[last:])
	return b.String(), true, nil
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
	return copyCommands(up, client, toClient, caps, &hooks{armed: armed, always: always, beforeRename: beforeRename, has: has})
}

// vectorComment is the COMMENT a vector column carries: Cloud SQL "adds a
// special COMMENT annotation and CONSTRAINT rule to the column", and "the
// vector embedding column annotation is visible as a comment"
// (vector-search, work-with-vectors-preview, read 2026-12-12), so SHOW
// CREATE TABLE shows it. Its text is CloudBurrow's (UNVERIFIED, re-read 2026-12-12:
// Google gives none).
func vectorComment(dims int) string {
	return fmt.Sprintf("cloudsql_vector VECTOR(%d) USING VARBINARY", dims)
}

// columnDefinitionEnd is the end of the column definition that continues
// at from: the first comma or closing parenthesis outside parentheses,
// strings and comments, or the statement's end (trailing spaces and a
// semicolon excluded).
func columnDefinitionEnd(q string, code []bool, from int) int {
	depth := 0
	for i := from; i < len(q); i++ {
		if !code[i] {
			continue
		}
		switch q[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return trimDefinitionEnd(q, from, i)
			}
			depth--
		case ',':
			if depth == 0 {
				return trimDefinitionEnd(q, from, i)
			}
		case ';':
			if depth == 0 {
				return trimDefinitionEnd(q, from, i)
			}
		}
	}
	return trimDefinitionEnd(q, from, len(q))
}

func trimDefinitionEnd(q string, from, end int) int {
	for end > from && (q[end-1] == ' ' || q[end-1] == '\t' || q[end-1] == '\n' || q[end-1] == '\r') {
		end--
	}
	return end
}

var vectorConstraintDDL = regexp.MustCompile("(?i)\\b(DROP\\s+(?:CHECK|CONSTRAINT)|ALTER\\s+(?:CHECK|CONSTRAINT))\\s+(`(?:[^`]|``)+`|[A-Za-z0-9_$]+)")

// vectorConstraintChange refuses an ALTER TABLE that drops or alters a
// vector column's CONSTRAINT (vectorConstraint names it): "You can't
// modify or delete the comment or constraint" (vector-search, read
// 2026-12-12; the error's code and wording are CloudBurrow's, UNVERIFIED, re-read 2026-12-12).
func vectorConstraintChange(q string, code []bool) *VectorError {
	for _, m := range vectorConstraintDDL.FindAllStringSubmatchIndex(q, -1) {
		if !code[m[2]] {
			continue
		}
		name := unquoteIdent(q[m[4]:m[5]])
		if strings.HasSuffix(strings.ToLower(name), "_cloudsql_vector") {
			return &VectorError{Code: 1235, SQLState: "42000",
				Message: "This version of MySQL doesn't yet support 'modifying or dropping the constraint of a vector embedding column'"}
		}
	}
	return nil
}
