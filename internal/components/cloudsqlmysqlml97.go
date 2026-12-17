package components

import (
	"bytes"
	"fmt"
	"strings"
)

// Cloud SQL for MySQL 9.7's vector search (#3027), as
// docs.cloud.google.com/sql/docs/mysql/vector-search ("Version
// differences"), generate-manage-vector-embeddings, enable-vector-search
// and create-manage-vector-indexes give it (read 2026-12-16): embeddings
// are MySQL's own VECTOR type ("Community-based storage format"), whose
// STRING_TO_VECTOR and VECTOR_TO_STRING ("rendered in scientific notation,
// which is the community standard") are mysqld 9.7's built-ins; a table
// may have several vector columns unless it has a vector index; and
// cloudsql_vector is needed "only" for vector indexes and ANN search, not
// "to create and store vector embeddings", so vector_distance and the
// other KNN functions are on every 9.7 server. The image of every version
// carries the 9.7 SQL beside the 8.0/8.4 SQL; its build keeps the one of
// its own server's version (CloudSQLMySQLMLDockerfile).

// cloudSQLMySQL97KNN are the KNN distance functions every MySQL 9.7 server
// has, with cloudsql_vector on or off.
var cloudSQLMySQL97KNN = []string{"vector_distance", "cosine_distance", "dot_product", "l2_squared_distance"}

// cloudSQLMySQL97Builtins are the vector functions mysqld 9.7 has itself:
// CREATE FUNCTION of a loadable function of either name is its error 1585
// ("This function has the same name as a native function").
var cloudSQLMySQL97Builtins = []string{"string_to_vector", "vector_to_string"}

// cloudSQLMySQL97PKParts is MySQL 9.7's vector index's key (#3027): mysqld
// 9.7 takes no VECTOR column in a key ("Non-scalar (e.g., vector) column
// cannot be used as key", ER 6134), where 8.0/8.4's index is a 4-byte
// prefix of the VARBINARY column, so 9.7's is an index of the same name
// on the table's primary key columns, which a vector index requires.
const cloudSQLMySQL97PKParts = "DROP FUNCTION IF EXISTS mysql.cloudsql_vector_pk_parts;\n" +
	"CREATE DEFINER=`root`@`localhost` FUNCTION mysql.cloudsql_vector_pk_parts(in_db VARCHAR(64), in_table VARCHAR(64)) RETURNS TEXT " +
	"NOT DETERMINISTIC READS SQL DATA SQL SECURITY DEFINER RETURN (SELECT GROUP_CONCAT(CONCAT('`', REPLACE(COLUMN_NAME, '`', '``'), '`', " +
	"IF(SUB_PART IS NULL, '', CONCAT('(', SUB_PART, ')'))) ORDER BY SEQ_IN_INDEX SEPARATOR ', ') FROM information_schema.STATISTICS " +
	"WHERE TABLE_SCHEMA = in_db AND TABLE_NAME = in_table AND INDEX_NAME = 'PRIMARY');\n"

// cloudSQLMySQL97Edits are the edits that make vector-on.sql MySQL 9.7's:
// each old text occurs exactly once (cloudSQLMySQL97SQL checks it).
var cloudSQLMySQL97Edits = []struct{ old, new string }{
	// A vector embedding column is a VECTOR column: "The COMMENT
	// annotation and CONSTRAINT rule are no longer used to identify vector
	// embedding columns".
	{"IF v_type <> 'varbinary' OR v_extra LIKE '%GENERATED%' OR NOT EXISTS (SELECT 1 FROM information_schema.TABLE_CONSTRAINTS tc JOIN information_schema.CHECK_CONSTRAINTS cc ON cc.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA AND cc.CONSTRAINT_NAME = tc.CONSTRAINT_NAME WHERE tc.TABLE_SCHEMA = v_db AND tc.TABLE_NAME = in_table AND tc.CONSTRAINT_TYPE = 'CHECK' AND REPLACE(cc.CHECK_CLAUSE, ' ', '') LIKE CONCAT('%length(`', REPLACE(in_column, '`', '``'), '`)=', v_len, ')%')) THEN\n" +
		"\t\tSET v_msg = LEFT(CONCAT('Column ''', in_column, ''' is not a vector embedding column'), 128);\n" +
		"\t\tSIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;\n" +
		"\tEND IF;\n",
		"IF v_type <> 'vector' OR v_extra LIKE '%GENERATED%' THEN\n" +
			"\t\tSET v_msg = LEFT(CONCAT('Column ''', in_column, ''' is not a vector embedding column'), 128);\n" +
			"\t\tSIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;\n" +
			"\tEND IF;\n" +
			// "You are limited to one vector embedding column per table
			// only if you create an index on the table."
			"\tIF (SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND DATA_TYPE = 'vector') > 1 THEN\n" +
			"\t\tSIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1235, MESSAGE_TEXT = 'This version of MySQL doesn''t yet support ''a vector index on a table with more than one vector embedding column''';\n" +
			"\tEND IF;\n"},
	// The index's key (cloudSQLMySQL97PKParts), in
	// mysql.cloudsql_vector_create_index and
	// mysql.cloudsql_vector_preview_build.
	{"'` (`', REPLACE(in_column, '`', '``'), '`(4)) COMMENT", "'` (', mysql.cloudsql_vector_pk_parts(v_db, in_table), ') COMMENT"},
	{"'` (`', REPLACE(v_col, '`', '``'), '`(4)) COMMENT", "'` (', mysql.cloudsql_vector_pk_parts(v_db, v_tbl), ') COMMENT"},
	// No COMMENT or CONSTRAINT to keep: a table with no vector index is
	// not checked.
	{"SET v_vec = EXISTS (SELECT 1 FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND COLUMN_COMMENT LIKE 'cloudsql\\_vector VECTOR(%');",
		"SET v_vec = 0;"},
	// A table with a vector index keeps one vector column, the indexed
	// one: 8.0/8.4's index goes with its column, which 9.7's key does not
	// name, so dropping, renaming or retyping it is refused instead (a
	// SIGNAL's MESSAGE_TEXT is at most 128 characters)
	// (UNVERIFIED, re-read 2026-12-16: Google documents neither).
	{"\t\t\tELSEIF v_indexed = 0 THEN\n\t\t\t\tSET v_reason = NULL;\n",
		"\t\t\tELSEIF v_indexed = 0 THEN\n\t\t\t\tSET v_reason = NULL;\n" +
			"\t\t\tELSEIF (SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = v_shadow AND DATA_TYPE = 'vector') > 1 THEN\n" +
			"\t\t\t\tSET v_refuse = 'This version of MySQL doesn''t yet support ''more than one vector embedding column in a table with a vector index''';\n" +
			"\t\t\tELSEIF NOT EXISTS (SELECT 1 FROM information_schema.COLUMNS c JOIN mysql.cloudsql_vector_indexes v ON v.db = v_db AND v.tbl = in_table AND c.COLUMN_NAME = v.column_name WHERE c.TABLE_SCHEMA = v_db AND c.TABLE_NAME = v_shadow AND c.DATA_TYPE = 'vector') THEN\n" +
			"\t\t\t\tSET v_reason = 'You can''t drop, rename or retype the vector column of a table with a vector index. Drop the vector index first.';\n"},
}

// cloudSQLMySQL97SQL is MySQL 9.7's init.sql, vector-on.sql and
// vector-off.sql, made from 8.0/8.4's: the KNN functions in init (every
// server has them), no loadable string_to_vector or vector_to_string
// (mysqld's own), and the edits above.
func cloudSQLMySQL97SQL() (initSQL, on, off []byte, err error) {
	var b bytes.Buffer
	b.Write(cloudSQLMySQLMLInit)
	if !bytes.HasSuffix(cloudSQLMySQLMLInit, []byte("\n")) {
		b.WriteByte('\n')
	}
	for _, f := range cloudSQLMySQL97KNN {
		fmt.Fprintf(&b, "CREATE FUNCTION IF NOT EXISTS %s RETURNS REAL SONAME 'cloudsql_vector.so';\n", f)
	}
	initSQL = b.Bytes()

	s := string(cloudSQLMySQLVectorOn)
	for _, f := range append(append([]string{}, cloudSQLMySQL97Builtins...), cloudSQLMySQL97KNN...) {
		line := "CREATE FUNCTION IF NOT EXISTS " + f + " RETURNS "
		i := strings.Index(s, line)
		if i < 0 || strings.Count(s, line) != 1 {
			return nil, nil, nil, fmt.Errorf("vector-on.sql: %q is not there once", line)
		}
		j := strings.IndexByte(s[i:], '\n')
		s = s[:i] + s[i+j+1:]
	}
	for _, e := range cloudSQLMySQL97Edits {
		if n := strings.Count(s, e.old); n != 1 {
			return nil, nil, nil, fmt.Errorf("vector-on.sql: an edit's text is there %d times: %.60q", n, e.old)
		}
		s = strings.Replace(s, e.old, e.new, 1)
	}
	on = []byte(cloudSQLMySQL97PKParts + s)

	var o strings.Builder
	keep := map[string]bool{}
	for _, f := range append(append([]string{}, cloudSQLMySQL97Builtins...), cloudSQLMySQL97KNN...) {
		keep["DROP FUNCTION IF EXISTS "+f+";"] = true
	}
	n := 0
	for _, line := range strings.SplitAfter(string(cloudSQLMySQLVectorOff), "\n") {
		if keep[strings.TrimSpace(line)] {
			n++
			continue
		}
		o.WriteString(line)
	}
	if n != len(keep) {
		return nil, nil, nil, fmt.Errorf("vector-off.sql: %d of the %d drops to leave out are there", n, len(keep))
	}
	if !strings.HasSuffix(o.String(), "\n") && o.Len() > 0 {
		o.WriteByte('\n')
	}
	o.WriteString("DROP FUNCTION IF EXISTS mysql.cloudsql_vector_pk_parts;\n")
	off = []byte(o.String())
	return initSQL, on, off, nil
}
