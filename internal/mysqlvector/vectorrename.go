package mysqlvector

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
)

// A vector index follows its table's rename (#2506). Cloud SQL for MySQL
// lists the DDL a table with a vector index refuses
// (docs.cloud.google.com/sql/docs/mysql/vector-search, "Unsupported DDL
// operations on tables with vector indexes", read 2026-12-03): ALTER TABLE
// operations that need the copy algorithm or rebuild the table, dropping
// or changing the primary key, and moving the table to a general
// tablespace. RENAME TABLE and ALTER TABLE ... RENAME are none of these
// (InnoDB renames a table in its data dictionary, without a copy or a
// rebuild), so Cloud SQL allows them and the index stays with the table.
// mysqld's index does move; CloudBurrow's metadata, kept in
// mysql.cloudsql_vector_indexes under the table's name, follows it here.
//
// Each vector index's InnoDB INDEX_ID, which a rename (of the table, into
// another schema too, or of the index) keeps, is recorded in
// mysql.cloudsql_vector_index_ids. When the connector passes on the reply
// of a RENAME TABLE or an ALTER TABLE, and each time the server starts,
// a recorded index found under another name has its metadata row and
// INDEX_CONFIG moved there, its QUERIES and MUTATIONS counters carried
// to the new name, and its MUTATIONS triggers made again for it. mysqld
// refuses to rename a table with triggers into another schema (MySQL
// 1435, ER_TRG_IN_WRONG_SCHEMA), which a Cloud SQL table, having none,
// does not, so the connector drops the MUTATIONS triggers of the tables
// a rename names before it sends the statement; the reply, OK or error,
// has them made again.
// UNVERIFIED (re-read 2026-12-03, Google documents none of it): that information_schema.innodb_vector_indexes keeps
// QUERIES and MUTATIONS across a rename, and that a rename into another
// schema keeps the index. A change counted while the sync runs, between
// the counters' read and the new triggers, is lost.

// vectorIndexIDsDDL makes the table of the vector indexes' InnoDB ids.
const vectorIndexIDsDDL = "CREATE TABLE IF NOT EXISTS mysql.cloudsql_vector_index_ids (db VARCHAR(64) NOT NULL, tbl VARCHAR(64) NOT NULL, " +
	"index_id BIGINT UNSIGNED NOT NULL, PRIMARY KEY (db, tbl)) ENGINE=InnoDB"

// vectorKeyed is a vector index: its table, its name and its InnoDB
// INDEX_ID (0 when not recorded).
type vectorKeyed struct {
	db, tbl, index string
	id             uint64
}

type vectorTableKey struct{ db, tbl string }

func (k vectorKeyed) table() vectorTableKey { return vectorTableKey{k.db, k.tbl} }

// vectorMove is a vector index's metadata moving from one table (or
// index name) to another.
type vectorMove struct{ from, to vectorKeyed }

// vectorRenamePlan compares the recorded vector indexes with those mysqld
// has (live), and returns the indexes that moved, from their recorded
// name to the live one with the same INDEX_ID, and the ids to record: a
// live index under a row's own name whose id the row lacks or has
// another of (made before #2506, or dropped and made again). A row whose
// table another index moves to is replaced by it.
func vectorRenamePlan(rows, live []vectorKeyed) (moves []vectorMove, ids []vectorKeyed) {
	byID := map[uint64]vectorKeyed{}
	byName := map[vectorKeyed]vectorKeyed{}
	for _, l := range live {
		byID[l.id] = l
		byName[vectorKeyed{l.db, l.tbl, l.index, 0}] = l
	}
	moved := map[vectorTableKey]bool{}
	movedTo := map[vectorTableKey]bool{}
	for _, r := range rows {
		l, ok := byID[r.id]
		if r.id == 0 || !ok || l == r || movedTo[l.table()] {
			continue
		}
		moves = append(moves, vectorMove{r, l})
		moved[r.table()] = true
		movedTo[l.table()] = true
	}
	for _, r := range rows {
		if moved[r.table()] || movedTo[r.table()] {
			continue
		}
		if l, ok := byName[vectorKeyed{r.db, r.tbl, r.index, 0}]; ok && l.id != r.id {
			ids = append(ids, l)
		}
	}
	return moves, ids
}

// vectorCarried is a moved index's counters, to add under its new name.
type vectorCarried struct {
	key                string
	queries, mutations int64
	// treeMemory is the index's TREE_MEMORY when it was open in memory
	// (#2463), 0 when it was not.
	treeMemory int64
}

// followVectorRenames moves the metadata of every vector index mysqld
// now has under another name (#2506), records the ids of the others, and
// returns the counters to carry to the moved indexes' new names once
// their MUTATIONS triggers count under them.
func followVectorRenames(ctx context.Context, db *sql.DB) ([]vectorCarried, error) {
	if _, err := db.ExecContext(ctx, vectorIndexIDsDDL); err != nil {
		return nil, err
	}
	var rows, live []vectorKeyed
	scan := func(out *[]vectorKeyed) func(*sql.Rows) error {
		return func(r *sql.Rows) error {
			var k vectorKeyed
			err := r.Scan(&k.db, &k.tbl, &k.index, &k.id)
			*out = append(*out, k)
			return err
		}
	}
	if err := myRows(ctx, db, scan(&rows), "SELECT v.db, v.tbl, v.index_name, COALESCE(i.index_id, 0) FROM mysql.cloudsql_vector_indexes v "+
		"LEFT JOIN mysql.cloudsql_vector_index_ids i ON i.db = v.db AND i.tbl = v.tbl"); err != nil {
		return nil, err
	}
	if err := myRows(ctx, db, scan(&live), "SELECT s.TABLE_SCHEMA, s.TABLE_NAME, s.INDEX_NAME, ii.INDEX_ID FROM information_schema.STATISTICS s "+
		"JOIN information_schema.INNODB_TABLES it ON it.NAME = CONCAT(s.TABLE_SCHEMA, '/', s.TABLE_NAME) "+
		"JOIN information_schema.INNODB_INDEXES ii ON ii.TABLE_ID = it.TABLE_ID AND ii.NAME = s.INDEX_NAME "+
		"WHERE s.SEQ_IN_INDEX = 1 AND s.INDEX_COMMENT LIKE 'cloudsql_vector SCANN%'"); err != nil {
		return nil, err
	}
	moves, ids := vectorRenamePlan(rows, live)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, k := range ids {
		if _, err := tx.ExecContext(ctx, "REPLACE INTO mysql.cloudsql_vector_index_ids VALUES (?, ?, ?)", k.db, k.tbl, k.id); err != nil {
			return nil, err
		}
	}
	if len(moves) == 0 {
		return nil, commitTx(tx)
	}
	// Every moving row is read before any is replaced: a swap (a to t,
	// b to a, t to b) moves each onto the other's name.
	type moving struct {
		col, measure      string
		dim, leaves       int64
		config            sql.NullString
		queries, mutation int64
		loaded            int64
	}
	got := make([]moving, len(moves))
	for i, mv := range moves {
		g := &got[i]
		if err := tx.QueryRowContext(ctx, "SELECT v.column_name, v.dimension, v.dist_measure, v.num_leaves, c.config FROM mysql.cloudsql_vector_indexes v "+
			"LEFT JOIN mysql.cloudsql_vector_index_configs c ON c.db = v.db AND c.tbl = v.tbl WHERE v.db = ? AND v.tbl = ?", mv.from.db, mv.from.tbl).
			Scan(&g.col, &g.dim, &g.measure, &g.leaves, &g.config); err != nil {
			return nil, err
		}
		key := sqlString(mv.from.db + "." + mv.from.tbl)
		if err := tx.QueryRowContext(ctx, "SELECT cloudsql_vector_counter('q', "+key+", 0), cloudsql_vector_counter('m', "+key+", 0), cloudsql_vector_counter('l', "+key+", 0)").
			Scan(&g.queries, &g.mutation, &g.loaded); err != nil {
			return nil, err
		}
	}
	var carried []vectorCarried
	for i, mv := range moves {
		for _, t := range []vectorTableKey{mv.from.table(), mv.to.table()} {
			for _, table := range []string{"cloudsql_vector_indexes", "cloudsql_vector_index_configs", "cloudsql_vector_index_ids"} {
				if _, err := tx.ExecContext(ctx, "DELETE FROM mysql."+table+" WHERE db = ? AND tbl = ?", t.db, t.tbl); err != nil {
					return nil, err
				}
			}
			if _, err := tx.ExecContext(ctx, "DO cloudsql_vector_counter('r', "+sqlString(t.db+"."+t.tbl)+", 0)"); err != nil {
				return nil, err
			}
		}
		var mem int64
		if got[i].loaded != 0 {
			mem = vectorTreeMemory(got[i].leaves, got[i].dim, got[i].config)
		}
		carried = append(carried, vectorCarried{mv.to.db + "." + mv.to.tbl, got[i].queries, got[i].mutation, mem})
	}
	for i, mv := range moves {
		g, to := got[i], mv.to
		if _, err := tx.ExecContext(ctx, "INSERT INTO mysql.cloudsql_vector_indexes VALUES (?, ?, ?, ?, ?, ?, ?)",
			to.db, to.tbl, to.index, g.col, g.dim, g.measure, g.leaves); err != nil {
			return nil, err
		}
		if g.config.Valid {
			if _, err := tx.ExecContext(ctx, "INSERT INTO mysql.cloudsql_vector_index_configs VALUES (?, ?, ?)", to.db, to.tbl, g.config.String); err != nil {
				return nil, err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO mysql.cloudsql_vector_index_ids VALUES (?, ?, ?)", to.db, to.tbl, to.id); err != nil {
			return nil, err
		}
	}
	if err := commitTx(tx); err != nil {
		return nil, err
	}
	return carried, nil
}

func commitTx(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// carryVectorCounters adds the moved indexes' counters under their new
// names.
func carryVectorCounters(ctx context.Context, db *sql.DB, carried []vectorCarried) error {
	for _, c := range carried {
		key := sqlString(c.key)
		if _, err := db.ExecContext(ctx, "DO cloudsql_vector_counter('q', "+key+", "+strconv.FormatInt(c.queries, 10)+"), cloudsql_vector_counter('m', "+key+", "+strconv.FormatInt(c.mutations, 10)+")"); err != nil {
			return err
		}
		// The mutations above open the index; it stays open only if it
		// was (delta < 0 closes it).
		mem := c.treeMemory
		if mem <= 0 {
			mem = -1
		}
		if _, err := db.ExecContext(ctx, "DO cloudsql_vector_counter('l', "+key+", "+strconv.FormatInt(mem, 10)+")"); err != nil {
			return err
		}
	}
	return nil
}

// isVectorRename reports whether statement q renames a table: RENAME
// TABLE, or ALTER TABLE with a RENAME that is not RENAME COLUMN, INDEX or
// KEY.
func isVectorRename(q string) bool {
	w := sqlWords(blankComments(q))
	if len(w) >= 2 && w[0] == "RENAME" && (w[1] == "TABLE" || w[1] == "TABLES") {
		return true
	}
	if !vectorTriggersChange.MatchString(blankComments(q)) || len(w) == 0 || w[0] != "ALTER" {
		return false
	}
	for i, x := range w {
		if x != "RENAME" {
			continue
		}
		if i+1 == len(w) || (w[i+1] != "COLUMN" && w[i+1] != "INDEX" && w[i+1] != "KEY") {
			return true
		}
	}
	return false
}

// sqlWords is q's unquoted words, upper-cased; quoted strings and
// identifiers are left out.
func sqlWords(q string) []string {
	var out []string
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = skipQuoted(q, i)
		case isWordByte(c):
			j := i
			for j < len(q) && isWordByte(q[j]) {
				j++
			}
			out = append(out, strings.ToUpper(q[i:j]))
			i = j
		default:
			i++
		}
	}
	return out
}

// sqlIdentifiers is every name q could give a table: its bare words and
// backquoted identifiers, unquoted.
func sqlIdentifiers(q string) []string {
	var out []string
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == '`':
			j := skipQuoted(q, i)
			end := j - 1
			if end <= i || q[end] != '`' {
				end = j
			}
			out = append(out, strings.ReplaceAll(q[i+1:end], "``", "`"))
			i = j
		case c == '\'' || c == '"':
			i = skipQuoted(q, i)
		case isWordByte(c):
			j := i
			for j < len(q) && isWordByte(q[j]) {
				j++
			}
			out = append(out, q[i:j])
			i = j
		default:
			i++
		}
	}
	return out
}

func isWordByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// skipQuoted returns the index after the quoted string or identifier
// that starts at q[i]; a doubled quote stays inside it, as a backslash
// escape does in a string.
func skipQuoted(q string, i int) int {
	c := q[i]
	j := i + 1
	for j < len(q) {
		switch {
		case q[j] == '\\' && c != '`':
			j += 2
		case q[j] == c && j+1 < len(q) && q[j+1] == c:
			j += 2
		case q[j] == c:
			return j + 1
		default:
			j++
		}
	}
	return len(q)
}

// vectorRenameDrops is the DROP TRIGGER statements, among the existing
// MUTATIONS triggers on the tables named (table, as in
// information_schema.TRIGGERS.EVENT_OBJECT_TABLE), for those on a table
// whose name statement q has: compared without case, since
// lower_case_table_names may fold it.
func vectorRenameDrops(q string, existing []vectorTrigger, table []string) []string {
	names := map[string]bool{}
	for _, id := range sqlIdentifiers(blankComments(q)) {
		names[strings.ToLower(id)] = true
	}
	var out []string
	for i, tr := range existing {
		if names[strings.ToLower(table[i])] {
			out = append(out, "DROP TRIGGER IF EXISTS "+quoteIdent(tr.db)+"."+quoteIdent(tr.name))
		}
	}
	return out
}

// DropTriggersFor drops the MUTATIONS triggers of every table whose name
// rename statement q has, so that mysqld can move the table into another
// schema (#2506); the reply's sync makes them again. db is a connection to
// the server as its management account.
func DropTriggersFor(ctx context.Context, db *sql.DB, q string) error {
	var existing []vectorTrigger
	var table []string
	if err := myRows(ctx, db, func(r *sql.Rows) error {
		var tr vectorTrigger
		var t string
		err := r.Scan(&tr.db, &tr.name, &t)
		if strings.HasPrefix(tr.name, vectorTriggerPrefix) {
			existing = append(existing, tr)
			table = append(table, t)
		}
		return err
	}, "SELECT TRIGGER_SCHEMA, TRIGGER_NAME, EVENT_OBJECT_TABLE FROM information_schema.TRIGGERS WHERE TRIGGER_NAME LIKE 'cloudsql%'"); err != nil {
		return err
	}
	for _, s := range vectorRenameDrops(q, existing, table) {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// vectorTreeMemory is an index's TREE_MEMORY, as the server's
// mysql.cloudsql_vector_index_list gives it: a Preview index's
// (mysql.create_vector_index, #2666) is the memory its type takes, kept
// in its config, and a GA index's num_leaves * dimensions * 8.
func vectorTreeMemory(leaves, dim int64, config sql.NullString) int64 {
	if config.Valid {
		var c struct {
			Preview *struct {
				IndexMemory int64 `json:"index_memory"`
			} `json:"cloudsql_preview"`
		}
		if json.Unmarshal([]byte(config.String), &c) == nil && c.Preview != nil && c.Preview.IndexMemory > 0 {
			return c.Preview.IndexMemory
		}
	}
	return leaves * dim * 8
}
