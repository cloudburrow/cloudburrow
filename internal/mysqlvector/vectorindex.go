package mysqlvector

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Cloud SQL for MySQL's vector indexes (#2460), as
// docs.cloud.google.com/sql/docs/mysql/create-manage-vector-indexes,
// vector-search and search-filter-vector-embeddings give them (read
// 2026-12-03):
//
//	CREATE VECTOR INDEX index_name ON table_name(column_name) [USING SCANN]
//	    [QUANTIZER = SQ8] DISTANCE_MEASURE = L2_SQUARED | COSINE | DOT_PRODUCT
//	    [NUM_LEAVES = int_value]
//	ALTER TABLE tbl_name ADD VECTOR INDEX index_name(key_part) [index_option]
//
// SCANN and SQ8 are "the only supported value"; DISTANCE_MEASURE is
// required. The connector checks that grammar and turns the statement into
// a call of the server's mysql.cloudsql_vector_create_index
// (components/cloudsqlmysqlml/vector-on.sql), which enforces the
// documented limits against the table as it is: "at least 1,000 rows"
// with non-NULL embeddings, NUM_LEAVES no more than that, "one vector
// index per table", a primary key of none of the unsupported types, no
// partitioning; the table is read-only while the index is added
// (LOCK=SHARED). The index is a real secondary index of the table, so
// SHOW INDEX lists it and DROP INDEX / ALTER TABLE ... DROP INDEX drop it
// as Google's examples do. approx_distance searches it exactly, every
// leaf (NUM_LEAVES_TO_SEARCH = NUM_LEAVES): its results are the exact
// nearest neighbours, which a SCANN index approximates (UNVERIFIED, re-read 2026-12-03, that
// Cloud SQL's recall at these sizes is the same).

// vectorIdent is a MySQL identifier, quoted or not.
const vectorIdent = "(`(?:[^`]|``)+`|[A-Za-z0-9_$]+)"

var (
	createVectorIndex = regexp.MustCompile(`(?is)^\s*CREATE\s+VECTOR\s+(?:INDEX|KEY)\s+` + vectorIdent +
		`\s+ON\s+` + vectorIdent + `(?:\s*\.\s*` + vectorIdent + `)?\s*\(\s*` + vectorIdent + `\s*\)(.*?)[\s;]*$`)
	addVectorIndex = regexp.MustCompile(`(?is)^\s*ALTER\s+TABLE\s+` + vectorIdent + `(?:\s*\.\s*` + vectorIdent +
		`)?\s+ADD\s+VECTOR\s+(?:INDEX|KEY)\s+` + vectorIdent + `\s*\(\s*` + vectorIdent + `\s*\)(.*?)[\s;]*$`)
	vectorIndexOption = regexp.MustCompile(`(?is)^\s*(USING|QUANTIZER|DISTANCE_MEASURE|NUM_LEAVES)(\s*=\s*|\s+)([A-Za-z0-9_+-]+)`)
	vectorViews       = regexp.MustCompile("(?i)(?:\\binformation_schema|`information_schema`)\\s*\\.\\s*(?:`(innodb_(?:all_)?vector_indexes(?:_memory)?)`|(innodb_(?:all_)?vector_indexes(?:_memory)?)\\b)")
	vectorTable       = regexp.MustCompile(`(?is)^\s*(?:CREATE\s+(?:TEMPORARY\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?|ALTER\s+TABLE\s+)` +
		vectorIdent + `(?:\s*\.\s*` + vectorIdent + `)?`)
	vectorPartition = regexp.MustCompile(`(?i)\bPARTITION\s+BY\b`)
	vectorGenerated = regexp.MustCompile(`(?i)^\s*(?:NOT\s+NULL\s+|NULL\s+)?(?:GENERATED\s+ALWAYS\s+)?AS\s*\(`)
)

// blankComments is q with its comments (not executable ones) as spaces.
func blankComments(q string) string {
	b := []byte(q)
	for i := 0; i < len(b); {
		c := b[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(b) && b[j] != c {
				if b[j] == '\\' && c != '`' {
					j++
				}
				j++
			}
			i = j + 1
		case c == '#' || (c == '-' && strings.HasPrefix(string(b[i:]), "-- ")):
			for i < len(b) && b[i] != '\n' {
				b[i] = ' '
				i++
			}
		case c == '/' && strings.HasPrefix(string(b[i:]), "/*") && !strings.HasPrefix(string(b[i:]), "/*!"):
			end := strings.Index(string(b[i+2:]), "*/")
			stop := len(b)
			if end >= 0 {
				stop = i + 2 + end + 2
			}
			for ; i < stop; i++ {
				b[i] = ' '
			}
		default:
			i++
		}
	}
	return string(b)
}

// unquoteIdent is an identifier's name.
func unquoteIdent(s string) string {
	if strings.HasPrefix(s, "`") {
		return strings.ReplaceAll(s[1:len(s)-1], "``", "`")
	}
	return s
}

// sqlString is s as a MySQL string literal.
func sqlString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) + "'"
}

func vectorSyntaxError(near string) *VectorError {
	near = strings.TrimSpace(near)
	if len(near) > 80 {
		near = near[:80]
	}
	return &VectorError{Code: 1064, SQLState: "42000",
		Message: "You have an error in your SQL syntax; check the manual that corresponds to your MySQL server version for the right syntax to use near '" + near + "'"}
}

// rewriteVectorIndex turns CREATE VECTOR INDEX or ALTER TABLE ... ADD
// VECTOR INDEX into the server's mysql.cloudsql_vector_create_index call.
func rewriteVectorIndex(q string) (string, bool, *VectorError) {
	q = blankComments(q)
	var db, table, column, index, opts string
	if m := createVectorIndex.FindStringSubmatch(q); m != nil {
		index, column, opts = m[1], m[4], m[5]
		if m[3] != "" {
			db, table = m[2], m[3]
		} else {
			table = m[2]
		}
	} else if m := addVectorIndex.FindStringSubmatch(q); m != nil {
		index, column, opts = m[3], m[4], m[5]
		if m[2] != "" {
			db, table = m[1], m[2]
		} else {
			table = m[1]
		}
	} else {
		return q, false, vectorSyntaxError(q)
	}
	seen := map[string]bool{}
	measure, leaves := "", "NULL"
	for strings.TrimSpace(opts) != "" {
		m := vectorIndexOption.FindStringSubmatch(opts)
		if m == nil {
			return q, false, vectorSyntaxError(opts)
		}
		name, val := strings.ToUpper(m[1]), m[3]
		if seen[name] || (name == "USING" && strings.TrimSpace(m[2]) == "=") {
			return q, false, vectorSyntaxError(opts)
		}
		seen[name] = true
		switch name {
		case "USING":
			if !strings.EqualFold(val, "SCANN") {
				return q, false, &VectorError{Code: 1235, SQLState: "42000",
					Message: fmt.Sprintf("This version of MySQL doesn't yet support 'vector index type %s': SCANN is the only supported value", val)}
			}
		case "QUANTIZER":
			if !strings.EqualFold(val, "SQ8") {
				return q, false, &VectorError{Code: 1235, SQLState: "42000",
					Message: fmt.Sprintf("This version of MySQL doesn't yet support 'quantizer %s': SQ8 is the only supported value", val)}
			}
		case "DISTANCE_MEASURE":
			switch v := strings.ToUpper(val); v {
			case "L2_SQUARED", "COSINE", "DOT_PRODUCT":
				measure = v
			default:
				return q, false, &VectorError{Code: 1231, SQLState: "42000",
					Message: fmt.Sprintf("Variable 'DISTANCE_MEASURE' can't be set to the value of '%s'", val)}
			}
		case "NUM_LEAVES":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil || n < 1 {
				return q, false, &VectorError{Code: 1231, SQLState: "42000",
					Message: fmt.Sprintf("Variable 'NUM_LEAVES' can't be set to the value of '%s'", val)}
			}
			leaves = strconv.FormatInt(n, 10)
		}
		opts = opts[len(m[0]):]
	}
	if measure == "" {
		return q, false, &VectorError{Code: 1064, SQLState: "42000",
			Message: "DISTANCE_MEASURE is required for a vector index: L2_SQUARED, COSINE or DOT_PRODUCT"}
	}
	dbArg := "NULL"
	if db != "" {
		dbArg = sqlString(unquoteIdent(db))
	}
	return fmt.Sprintf("CALL mysql.cloudsql_vector_create_index(DATABASE(), %s, %s, %s, %s, %s, %s)", dbArg,
		sqlString(unquoteIdent(table)), sqlString(unquoteIdent(column)), sqlString(unquoteIdent(index)),
		sqlString(measure), leaves), true, nil
}

// rewriteVectorViews points information_schema.innodb_vector_indexes and
// innodb_all_vector_indexes at the server's views of them,
// mysql.cloudsql_innodb_vector_indexes and
// mysql.cloudsql_innodb_all_vector_indexes: mysqld takes no new
// information_schema tables without a plugin.
func rewriteVectorViews(q string, code []bool) (string, bool) {
	var b strings.Builder
	last := 0
	for _, m := range vectorViews.FindAllStringSubmatchIndex(q, -1) {
		if !code[m[0]] && (q[m[0]] != '`' || (m[0] > 0 && !code[m[0]-1])) {
			continue
		}
		name := ""
		if m[2] >= 0 {
			name = q[m[2]:m[3]]
		} else {
			name = q[m[4]:m[5]]
		}
		b.WriteString(q[last:m[0]])
		b.WriteString("mysql.cloudsql_" + strings.ToLower(name))
		last = m[1]
	}
	if last == 0 {
		return q, false
	}
	b.WriteString(q[last:])
	return b.String(), true
}

// vectorTableName is the table a CREATE TABLE or ALTER TABLE statement
// names, or "".
func vectorTableName(q string) string {
	m := vectorTable.FindStringSubmatch(q)
	if m == nil {
		return ""
	}
	if m[2] != "" {
		return unquoteIdent(m[2])
	}
	return unquoteIdent(m[1])
}

// vectorConstraint names the vector column's CHECK after its table, so a
// second vector column in the same table, in a later statement, is
// MySQL's ER_CHECK_CONSTRAINT_DUP_NAME (check constraint names are unique
// in a schema): Cloud SQL 8.0/8.4 "A table can only have one vector
// embedding column", and "adds a COMMENT and a CONSTRAINT" to it (its
// name and wording UNVERIFIED, re-read 2026-12-03).
func vectorConstraint(table string) string {
	if table == "" {
		return ""
	}
	const suffix = "_cloudsql_vector"
	if len(table)+len(suffix) > 64 {
		table = table[:64-len(suffix)]
	}
	return "CONSTRAINT `" + strings.ReplaceAll(table+suffix, "`", "``") + "` "
}

// vectorColumnRefusal refuses a vector column that is generated ("The
// vector embedding column can't be a generated column") or in a
// statement that partitions its table ("Table-level partitioning on tables
// with vector embedding columns isn't supported"); end is the end of the
// column's type.
func vectorColumnRefusal(q string, code []bool, end int) *VectorError {
	if vectorGenerated.MatchString(q[end:]) {
		return &VectorError{Code: 1235, SQLState: "42000",
			Message: "This version of MySQL doesn't yet support 'a generated vector embedding column'"}
	}
	for _, loc := range vectorPartition.FindAllStringIndex(q, -1) {
		if code[loc[0]] {
			return &VectorError{Code: 1235, SQLState: "42000",
				Message: "This version of MySQL doesn't yet support 'partitioning a table with a vector embedding column'"}
		}
	}
	return nil
}
