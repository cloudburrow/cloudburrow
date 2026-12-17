package mysqlvector

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
)

// Cloud SQL for MySQL's MUTATIONS (#2470), as
// docs.cloud.google.com/sql/docs/mysql/information-schema gives it (read
// 2026-12-03): information_schema.innodb_vector_indexes.MUTATIONS is the
// "Number of DML operations on base table that resulted in updating the
// vector index". A stored procedure cannot create a trigger (MySQL 1303),
// so when the connector has turned a CREATE VECTOR INDEX into the server's
// mysql.cloudsql_vector_create_index call and the server answers it OK,
// the connector, before it passes that OK on, gives every indexed table
// AFTER INSERT, UPDATE and DELETE triggers, as the instance's admin user.
// Each counts, per row, a change the index sees: a row inserted or
// deleted with a non-NULL embedding, or an update that changes the
// embedding. The count is kept with QUERIES in mysqld's memory and starts
// at 0 when the index is made. UNVERIFIED (re-read 2026-12-03): that Cloud
// SQL counts rows rather than statements (Google's sample shows
// MUTATIONS: 1 without its DML), and the triggers' names, which SHOW
// TRIGGERS lists while the index exists and a Cloud SQL table does not
// have.
//
// The triggers follow the indexes (#2475): EnsureVectorTriggers makes
// those an index lacks and drops those of a table whose index is gone, or
// whose indexed column is now another (a trigger naming a column the
// table no longer has would fail every later change of it; the vector
// column's CHECK constraint, #2453, refuses that column's own drop or
// rename, MySQL error 3959). It runs
// when a vector index is made through the connector, when the connector
// passes on the OK of a DROP INDEX or an ALTER TABLE, and each time the
// server starts with cloudsql_vector on, which gives an index made before
// the triggers existed, or by a session that bypassed the connector, its
// triggers.

// vectorTriggerPrefix begins the name of every MUTATIONS trigger.
const vectorTriggerPrefix = "cloudsql_vector_mutations_"

// vectorTriggerEvents are the MUTATIONS triggers' suffixes, events and
// the condition, on the indexed column, under which a row does not count.
var vectorTriggerEvents = []struct{ suffix, event, skip string }{
	{"i", "INSERT", "NEW.%[1]s IS NULL"},
	{"u", "UPDATE", "OLD.%[1]s <=> NEW.%[1]s"},
	{"d", "DELETE", "OLD.%[1]s IS NULL"},
}

func quoteIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

// vectorTriggerNames are the names of the MUTATIONS triggers of the
// vector index on table tbl's column col: a hash of both, so the triggers
// of an index on another column have other names.
func vectorTriggerNames(tbl, col string) []string {
	h := fnv.New32a()
	h.Write([]byte(tbl))
	h.Write([]byte{0})
	h.Write([]byte(col))
	var out []string
	for _, ev := range vectorTriggerEvents {
		out = append(out, fmt.Sprintf("%s%08x_%s", vectorTriggerPrefix, h.Sum32(), ev.suffix))
	}
	return out
}

// vectorTriggerSQL is the CREATE TRIGGER statements for the vector index
// on db.tbl's column col.
func vectorTriggerSQL(db, tbl, col string) []string {
	count := "cloudsql_vector_counter('m', " + sqlString(db+"."+tbl) + ", 1)"
	var out []string
	for i, name := range vectorTriggerNames(tbl, col) {
		ev := vectorTriggerEvents[i]
		out = append(out, fmt.Sprintf("CREATE TRIGGER IF NOT EXISTS %s.%s AFTER %s ON %s.%s FOR EACH ROW DO IF(%s, 0, %s)",
			quoteIdent(db), quoteIdent(name), ev.event, quoteIdent(db), quoteIdent(tbl), fmt.Sprintf(ev.skip, quoteIdent(col)), count))
	}
	return out
}

// vectorIndexed is a table with a vector index, and the indexed column.
type vectorIndexed struct{ db, tbl, col string }

// vectorTrigger is an existing MUTATIONS trigger, in schema db.
type vectorTrigger struct{ db, name string }

// vectorTriggerPlan is the statements that make the MUTATIONS triggers
// match the vector indexes: a DROP TRIGGER for each existing trigger no
// index has, then the CREATE TRIGGER statements of each index whose
// triggers are not all there.
func vectorTriggerPlan(indexes []vectorIndexed, existing []vectorTrigger) []string {
	have := map[vectorTrigger]bool{}
	for _, tr := range existing {
		have[tr] = true
	}
	want := map[vectorTrigger]bool{}
	var creates []string
	for _, ix := range indexes {
		all := true
		for _, name := range vectorTriggerNames(ix.tbl, ix.col) {
			k := vectorTrigger{ix.db, name}
			want[k] = true
			all = all && have[k]
		}
		if !all {
			creates = append(creates, vectorTriggerSQL(ix.db, ix.tbl, ix.col)...)
		}
	}
	var out []string
	for _, tr := range existing {
		if !want[tr] {
			out = append(out, "DROP TRIGGER IF EXISTS "+quoteIdent(tr.db)+"."+quoteIdent(tr.name))
		}
	}
	return append(out, creates...)
}

// EnsureTriggers gives every table with a vector index (#2470) its
// MUTATIONS triggers, and drops the triggers no index has (#2475); db is
// a connection to the server as its management account.
func EnsureTriggers(ctx context.Context, db *sql.DB) error {
	// A renamed table's index takes its metadata with it first (#2506).
	carried, err := followVectorRenames(ctx, db)
	if err != nil {
		return err
	}
	// The indexed column is the index's own (its key part, the VARBINARY
	// column), which a renamed column changes, not the one recorded when
	// it was made. MySQL 9.7's index is on the primary key's columns
	// (#3027), whose vector column is the recorded one: the server
	// refuses to rename or drop it while the index is there.
	var indexes []vectorIndexed
	if err := myRows(ctx, db, func(r *sql.Rows) error {
		var ix vectorIndexed
		err := r.Scan(&ix.db, &ix.tbl, &ix.col)
		indexes = append(indexes, ix)
		return err
	}, "SELECT DISTINCT s.TABLE_SCHEMA, s.TABLE_NAME, IF(c.DATA_TYPE = 'varbinary', s.COLUMN_NAME, v.column_name) FROM mysql.cloudsql_vector_indexes v "+
		"JOIN information_schema.STATISTICS s ON s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name AND s.SEQ_IN_INDEX = 1 "+
		"JOIN information_schema.COLUMNS c ON c.TABLE_SCHEMA = s.TABLE_SCHEMA AND c.TABLE_NAME = s.TABLE_NAME AND c.COLUMN_NAME = s.COLUMN_NAME"); err != nil {
		return err
	}
	var existing []vectorTrigger
	if err := myRows(ctx, db, func(r *sql.Rows) error {
		var tr vectorTrigger
		err := r.Scan(&tr.db, &tr.name)
		if strings.HasPrefix(tr.name, vectorTriggerPrefix) {
			existing = append(existing, tr)
		}
		return err
	}, "SELECT TRIGGER_SCHEMA, TRIGGER_NAME FROM information_schema.TRIGGERS WHERE TRIGGER_NAME LIKE 'cloudsql%'"); err != nil {
		return err
	}
	for _, s := range vectorTriggerPlan(indexes, existing) {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return carryVectorCounters(ctx, db, carried)
}

// myRows runs query and calls scan on each of its rows.
func myRows(ctx context.Context, db *sql.DB, scan func(*sql.Rows) error, query string) error {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return nil
}

// isVectorIndexCall reports whether a rewritten statement is the server's
// vector index creation, or a call of one of the Preview procedures that
// create, rebuild or drop a vector index (#2666).
func isVectorIndexCall(q string) bool {
	return strings.HasPrefix(q, "CALL mysql.cloudsql_vector_create_index(") || isPreviewIndexCall(q)
}

// previewIndexCall matches CALL mysql.create_vector_index,
// mysql.alter_vector_index and mysql.drop_vector_index (#2666), in any
// case, with or without backquotes, after blankComments.
var previewIndexCall = regexp.MustCompile("(?is)^[\\s(]*CALL\\s+`?mysql`?\\s*\\.\\s*`?(?:create|alter|drop)_vector_index`?\\s*\\(")

// isPreviewIndexCall reports whether q calls one of the Preview vector
// index procedures, whose OK has the MUTATIONS triggers follow the
// indexes, as a CREATE VECTOR INDEX's or DROP INDEX's does.
func isPreviewIndexCall(q string) bool {
	return previewIndexCall.MatchString(blankComments(q))
}

// vectorTriggersChange matches the statements after whose OK the
// MUTATIONS triggers are made to follow the indexes again (#2475): DROP
// INDEX, and ALTER TABLE, which can drop an index, or drop or rename its
// column, or rename the table, as RENAME TABLE does (#2506).
var vectorTriggersChange = regexp.MustCompile(`(?is)^[\s(]*(?:DROP\s+INDEX|ALTER\s+(?:ONLINE\s+|IGNORE\s+)*TABLE|RENAME\s+TABLES?)\b`)

// armsVectorTriggers reports whether the OK of statement q, as sent to
// the server, has the connector sync the MUTATIONS triggers.
func armsVectorTriggers(q string) bool {
	return isVectorIndexCall(q) || vectorTriggersChange.MatchString(blankComments(q))
}

// copyVectorReplies copies the server's packets from up to the client;
// when armed (a vector index's creation, a DROP INDEX or an ALTER TABLE
// was sent), a first reply packet that is OK runs onIndex before it is
// passed on, so the triggers follow the indexes before the client learns
// of the change (#2470, #2475). A compressed protocol
// is copied unchanged.
func copyVectorReplies(toClient io.Writer, up io.Reader, caps uint32, armed *atomic.Bool, onIndex func()) error {
	return copyVectorRepliesHooked(toClient, up, caps, armed, nil, onIndex)
}

// copyVectorRepliesHooked is copyVectorReplies, where a first reply
// packet of any kind runs onIndex when always is set: a rename's, whose
// MUTATIONS triggers the connector dropped before sending it, so an
// error has them made again too (#2506).
func copyVectorRepliesHooked(toClient io.Writer, up io.Reader, caps uint32, armed, always *atomic.Bool, onIndex func()) error {
	return copyReplies(toClient, up, caps, &hooks{armed: armed, always: always, onIndex: onIndex})
}
