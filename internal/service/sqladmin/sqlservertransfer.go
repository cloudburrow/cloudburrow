package sqladmin

// SQL Server's SQL file imports and transaction log exports (#1916).
//
// Cloud SQL for SQL Server imports SQL files and imports and exports BAK
// files: "Importing databases using BAK and SQL files. Exporting databases
// using BAK files" (docs.cloud.google.com/sql/docs/sqlserver/import-export,
// read 2026-11-28). "Exporting from Cloud SQL to a SQL dump file isn't
// supported for SQL Server" (import-export/import-export-sql), and "CSV is
// not currently supported in Cloud SQL for SQL Server" (faq): those are
// refused 400, as Google refuses them.
//
// A SQL file is run as sqlcmd runs one: batches separated by GO lines, on
// one session that starts in importContext.database ("a USE statement in
// the file overrides the database", import-export-sql).
//
// A transaction log export (bakExportOptions.bakType TLOG) writes the log
// backups of the database's point-in-time recovery log chain
// (sqlserverlog.go) between exportLogStartTime and exportLogEndTime into
// the folder uri names, leaving out any file already there: "Cloud SQL
// doesn't export any log files that already exist in the destination
// repeatedly" (import-export-bak).

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// sqlServerFileTypeRefusal is Google's refusal of fileType on a SQL Server
// instance's export or import, or nil for BAK and an import's SQL.
func sqlServerFileTypeRefusal(ft string, export bool) error {
	switch {
	case ft == "CSV":
		return Errorf(http.StatusBadRequest, "Invalid request: CSV is not supported in Cloud SQL for SQL Server; "+
			"a SQL Server instance imports BAK and SQL files and exports BAK files.")
	case ft == "SQL" && export:
		return Errorf(http.StatusBadRequest, "Invalid request: SQL Server instances: you must specify one database to be exported, "+
			"and the fileType must be BAK. Exporting to a SQL dump file isn't supported for SQL Server.")
	}
	return nil
}

// msBatchSep is sqlcmd's batch separator: GO alone on its line, with an
// optional count.
var msBatchSep = regexp.MustCompile(`(?i)^\s*GO(?:\s+(\d+))?\s*(?:--.*)?$`)

// SplitBatches splits a SQL file into sqlcmd's batches, each repeated as
// many times as its GO's count says.
func SplitBatches(r io.Reader) ([]string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 64<<20)
	var out []string
	var cur strings.Builder
	flush := func(times int) {
		b := cur.String()
		cur.Reset()
		if strings.TrimSpace(b) == "" {
			return
		}
		for i := 0; i < times; i++ {
			out = append(out, b)
		}
	}
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if m := msBatchSep.FindStringSubmatch(line); m != nil {
			n := 1
			if m[1] != "" {
				n, _ = strconv.Atoi(m[1])
			}
			flush(n)
			continue
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	flush(1)
	return out, nil
}

// importMSSQL is instances.import of a SQL file into database, an
// existing database of the SQL Server instance.
func (s *Server) importMSSQL(base, project string, e Engine, raw []byte, database, uri, bucket, object string) (any, error) {
	if database == "" {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: importContext.database, the existing database the SQL file is "+
			"imported into, is required.")
	}
	if err := checkName("database", database); err != nil {
		return nil, err
	}
	m, _, _, _, err := s.msOf(e.Instance())
	if err != nil {
		return nil, err
	}
	if err := s.msWritable(e.Instance()); err != nil {
		return nil, err
	}
	if err := s.busy(e.Instance()); err != nil {
		return nil, err
	}
	ctxJSON := transferContextJSON(raw, "importContext", "sql#importContext", "SQL")
	return s.transfer(base, project, e, "IMPORT", "importContext", ctxJSON, func(ctx context.Context) error {
		dbs, err := m.ListDatabases(ctx)
		if err != nil {
			return err
		}
		found := false
		for _, d := range dbs {
			found = found || strings.EqualFold(d.Name, database)
		}
		if !found {
			// "the database must exist" (import-export-sql).
			return Errorf(http.StatusNotFound, "Database %s does not exist on instance %s: a SQL file is imported into an existing database.",
				database, e.Instance())
		}
		data, err := s.transfers.obj.Read(ctx, bucket, object)
		if err != nil {
			return err
		}
		var rd io.Reader = bytes.NewReader(data)
		if strings.HasSuffix(object, ".gz") {
			zr, err := gzip.NewReader(rd)
			if err != nil {
				return Errorf(http.StatusBadRequest, "%s ends in .gz but is not gzip: %v", uri, err)
			}
			rd = zr
		}
		batches, err := SplitBatches(rd)
		if err != nil {
			return err
		}
		if err := m.RunBatches(ctx, database, batches); err != nil {
			if ctx.Err() != nil {
				return errCancelled
			}
			return err
		}
		return nil
	}), nil
}

// msWritable refuses an import into a read replica: "Read replicas are
// read-only; you cannot write to them" (replication).
func (s *Server) msWritable(name string) error {
	s.emu.RLock()
	defer s.emu.RUnlock()
	if c := s.writes.byName[name]; c != nil && c.spec.MasterInstanceName != "" {
		return Errorf(http.StatusBadRequest, "Invalid request: %s is a read replica; read replicas are read-only, and nothing can "+
			"be imported into one.", name)
	}
	return nil
}

// msLogExport is a transaction log export's window.
type msLogExport struct {
	start, end time.Time
}

// tlogExportOf checks a TLOG export: "Only instances that ... have
// point-in-time recovery (PITR) enabled ... can export transaction logs"
// (import-export-bak, read 2026-11-28); the start "defaults to the start
// of the retention", and the end to the current time (the Admin API's
// BakExportOptions).
func (s *Server) tlogExportOf(e Engine, o *bakExportJSON) (*msLogExport, error) {
	if o.Striped || o.StripeCount > 0 {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: a transaction log export is not striped.")
	}
	if o.DifferentialBase || o.CopyOnly != nil {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: copyOnly and differentialBase apply to a FULL export.")
	}
	if err := s.msPITRUnavailable(e); err != nil {
		if code, _ := errorCode(err); code == http.StatusBadRequest {
			return nil, Errorf(http.StatusBadRequest, "Invalid request: transaction logs are exported only from an instance with "+
				"point-in-time recovery enabled; %s does not have it.", e.Instance())
		}
		return nil, err
	}
	x := &msLogExport{}
	for _, f := range []struct {
		name, v string
		dst     *time.Time
	}{{"exportLogStartTime", o.ExportLogStart, &x.start}, {"exportLogEndTime", o.ExportLogEnd, &x.end}} {
		if f.v == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, f.v)
		if err != nil {
			return nil, Errorf(http.StatusBadRequest, "Invalid request: bakExportOptions.%s %q is not an RFC 3339 timestamp.", f.name, f.v)
		}
		*f.dst = t.UTC()
	}
	if !x.start.IsZero() && !x.end.IsZero() && x.end.Before(x.start) {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: bakExportOptions.exportLogEndTime is before exportLogStartTime.")
	}
	return x, nil
}

// msLogObject is the object a log backup is exported as, in folder: named
// by the database and the log sequence numbers it covers, so the same log
// backup is the same object each time. UNVERIFIED: Google does not
// document its files' names.
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak
func msLogObject(folder, db string, f msChainFile) string {
	name := fmt.Sprintf("%s_log_%s_%s.trn", msFileChars.ReplaceAllString(db, "_"), f.FirstLSN, f.LastLSN)
	if f.FirstLSN == "" {
		name = fmt.Sprintf("%s_log_%06d.trn", msFileChars.ReplaceAllString(db, "_"), f.Seq)
	}
	if folder == "" {
		return name
	}
	return strings.TrimSuffix(folder, "/") + "/" + name
}

// exportTLOG is the export of db's log backups in x's window to the
// folder object names in bucket.
func (s *Server) exportTLOG(base, project string, e Engine, raw []byte, db, bucket, folder string, x *msLogExport) (any, error) {
	if err := s.busy(e.Instance()); err != nil {
		return nil, err
	}
	ctxJSON := transferContextJSON(raw, "exportContext", "sql#exportContext", "BAK")
	name := e.Instance()
	return s.transfer(base, project, e, "EXPORT", "exportContext", ctxJSON, func(ctx context.Context) error {
		if x.end.IsZero() || time.Now().After(x.end) {
			// The log up to now is backed up first.
			if err := s.msLogCycle(ctx, name, false); err != nil {
				return err
			}
		}
		spec, _ := s.pitrSpec(name)
		s.mslog.mu.Lock()
		c, err := s.loadMSChain(name)
		s.mslog.mu.Unlock()
		if err != nil {
			return err
		}
		var dc *msDBChain
		if c != nil {
			dc = c.DBs[db]
		}
		if dc == nil || dc.Dropped != nil {
			return Errorf(http.StatusNotFound, "Database %s does not exist on instance %s.", db, name)
		}
		start := x.start
		if rs := s.retentionStart(spec); start.IsZero() || start.Before(rs) {
			start = time.Time{}
		}
		existing := map[string]bool{}
		if names, err := s.transfers.obj.List(ctx, bucket, strings.TrimSuffix(folder, "/")); err == nil {
			for _, n := range names {
				existing[n] = true
			}
		}
		dir := s.msChainDir(name)
		for _, f := range dc.Files {
			if f.Kind != "LOG" || (!start.IsZero() && f.End.Before(start)) || (!x.end.IsZero() && f.Start.After(x.end)) {
				continue
			}
			obj := msLogObject(folder, db, f)
			if existing[obj] {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f.File)))
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return errCancelled
			}
			if err := s.transfers.obj.Create(ctx, bucket, obj, data); err != nil {
				return err
			}
		}
		return nil
	}), nil
}

// errorCode is err's HTTP status, when it is an API error.
func errorCode(err error) (int, bool) {
	if ae, ok := err.(*apiError); ok {
		return ae.code, true
	}
	return 0, false
}

// --- The statements, on a real server.

// RunBatches runs batches on one session that starts in database.
func (m *SQLServer) RunBatches(ctx context.Context, database string, batches []string) error {
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return msError(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "USE "+msIdent(database)); err != nil {
		return msError(err)
	}
	for i, b := range batches {
		if _, err := conn.ExecContext(ctx, b); err != nil {
			return fmt.Errorf("batch %d of the file: %w", i+1, msError(err))
		}
	}
	return nil
}
