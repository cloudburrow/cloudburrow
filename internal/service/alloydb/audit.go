package alloydb

import (
	"encoding/csv"
	"strconv"
	"strings"
	"time"
)

// pgAudit's audit records (#2278). With alloydb.enable_pgaudit on, an
// instance's server loads pgaudit (components.WithAlloyDBPgAudit), which
// writes each record to the server's log as a LOG line "AUDIT: ..."; the
// collector reads them there, as it reads the other lines, and hands each
// to the audit sink in place of postgres.log, as Google sends them "to
// Cloud Logging as Data Access audit logs"
// (docs.cloud.google.com/alloydb/docs/pgaudit/view-audit-log, read
// 2026-11-29): protoPayload.request is a
// google.cloud.alloydb.audit.v1.PgAuditEntry, its fields those the page
// shows. Each node counts the records' bytes and entries it processed, and
// the bytes of its log it has not read yet, for the
// node/database/logging/audit/* metrics.

// AuditEntry is one pgAudit record, as PgAuditEntry's fields.
type AuditEntry struct {
	// Instance is the instance's full name; Project, Location, Cluster and
	// InstanceID its parts; NodeID the node whose server wrote it.
	Instance, Project, Location, Cluster, InstanceID, NodeID string
	At                                                       time.Time
	AuditType, AuditClass, Command, ObjectType, Object       string
	Statement, Parameter                                     string
	StatementID, SubstatementID                              int64
	Database, User                                           string
	// DatabaseSessionID is the backend's process ID.
	DatabaseSessionID int64
	// ChunkIndex (from 1) of ChunkCount: a statement and parameter longer
	// than AuditChunkBytes are split into chunks of it.
	ChunkIndex, ChunkCount int64
	// Rows is pgaudit.log_rows' figure, -1 when it is not logged.
	Rows int64
}

// AuditChunkBytes is the most of a statement and of its parameters one
// entry carries. UNVERIFIED (re-read 2026-11-29:
// docs.cloud.google.com/alloydb/docs/pgaudit/view-audit-log and
// pgaudit/about): Google documents chunking of statement and parameter
// (chunkCount, chunkIndex from 1) and that "the maximum size for a single
// audit record is 1 MB" but no chunk size; this one keeps an entry under
// Cloud Logging's 256 KB entry limit.
const AuditChunkBytes = 100 * 1024

// auditPrefix starts pgAudit's log lines (pgaudit.c: "AUDIT: ").
const auditPrefix = "AUDIT: "

// parseAudit reads one csvlog record's pgAudit line into its entries
// (more than one when chunked); ok is false for any other line. pgAudit's
// line is CSV: AUDIT_TYPE, STATEMENT_ID, SUBSTATEMENT_ID, CLASS,
// COMMAND, OBJECT_TYPE, OBJECT_NAME, STATEMENT, PARAMETER, and ROWS with
// pgaudit.log_rows on (pgAudit's README, "Format").
func parseAudit(rec []string) ([]AuditEntry, bool) {
	msg, ok := strings.CutPrefix(rec[csvMessage], auditPrefix)
	if !ok || rec[csvSeverity] != "LOG" && !strings.HasPrefix(rec[csvSeverity], "DEBUG") && rec[csvSeverity] != "INFO" &&
		rec[csvSeverity] != "NOTICE" && rec[csvSeverity] != "WARNING" {
		return nil, false
	}
	r := csv.NewReader(strings.NewReader(msg))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	f, err := r.Read()
	if err != nil || len(f) < 9 {
		return nil, false
	}
	stmtID, _ := strconv.ParseInt(f[1], 10, 64)
	subID, _ := strconv.ParseInt(f[2], 10, 64)
	pid, _ := strconv.ParseInt(rec[csvPID], 10, 64)
	rows := int64(-1)
	if len(f) > 9 {
		if n, err := strconv.ParseInt(f[9], 10, 64); err == nil {
			rows = n
		}
	}
	// Google's placeholders are bracketed ("[not logged]", "[none]",
	// view-audit-log); pgAudit writes them in angle brackets.
	param := f[8]
	switch param {
	case "<not logged>":
		param = "[not logged]"
	case "<none>":
		param = "[none]"
	}
	base := AuditEntry{AuditType: f[0], StatementID: stmtID, SubstatementID: subID, AuditClass: f[3], Command: f[4],
		ObjectType: f[5], Object: f[6], Database: rec[csvDatabase], User: rec[csvUser], DatabaseSessionID: pid, Rows: rows}
	stmts, params := chunks(f[7]), chunks(param)
	n := max(len(stmts), len(params))
	out := make([]AuditEntry, 0, n)
	for i := 0; i < n; i++ {
		e := base
		e.ChunkIndex, e.ChunkCount = int64(i+1), int64(n)
		if i < len(stmts) {
			e.Statement = stmts[i]
		}
		if i < len(params) {
			e.Parameter = params[i]
		}
		out = append(out, e)
	}
	return out, true
}

// chunks splits s into AuditChunkBytes pieces, not splitting a UTF-8
// character; "" is one empty piece.
func chunks(s string) []string {
	if len(s) <= AuditChunkBytes {
		return []string{s}
	}
	var out []string
	for len(s) > AuditChunkBytes {
		n := AuditChunkBytes
		for n > 0 && s[n]&0xC0 == 0x80 {
			n--
		}
		out = append(out, s[:n])
		s = s[n:]
	}
	return append(out, s)
}

// SetAuditSink has the collector hand every pgAudit record to sink.
func (s *Server) SetAuditSink(sink func(AuditEntry)) {
	s.telMu.Lock()
	defer s.telMu.Unlock()
	s.auditSink = sink
}

// recordBytes is a csvlog record's size, as the server wrote it: its
// fields, their separators and its newline.
func recordBytes(rec []string) int64 {
	n := int64(len(rec))
	for _, f := range rec {
		n += int64(len(f))
	}
	return n
}
