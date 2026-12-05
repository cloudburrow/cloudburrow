package sqladmin

import (
	"bufio"
	"context"
	"fmt"
	"hash/fnv"
	"io"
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
// TRIGGERS lists and a Cloud SQL table does not have. A trigger stays
// after DROP INDEX, counting for no index, until the table is dropped.

// vectorTriggerer is an engine that gives the indexed tables their
// MUTATIONS triggers.
type vectorTriggerer interface {
	EnsureVectorTriggers(ctx context.Context) error
}

// vectorTriggerSQL is the CREATE TRIGGER statements for the vector index
// on db.tbl's column col.
func vectorTriggerSQL(db, tbl, col string) []string {
	h := fnv.New32a()
	h.Write([]byte(tbl))
	qi := func(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
	key := sqlString(db + "." + tbl)
	count := "cloudsql_vector_counter('m', " + key + ", 1)"
	var out []string
	for _, ev := range []struct{ name, event, cond string }{
		{"i", "INSERT", "NEW." + qi(col) + " IS NULL"},
		{"u", "UPDATE", "OLD." + qi(col) + " <=> NEW." + qi(col)},
		{"d", "DELETE", "OLD." + qi(col) + " IS NULL"},
	} {
		name := fmt.Sprintf("cloudsql_vector_mutations_%08x_%s", h.Sum32(), ev.name)
		out = append(out, fmt.Sprintf("CREATE TRIGGER IF NOT EXISTS %s.%s AFTER %s ON %s.%s FOR EACH ROW DO IF(%s, 0, %s)",
			qi(db), qi(name), ev.event, qi(db), qi(tbl), ev.cond, count))
	}
	return out
}

// EnsureVectorTriggers gives every table with a vector index (#2470) its
// MUTATIONS triggers.
func (m *MySQL) EnsureVectorTriggers(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT v.db, v.tbl, v.column_name FROM mysql.cloudsql_vector_indexes v WHERE EXISTS "+
		"(SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name)")
	if err != nil {
		return myError(err)
	}
	var stmts []string
	for rows.Next() {
		var d, t, c string
		if err := rows.Scan(&d, &t, &c); err != nil {
			rows.Close()
			return myError(err)
		}
		stmts = append(stmts, vectorTriggerSQL(d, t, c)...)
	}
	rows.Close()
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return myError(err)
		}
	}
	return nil
}

// isVectorIndexCall reports whether a rewritten statement is the server's
// vector index creation.
func isVectorIndexCall(q string) bool {
	return strings.HasPrefix(q, "CALL mysql.cloudsql_vector_create_index(")
}

// copyVectorReplies copies the server's packets from up to the client;
// when armed (a vector index's creation was sent), a first reply packet
// that is OK runs onIndex before it is passed on, so the triggers exist
// before the client learns the index does (#2470). A compressed protocol
// is copied unchanged.
func copyVectorReplies(toClient io.Writer, up io.Reader, caps uint32, armed *atomic.Bool, onIndex func()) error {
	if caps&myCompress != 0 {
		_, err := io.Copy(toClient, up)
		return err
	}
	r := bufio.NewReader(up)
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
		pkt := make([]byte, 4+n)
		copy(pkt, hdr[:])
		if _, err := io.ReadFull(r, pkt[4:]); err != nil {
			return err
		}
		if hdr[3] == 1 && armed.Swap(false) && n > 0 && pkt[4] == 0x00 && onIndex != nil {
			onIndex()
		}
		if _, err := toClient.Write(pkt); err != nil {
			return err
		}
	}
}
