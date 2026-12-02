package alloydb

import (
	"strings"
	"testing"
)

func auditRec(msg string) []string {
	rec := make([]string, csvColumns)
	rec[csvSeverity], rec[csvMessage], rec[csvDatabase], rec[csvUser], rec[csvPID] = "LOG", msg, "finance", "alice", "2209692"
	rec[csvFrom], rec[csvBackend] = "10.0.0.7:5544", "client backend"
	return rec
}

// TestParseAudit2278: pgAudit's line becomes PgAuditEntry's fields, its
// placeholders Google's bracketed ones; another line is no record; a long
// statement is chunked.
func TestParseAudit2278(t *testing.T) {
	es, ok := parseAudit(auditRec(`AUDIT: SESSION,2,1,READ,SELECT,TABLE,public.revenue,"SELECT * FROM revenue WHERE a = 'x,y'",<not logged>`))
	if !ok || len(es) != 1 {
		t.Fatalf("parseAudit = %v, %v", es, ok)
	}
	e := es[0]
	if e.AuditType != "SESSION" || e.StatementID != 2 || e.SubstatementID != 1 || e.AuditClass != "READ" || e.Command != "SELECT" ||
		e.ObjectType != "TABLE" || e.Object != "public.revenue" || e.Statement != "SELECT * FROM revenue WHERE a = 'x,y'" ||
		e.Parameter != "[not logged]" || e.Database != "finance" || e.User != "alice" || e.DatabaseSessionID != 2209692 ||
		e.ChunkCount != 1 || e.ChunkIndex != 1 || e.Rows != -1 {
		t.Errorf("entry = %+v", e)
	}
	if es, _ := parseAudit(auditRec(`AUDIT: SESSION,1,1,MISC,SET,,,SET x = 1,<none>,0`)); es[0].Parameter != "[none]" || es[0].Rows != 0 {
		t.Errorf("<none> and rows: %+v", es[0])
	}
	if _, ok := parseAudit(auditRec("duration: 1.0 ms  statement: SELECT 1")); ok {
		t.Error("a duration line is not an audit record")
	}
	long := strings.Repeat("é", AuditChunkBytes)
	es, _ = parseAudit(auditRec(`AUDIT: SESSION,1,1,READ,SELECT,,,SELECT '` + long + `',<not logged>`))
	if len(es) < 2 || es[0].ChunkCount != int64(len(es)) || es[1].ChunkIndex != 2 || es[1].Parameter != "" {
		t.Fatalf("chunks = %d", len(es))
	}
	joined := ""
	for _, e := range es {
		if len(e.Statement) > AuditChunkBytes {
			t.Errorf("a chunk of %d bytes", len(e.Statement))
		}
		joined += e.Statement
	}
	if joined != "SELECT '"+long+"'" {
		t.Error("the chunks do not make up the statement")
	}
}

// TestObserveAuditRecord2278: with alloydb.enable_pgaudit on, an audit
// record is counted and kept for the sink, not postgres.log; off, it is
// dropped; the server's own socket sessions are not audited, nor are
// background workers' statements (no connection, user or database).
func TestObserveAuditRecord2278(t *testing.T) {
	mi := MetricInstance{Name: "projects/p/locations/l/clusters/c/instances/i", Project: "p", Instance: "i", Server: "s",
		Servers: []string{"s"}, NodeIDs: []string{"n0"}, Flags: map[string]string{"alloydb.enable_pgaudit": "on"}}
	st := newTelemetryState(mi)
	rec := auditRec(`AUDIT: SESSION,1,1,WRITE,INSERT,,,INSERT INTO t VALUES (1),<not logged>`)
	rec[csvTime] = "2026-11-29 10:00:00.000 UTC"
	if _, ok := st.observeRecord(rec, "cbadmin"); ok {
		t.Error("an audit record went to postgres.log")
	}
	if len(st.audits) != 1 || st.auditEntries != 1 || st.auditBytes == 0 || st.audits[0].NodeID != "n0" || st.audits[0].Project != "p" {
		t.Fatalf("audits = %+v, %d entries, %d bytes", st.audits, st.auditEntries, st.auditBytes)
	}
	local := append([]string{}, rec...)
	local[csvFrom] = "[local]"
	st.observeRecord(local, "cbadmin")
	worker := auditRec(`AUDIT: SESSION,1,1,READ,SELECT,,,SELECT to_regproc('scann_internal.maintenance_due'),<not logged>`)
	worker[csvTime], worker[csvFrom], worker[csvUser], worker[csvDatabase], worker[csvBackend] =
		rec[csvTime], "", "", "", "ScaNN index maintenance worker"
	if _, ok := st.observeRecord(worker, "cbadmin"); ok {
		t.Error("a background worker's audit record went to postgres.log")
	}
	st.instance.Flags["alloydb.enable_pgaudit"] = "off"
	st.observeRecord(rec, "cbadmin")
	if len(st.audits) != 1 || st.auditEntries != 1 {
		t.Errorf("own, background worker and pgaudit-off records were kept: %+v", st.audits)
	}
}
