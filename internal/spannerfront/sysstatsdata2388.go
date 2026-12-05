package spannerfront

// The data calls the statistics tables measure (#2388), besides ExecuteSql
// and ExecuteStreamingSql (querymode.go): batches of DML, reads, and the
// read-write transactions' begins, commits and rollbacks; the plan
// samples; the REST bindings of those calls; and the front's own path the
// console reads the statistics from.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// withStatsViews is req with the statistics tables and the distribution
// functions answered (sysstatsviews2388.go), and whether it named any;
// flip reads each GoogleSQL distribution argument as the other type.
func (s *Instances) withStatsViews(ctx context.Context, req *spannerpb.ExecuteSqlRequest, flip bool) (*spannerpb.ExecuteSqlRequest, bool, error) {
	if planModes[req.GetQueryMode()] || !mentionsStats(req.GetSql()) {
		return req, false, nil
	}
	database := databaseOfSession(req.GetSession())
	sql, changed, err := s.statsViews(ctx, req.GetSql(), database)
	if err != nil {
		return nil, false, err
	}
	if flip {
		sql, _, err = distributionFunctionsFlip(sql, s.isPGDatabase(ctx, database), true)
		if err != nil {
			return nil, false, err
		}
	}
	if !changed {
		return req, false, nil
	}
	out := proto.Clone(req).(*spannerpb.ExecuteSqlRequest)
	out.Sql = sql
	return out, true, nil
}

// errDistArgs refuses a distribution function called with the wrong
// number of arguments. UNVERIFIED (docs re-read 2026-12-02): Google's
// message.
func errDistArgs(fn string, want, got int) error {
	return status.Errorf(codes.InvalidArgument, "Number of arguments does not match for function SPANNER_SYS.%s. Supported signature: takes %d argument(s), %d given", fn, want, got)
}

// queryFingerprint is the TEXT_FINGERPRINT recordQuery gives an execution.
func queryFingerprint(text, tag string) int64 {
	text, _ = truncText(text)
	if tag != "" {
		return fingerprint(tag)
	}
	return fingerprint(text)
}

// sampleNow is the request to run in PROFILE mode, its plan the query's
// sample, when the query's plan is to be sampled now: a query (not DML,
// not FOR UPDATE, not partitioned) in NORMAL or WITH_STATS mode whose last
// sample is older than sampledPlanInterval.
func (s *Instances) sampleNow(ctx context.Context, req *spannerpb.ExecuteSqlRequest, rec *queryRecord) *spannerpb.ExecuteSqlRequest {
	if rec == nil || rec.exec.partitioned || rec.exec.pdml || mentionsStats(req.GetSql()) {
		return nil
	}
	if m := req.GetQueryMode(); m != spannerpb.ExecuteSqlRequest_NORMAL && m != spannerpb.ExecuteSqlRequest_WITH_STATS {
		return nil
	}
	sql := req.GetSql()
	if isDML(sql) || forUpdate(sql) {
		return nil
	}
	// the planner plans the query: the schema's tables, not the system
	// schemas (planstats.go)
	l := lowerASCII(sql)
	if containsAny(l, "information_schema", "spanner_sys", "pg_catalog") {
		return nil
	}
	if !mentionsGraph(sql) {
		sc := s.cachedSchema(ctx, req.GetSession())
		if sc == nil || scanColumns(sql, sc) == nil && !plannable(sql, sc) {
			return nil
		}
	}
	if !s.stats.wantSample(rec.exec.db, queryFingerprint(rec.exec.text, rec.exec.tag), s.now()) {
		return nil
	}
	rec.sampled = true
	out := proto.Clone(req).(*spannerpb.ExecuteSqlRequest)
	out.QueryMode = spannerpb.ExecuteSqlRequest_PROFILE
	return out
}

// plannable says whether the planner plans sql on sc.
func plannable(sql string, sc *planSchema) bool {
	ps, stmt, err := parseStatementSQL(sql, sc.pg)
	if err != nil || stmt.query == nil {
		return false
	}
	b := &planBuilder{ps: ps, schema: sc, ctes: map[string]*sqlCTE{}, cols: map[*sqlExpr]colRef{},
		subPlans: map[*sqlExpr]*planOp{}, orderFor: map[*sqlSelect][]sqlOrder{}}
	_, err = b.buildPlan(stmt.query)
	return err == nil
}

func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if len(x) > 0 && indexOf(s, x) >= 0 {
			return true
		}
	}
	return false
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// keepSample keeps an execution's profiled plan as a plan sample: the one
// the front sampled, or one the client ran in PROFILE or
// WITH_PLAN_AND_STATS mode, at the sampling rate.
func (s *Instances) keepSample(rec *queryRecord, stats *spannerpb.ResultSetStats) {
	if rec == nil || rec.exec.partitioned || rec.exec.pdml || stats.GetQueryPlan() == nil {
		return
	}
	fp := queryFingerprint(rec.exec.text, rec.exec.tag)
	if !rec.sampled && !s.stats.wantSample(rec.exec.db, fp, s.now()) {
		return
	}
	b, err := proto.Marshal(stats.GetQueryPlan())
	if err != nil {
		return
	}
	f := stats.GetQueryStats().GetFields()
	elapsed, _ := parseMsecs(f["elapsed_time"].GetStringValue())
	cpu, _ := parseMsecs(f["cpu_time"].GetStringValue())
	rows, _ := strconv.ParseInt(f["rows_returned"].GetStringValue(), 10, 64)
	scanned, _ := strconv.ParseInt(f["rows_scanned"].GetStringValue(), 10, 64)
	s.stats.addSample(rec.exec.db, fp, &planSample{At: s.now(), Latency: elapsed.Seconds(), CPU: cpu.Seconds(), Rows: rows, Scanned: scanned, Plan: b})
}

// executeBatchDml runs a batch, measured as one execution whose text is
// its statements' (batchText) and whose statement count is theirs.
func (d cacheData) executeBatchDml(ctx context.Context, req *spannerpb.ExecuteBatchDmlRequest, run func(*spannerpb.ExecuteBatchDmlRequest) (*spannerpb.ExecuteBatchDmlResponse, error)) (*spannerpb.ExecuteBatchDmlResponse, error) {
	var stmts []string
	for _, st := range req.GetStatements() {
		stmts = append(stmts, st.GetSql())
	}
	rec := d.s.startQuery(ctx, &spannerpb.ExecuteSqlRequest{Session: req.GetSession(), Sql: batchText(stmts),
		Transaction: req.GetTransaction(), RequestOptions: req.GetRequestOptions()})
	rec.exec.stmts = int64(len(stmts))
	// each statement's bytes written come back in the call's trailer
	// (round 3)
	ctx, sink := withLockSink(ctx)
	resp, err := run(req)
	if err == nil && len(resp.GetResultSets()) > 0 {
		rec.began(resp.GetResultSets()[0].GetMetadata().GetTransaction())
	}
	if err == nil && resp.GetStatus().GetCode() != 0 {
		err = status.ErrorProto(resp.GetStatus())
	}
	var written int64
	for _, rs := range resp.GetResultSets() {
		written += rs.GetStats().GetRowCountExact()
	}
	rec.exec.written = written
	stmtBytes, bytesKnown := sink.written()
	if bytesKnown && err == nil && len(stmtBytes) == len(stmts) {
		var sum int64
		for _, n := range stmtBytes {
			sum += n
		}
		rec.exec.bytesWritten, rec.exec.bytesKnown = sum, true
	} else {
		stmtBytes = nil
	}
	if rec.txn != nil && err == nil {
		// each statement's columns, rows and bytes
		for i, st := range req.GetStatements() {
			var n, b int64
			if i < len(resp.GetResultSets()) {
				n = resp.GetResultSets()[i].GetStats().GetRowCountExact()
			}
			if i < len(stmtBytes) {
				b = stmtBytes[i]
			}
			read, write, del, ops := d.s.statementEffects(ctx, &spannerpb.ExecuteSqlRequest{Session: req.GetSession(), Sql: st.GetSql()}, n)
			for _, o := range ops {
				o.Bytes = b
			}
			d.s.txns.note(rec.txn, req.GetRequestOptions().GetTransactionTag(), read, write, del, ops, b)
		}
		txn := rec.txn
		rec.txn = nil
		rec.done(ctx, nil, 0, 0)
		rec.txn = txn
	} else {
		rec.done(ctx, err, 0, 0)
	}
	if err != nil && resp != nil {
		// a batch's failed statement is in its status, not an error
		return resp, nil
	}
	return resp, err
}

// readColumns are a read's "table.column"s, in alphabetical order.
func readColumns(req *spannerpb.ReadRequest) []string {
	out := make([]string, 0, len(req.GetColumns()))
	for _, c := range req.GetColumns() {
		out = append(out, req.GetTable()+"."+c)
	}
	sort.Strings(out)
	return out
}

// startRead begins measuring a read.
func (s *Instances) startRead(req *spannerpb.ReadRequest) (readExec, *txnState, bool, time.Time) {
	t, begins := s.selectorTxn(req.GetTransaction())
	e := readExec{db: databaseOfSession(req.GetSession()), tag: req.GetRequestOptions().GetRequestTag(), cols: readColumns(req),
		partitioned: len(req.GetPartitionToken()) > 0, rw: t != nil || begins}
	return e, t, begins, s.now()
}

// doneRead records a read, and what it read in its transaction.
func (s *Instances) doneRead(req *spannerpb.ReadRequest, e readExec, t *txnState, start time.Time, tx *spannerpb.Transaction, err error, wait time.Duration) {
	now := s.now()
	e.at = now
	// the engine's time: less the client's wait for the rows and the
	// read's own wait for locks
	e.cpu = max(now.Sub(start)-wait-e.lockWait, 0)
	e.wait = wait
	if t == nil && tx != nil && req.GetTransaction().GetBegin() != nil {
		s.txns.begin(tx.GetId(), req.GetSession(), req.GetTransaction().GetBegin(), req.GetRequestOptions().GetTransactionTag(), start)
		t = s.txns.get(tx.GetId())
	}
	id := req.GetTransaction().GetId()
	if tx != nil {
		id = tx.GetId()
	}
	if err != nil {
		s.abortedIn(id, t, err)
		return
	}
	s.stats.recordRead(e)
	s.txns.note(t, req.GetRequestOptions().GetTransactionTag(), e.cols, nil, nil, nil, 0)
}

// beginTxn records a BeginTransaction's read-write transaction.
func (s *Instances) beginTxn(req *spannerpb.BeginTransactionRequest, tx *spannerpb.Transaction, at time.Time) {
	s.txns.begin(tx.GetId(), req.GetSession(), req.GetOptions(), req.GetRequestOptions().GetTransactionTag(), at)
}

// commit runs a Commit, recording the attempt it ends.
func (s *Instances) commit(ctx context.Context, req *spannerpb.CommitRequest, run func() (*spannerpb.CommitResponse, error)) (*spannerpb.CommitResponse, error) {
	start := s.now()
	id := req.GetTransactionId()
	t := s.txns.get(id)
	if t == nil && req.GetSingleUseTransaction().GetReadWrite() != nil {
		// a single-use transaction begins and ends with its commit
		s.txns.begin([]byte("single-use/"+strconv.FormatInt(start.UnixNano(), 10)), req.GetSession(), req.GetSingleUseTransaction(),
			req.GetRequestOptions().GetTransactionTag(), start)
		id = []byte("single-use/" + strconv.FormatInt(start.UnixNano(), 10))
		t = s.txns.get(id)
	}
	write, del, ops, bytes := mutationEffects(req.GetMutations())
	s.txns.note(t, req.GetRequestOptions().GetTransactionTag(), nil, write, del, ops, bytes)
	resp, err := run()
	if t == nil {
		return resp, err
	}
	now := s.now()
	a := s.txns.end(id, t, now, true, status.Code(err) == codes.Aborted)
	a.commit = now.Sub(start)
	switch status.Code(err) {
	case codes.FailedPrecondition, codes.AlreadyExists, codes.NotFound:
		a.failedPrecondition = true
	}
	s.stats.recordTxn(a)
	return resp, err
}

// rollback ends a read-write transaction attempt without a commit.
func (s *Instances) rollback(req *spannerpb.RollbackRequest) {
	if t := s.txns.get(req.GetTransactionId()); t != nil {
		s.stats.recordTxn(s.txns.end(req.GetTransactionId(), t, s.now(), false, false))
	}
}

// --- REST ---------------------------------------------------------------------

// restStatsSessionCall is a REST call on a session whose verb the front
// measures.
var restStatsSessionCall = regexp.MustCompile(`^/v1/(` + pDB + `/sessions/[^/:]+):(read|streamingRead|commit|beginTransaction|rollback|executeBatchDml)$`)

// claimsRESTData says whether r is one of those calls.
func claimsRESTData(r *http.Request) bool {
	return r.Method == http.MethodPost && restStatsSessionCall.MatchString(r.URL.Path)
}

// serveRESTData answers a REST call claimsRESTData claimed, through the
// gRPC methods: its body read into the request message, the answer
// written as JSON (streamingRead's PartialResultSets as a JSON array).
func (s *Instances) serveRESTData(w http.ResponseWriter, r *http.Request) {
	m := restStatsSessionCall.FindStringSubmatch(r.URL.Path)
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeError(w, status.Errorf(codes.InvalidArgument, "Invalid JSON payload received. %v", err))
		return
	}
	u := protojson.UnmarshalOptions{DiscardUnknown: true}
	d := cacheData{s: s}
	ctx := r.Context()
	var out proto.Message
	switch m[2] {
	case "read", "streamingRead":
		req := &spannerpb.ReadRequest{}
		if err = u.Unmarshal(b, req); err == nil {
			req.Session = m[1]
			if m[2] == "read" {
				out, err = d.Read(ctx, req)
			} else {
				var parts []json.RawMessage
				err = d.streamingRead(ctx, req, func(p *spannerpb.PartialResultSet) error {
					j, err := protojson.Marshal(p)
					parts = append(parts, j)
					return err
				})
				if err == nil {
					if parts == nil {
						parts = []json.RawMessage{}
					}
					j, _ := json.Marshal(parts)
					w.Header().Set("Content-Type", "application/json; charset=UTF-8")
					_, _ = w.Write(j)
					return
				}
			}
		}
	case "commit":
		req := &spannerpb.CommitRequest{}
		if err = u.Unmarshal(b, req); err == nil {
			req.Session = m[1]
			out, err = d.Commit(ctx, req)
		}
	case "beginTransaction":
		req := &spannerpb.BeginTransactionRequest{}
		if err = u.Unmarshal(b, req); err == nil {
			req.Session = m[1]
			out, err = d.BeginTransaction(ctx, req)
		}
	case "rollback":
		req := &spannerpb.RollbackRequest{}
		if err = u.Unmarshal(b, req); err == nil {
			req.Session = m[1]
			_, err = d.Rollback(ctx, req)
			if err == nil {
				w.Header().Set("Content-Type", "application/json; charset=UTF-8")
				_, _ = w.Write([]byte("{}"))
				return
			}
		}
	case "executeBatchDml":
		req := &spannerpb.ExecuteBatchDmlRequest{}
		if err = u.Unmarshal(b, req); err == nil {
			req.Session = m[1]
			out, err = d.ExecuteBatchDml(ctx, req)
		}
	}
	if err != nil {
		if _, ok := status.FromError(err); !ok {
			err = status.Errorf(codes.InvalidArgument, "Invalid JSON payload received. %v", err)
		}
		writeError(w, err)
		return
	}
	j, err := protojson.Marshal(out)
	if err != nil {
		writeError(w, status.Errorf(codes.Internal, "encoding the response: %v", err))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_, _ = w.Write(j)
}

// --- the console's path -----------------------------------------------------

// SysStatsPath is the path on the front's port the console reads a
// database's query statistics and plan samples from (Query insights):
// GET ?database=NAME answers sysStatsReport as JSON; with &fingerprint=FP
// &sample=UNIXNANO, that sample's plan, as the QueryPlan's JSON.
const SysStatsPath = "/cloudburrow/spanner/sys-stats"

// SysStatsRow is one query's statistics in an interval.
type SysStatsRow struct {
	IntervalEnd  time.Time `json:"intervalEnd"`
	Fingerprint  string    `json:"fingerprint"`
	Text         string    `json:"text,omitempty"`
	RequestTag   string    `json:"requestTag,omitempty"`
	QueryType    string    `json:"queryType,omitempty"`
	Executions   int64     `json:"executions"`
	Failed       int64     `json:"failed"`
	AvgLatency   float64   `json:"avgLatencySeconds"`
	AvgCPU       float64   `json:"avgCpuSeconds"`
	AvgRows      float64   `json:"avgRows"`
	AvgBytes     float64   `json:"avgBytes"`
	AvgScanned   *float64  `json:"avgRowsScanned,omitempty"`
	TotalCPU     float64   `json:"totalCpuSeconds"`
	TotalLatency float64   `json:"totalLatencySeconds"`
}

// SysStatsSample is a plan sample's summary.
type SysStatsSample struct {
	Fingerprint string    `json:"fingerprint"`
	At          time.Time `json:"at"`
	ID          string    `json:"id"`
	Latency     float64   `json:"latencySeconds"`
	CPU         float64   `json:"cpuSeconds"`
	Rows        int64     `json:"rows"`
	Scanned     int64     `json:"rowsScanned"`
}

// SysStatsLockRow is one row key range's lock waits in an interval (a
// TOTAL row's Key is empty).
type SysStatsLockRow struct {
	IntervalEnd time.Time `json:"intervalEnd"`
	Key         string    `json:"rowRangeStartKey,omitempty"`
	WaitSeconds float64   `json:"lockWaitSeconds"`
	Samples     []struct {
		Column string `json:"column"`
		Mode   string `json:"lockMode"`
		Tag    string `json:"transactionTag,omitempty"`
	} `json:"samples,omitempty"`
}

// SysStatsTxnRow is one transaction's statistics in an interval (a TOTAL
// row has no fingerprint, tag or columns), for Transaction insights
// (round 3).
type SysStatsTxnRow struct {
	IntervalEnd     time.Time `json:"intervalEnd"`
	Fingerprint     string    `json:"fingerprint,omitempty"`
	Tag             string    `json:"transactionTag,omitempty"`
	ReadColumns     []string  `json:"readColumns,omitempty"`
	WriteColumns    []string  `json:"writeColumns,omitempty"`
	DeleteTables    []string  `json:"deleteTables,omitempty"`
	Attempts        int64     `json:"attempts"`
	Commits         int64     `json:"commitAttempts"`
	Aborts          int64     `json:"aborts"`
	TotalLatency    float64   `json:"totalLatencySeconds"`
	CommitLatency   float64   `json:"commitLatencySeconds"`
	Bytes           float64   `json:"bytes"`
	Participants    float64   `json:"participants"`
	AvgLatency      float64   `json:"avgTotalLatencySeconds"`
	AvgCommit       float64   `json:"avgCommitLatencySeconds"`
	AvgBytes        float64   `json:"avgBytes"`
	AvgParticipants float64   `json:"avgParticipants"`
}

func sysTxnRow(end int64, x *txnAcc, top bool) SysStatsTxnRow {
	r := SysStatsTxnRow{IntervalEnd: time.Unix(end, 0).UTC(), Attempts: x.Attempts, Commits: x.Commits, Aborts: x.Aborts,
		TotalLatency: x.TotalLatency, CommitLatency: x.CommitLat, Bytes: x.Bytes, Participants: x.Participants}
	if top {
		r.Fingerprint, r.Tag = strconv.FormatInt(x.FP, 10), x.Tag
		r.ReadColumns, r.WriteColumns, r.DeleteTables = x.ReadCols, x.WriteCols, x.DelTables
	}
	if x.Commits > 0 {
		n := float64(x.Commits)
		r.AvgLatency, r.AvgCommit, r.AvgBytes, r.AvgParticipants = x.TotalLatency/n, x.CommitLat/n, x.Bytes/n, x.Participants/n
	}
	return r
}

// SysStatsReport is a database's query statistics: each interval length's
// TOP rows and TOTAL rows, and the plan samples; its lock statistics; and
// the index advisor's recommendations, by fingerprint (round 2).
type SysStatsReport struct {
	Top             map[string][]SysStatsRow     `json:"top"`
	Total           map[string][]SysStatsRow     `json:"total"`
	Samples         []SysStatsSample             `json:"samples"`
	LockTop         map[string][]SysStatsLockRow `json:"lockTop"`
	LockTotal       map[string][]SysStatsLockRow `json:"lockTotal"`
	Recommendations map[string][]string          `json:"recommendations,omitempty"`
	// TxnTop and TxnTotal are the TXN_STATS_TOP_* and TOTAL_* rows
	// (round 3: Transaction insights).
	TxnTop   map[string][]SysStatsTxnRow `json:"txnTop"`
	TxnTotal map[string][]SysStatsTxnRow `json:"txnTotal"`
}

func sysLockRow(end int64, l *lockAcc) SysStatsLockRow {
	r := SysStatsLockRow{IntervalEnd: time.Unix(end, 0).UTC(), Key: l.Key, WaitSeconds: l.Wait}
	for _, s := range l.Samples {
		r.Samples = append(r.Samples, struct {
			Column string `json:"column"`
			Mode   string `json:"lockMode"`
			Tag    string `json:"transactionTag,omitempty"`
		}{s.Column, s.Mode, s.Tag})
	}
	return r
}

func sysRow(end int64, q *queryAcc) SysStatsRow {
	r := SysStatsRow{IntervalEnd: time.Unix(end, 0).UTC(), Fingerprint: strconv.FormatInt(q.FP, 10), Text: q.Text, RequestTag: q.Tag, QueryType: q.Type,
		Executions: q.Exec, Failed: q.Failed, TotalCPU: q.CPU, TotalLatency: q.Latency}
	if q.Exec > 0 {
		n := float64(q.Exec)
		r.AvgLatency, r.AvgCPU, r.AvgRows, r.AvgBytes = q.Latency/n, q.CPU/n, q.Rows/n, q.Bytes/n
	}
	if q.ScannedN > 0 {
		v := q.Scanned / float64(q.ScannedN)
		r.AvgScanned = &v
	}
	if q.FP == 0 {
		r.Fingerprint = ""
	}
	return r
}

// report is database's SysStatsReport at now.
func (st *sysStats) report(database string, now time.Time) SysStatsReport {
	out := SysStatsReport{Top: map[string][]SysStatsRow{}, Total: map[string][]SysStatsRow{}, Samples: []SysStatsSample{},
		LockTop: map[string][]SysStatsLockRow{}, LockTotal: map[string][]SysStatsLockRow{},
		TxnTop: map[string][]SysStatsTxnRow{}, TxnTotal: map[string][]SysStatsTxnRow{}}
	st.mu.Lock()
	defer st.mu.Unlock()
	for g, gr := range statsGrains {
		top, total := []SysStatsRow{}, []SysStatsRow{}
		ltop, ltotal := []SysStatsLockRow{}, []SysStatsLockRow{}
		ttop, ttotal := []SysStatsTxnRow{}, []SysStatsTxnRow{}
		for _, end := range st.readable(database, g, now) {
			iv := st.dbs[database].Grains[g][end]
			for _, q := range topQueries(iv) {
				top = append(top, sysRow(end, q))
			}
			if iv.QTotal != nil {
				total = append(total, sysRow(end, iv.QTotal))
			}
			for _, l := range topLocks(iv) {
				ltop = append(ltop, sysLockRow(end, l))
			}
			if iv.LTotal != nil {
				ltotal = append(ltotal, sysLockRow(end, iv.LTotal))
			}
			for _, x := range topTxns(iv) {
				ttop = append(ttop, sysTxnRow(end, x, true))
			}
			if iv.TTotal != nil {
				ttotal = append(ttotal, sysTxnRow(end, iv.TTotal, false))
			}
		}
		out.Top[gr.suffix], out.Total[gr.suffix] = top, total
		out.LockTop[gr.suffix], out.LockTotal[gr.suffix] = ltop, ltotal
		out.TxnTop[gr.suffix], out.TxnTotal[gr.suffix] = ttop, ttotal
	}
	if d := st.dbs[database]; d != nil {
		for fp, ss := range d.Samples {
			for _, s := range ss {
				out.Samples = append(out.Samples, SysStatsSample{Fingerprint: strconv.FormatInt(fp, 10), At: s.At,
					ID: strconv.FormatInt(s.At.UnixNano(), 10), Latency: s.Latency, CPU: s.CPU, Rows: s.Rows, Scanned: s.Scanned})
			}
		}
	}
	sort.Slice(out.Samples, func(i, j int) bool { return out.Samples[i].At.Before(out.Samples[j].At) })
	return out
}

// samplePlan is one sample's plan.
func (st *sysStats) samplePlan(database string, fp int64, id string) []byte {
	st.mu.Lock()
	defer st.mu.Unlock()
	d := st.dbs[database]
	if d == nil {
		return nil
	}
	for _, s := range d.Samples[fp] {
		if strconv.FormatInt(s.At.UnixNano(), 10) == id {
			return s.Plan
		}
	}
	return nil
}

func (s *Instances) serveSysStats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	database := q.Get("database")
	if database == "" {
		http.Error(w, "database is required", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if id := q.Get("sample"); id != "" {
		fp, _ := strconv.ParseInt(q.Get("fingerprint"), 10, 64)
		b := s.stats.samplePlan(database, fp, id)
		if b == nil {
			http.Error(w, "no such sample", http.StatusNotFound)
			return
		}
		plan := &spannerpb.QueryPlan{}
		if err := proto.Unmarshal(b, plan); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		j, _ := protojson.Marshal(plan)
		_, _ = w.Write(j)
		return
	}
	rep := s.stats.report(database, s.now())
	rep.Recommendations = s.recommendations(r.Context(), database, rep)
	_ = json.NewEncoder(w).Encode(rep)
}

// recommendations are the index advisor's recommendations for the
// report's queries (sysstatsadvisor2388.go): each query whose latest
// sampled plan shows the benefit noticeable asks for.
func (s *Instances) recommendations(ctx context.Context, database string, rep SysStatsReport) map[string][]string {
	latest := map[string]SysStatsSample{}
	for _, smp := range rep.Samples {
		latest[smp.Fingerprint] = smp
	}
	texts := map[string]string{}
	for _, rows := range rep.Top {
		for _, row := range rows {
			if row.Text != "" {
				texts[row.Fingerprint] = row.Text
			}
		}
	}
	var sc *planSchema
	out := map[string][]string{}
	for fp, smp := range latest {
		text := texts[fp]
		if text == "" || !noticeable(smp.Scanned, smp.Rows) {
			continue
		}
		if sc == nil {
			if sc = s.schemaOf(ctx, database); sc == nil {
				return nil
			}
		}
		if ddl := indexAdvice(text, sc); len(ddl) > 0 {
			out[fp] = ddl
		}
	}
	return out
}

// schemaOf is database's schema for the advisor: the planner's cached
// one, else read on a session of its own.
func (s *Instances) schemaOf(ctx context.Context, database string) *planSchema {
	s.schemaMu.Lock()
	c, ok := s.schemas[database]
	s.schemaMu.Unlock()
	if ok && s.now().Sub(c.at) < schemaCacheTTL {
		return c.sc
	}
	sess, err := s.data.CreateSession(ctx, &spannerpb.CreateSessionRequest{Database: database})
	if err != nil {
		return nil
	}
	defer func() { _, _ = s.data.DeleteSession(ctx, &spannerpb.DeleteSessionRequest{Name: sess.GetName()}) }()
	return s.cachedSchema(ctx, sess.GetName())
}
