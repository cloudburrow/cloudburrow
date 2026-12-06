package spannerfront

// Measuring the data calls for the statistics tables (#2388,
// sysstats2388.go): each query, DML statement, batch and read, and each
// read-write transaction's attempt.

import (
	"context"
	"errors"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// valueBytes is a value's data size as Google's data types page gives it
// ("Each data type includes 8 bytes of storage overhead, in addition to"
// the value's: BOOL 1, INT64 and FLOAT64 8, FLOAT32 and DATE 4, TIMESTAMP
// 12, STRING and JSON their UTF-8 bytes, BYTES their bytes, NUMERIC 1 for
// 0 and 6 to 22 otherwise, an ARRAY or STRUCT its parts'), which is what
// AVG_BYTES ("data bytes that the query returned, excluding transmission
// encoding overhead") sums for the values returned. UNVERIFIED (docs
// re-read 2026-12-02 <https://docs.cloud.google.com/spanner/docs/reference/standard-sql/data-types>):
// how Spanner counts AVG_BYTES (gaps.md: its captures' bytes_returned fit
// no documented size), a NULL's size (8 here, the overhead) and a NUMERIC's
// size between 6 and 22 bytes (here 6 plus a byte for each two digits past
// the first eight, at most 22).
func valueBytes(v *structpb.Value, t *spannerpb.Type) int64 {
	const overhead = 8
	if v == nil {
		return 0
	}
	if _, null := v.GetKind().(*structpb.Value_NullValue); null {
		return overhead
	}
	switch t.GetCode() {
	case spannerpb.TypeCode_BOOL:
		return overhead + 1
	case spannerpb.TypeCode_INT64, spannerpb.TypeCode_FLOAT64, spannerpb.TypeCode_ENUM:
		return overhead + 8
	case spannerpb.TypeCode_FLOAT32, spannerpb.TypeCode_DATE:
		return overhead + 4
	case spannerpb.TypeCode_TIMESTAMP:
		return overhead + 12
	case spannerpb.TypeCode_BYTES, spannerpb.TypeCode_PROTO:
		s := v.GetStringValue()
		return overhead + int64(len(s)*3/4-strings.Count(s, "="))
	case spannerpb.TypeCode_NUMERIC:
		s := strings.TrimLeft(strings.ReplaceAll(strings.TrimPrefix(v.GetStringValue(), "-"), ".", ""), "0")
		if r, ok := new(big.Rat).SetString(v.GetStringValue()); ok && r.Sign() == 0 {
			return overhead + 1
		}
		n := int64(6)
		if d := len(strings.TrimRight(s, "0")); d > 8 {
			n += int64((d - 8 + 1) / 2)
		}
		return overhead + min(n, 22)
	case spannerpb.TypeCode_ARRAY:
		var sum int64
		for _, e := range v.GetListValue().GetValues() {
			sum += valueBytes(e, t.GetArrayElementType()) - overhead
		}
		return overhead + sum
	case spannerpb.TypeCode_STRUCT:
		var sum int64
		fs := t.GetStructType().GetFields()
		for i, e := range v.GetListValue().GetValues() {
			if i < len(fs) {
				sum += valueBytes(e, fs[i].GetType()) - overhead
			}
		}
		return overhead + sum
	}
	return overhead + int64(len(v.GetStringValue()))
}

// rowsBytes are a result's rows and their data size.
func rowsBytes(rows []*structpb.ListValue, md *spannerpb.ResultSetMetadata) (int64, int64) {
	fs := md.GetRowType().GetFields()
	var size int64
	for _, r := range rows {
		for i, v := range r.GetValues() {
			if i < len(fs) {
				size += valueBytes(v, fs[i].GetType())
			}
		}
	}
	return int64(len(rows)), size
}

// streamCount counts a stream's rows and bytes as its PartialResultSets
// pass: their values in the row type's order, a chunked value's parts
// counted once as a value and their sizes summed.
type streamCount struct {
	fields  []*spannerpb.StructType_Field
	values  int64
	bytes   int64
	chunked bool
}

func (c *streamCount) add(m *spannerpb.PartialResultSet) {
	if fs := m.GetMetadata().GetRowType().GetFields(); fs != nil {
		c.fields = fs
	}
	if len(c.fields) == 0 {
		return
	}
	for i, v := range m.GetValues() {
		rest := i == 0 && c.chunked
		if rest {
			// the rest of the last message's value, counted once
			c.values--
		}
		size := valueBytes(v, c.fields[int(c.values%int64(len(c.fields)))].GetType())
		if rest {
			size -= 8
		}
		c.values++
		c.bytes += size
	}
	c.chunked = m.GetChunkedValue()
}

func (c *streamCount) rows() int64 {
	if len(c.fields) == 0 {
		return 0
	}
	return c.values / int64(len(c.fields))
}

// engineTime is the engine's own time running a query, from its PROFILE
// statistics: the emulator's elapsed_time ("307.5us") or the front's
// cpu_time ("1.25 msecs").
func engineTime(st *spannerpb.ResultSetStats) (time.Duration, bool) {
	f := st.GetQueryStats().GetFields()
	if v := f["cpu_time"].GetStringValue(); v != "" {
		return parseMsecs(v)
	}
	if v := f["elapsed_time"].GetStringValue(); v != "" {
		if d, err := time.ParseDuration(strings.ReplaceAll(v, " ", "")); err == nil {
			return d, true
		}
		return parseMsecs(v)
	}
	return 0, false
}

func parseMsecs(v string) (time.Duration, bool) {
	n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "msecs")), 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(n * float64(time.Millisecond)), true
}

// failure classifies an execution's error: CANCELLED (or the client gone)
// is cancelled or disconnected, DEADLINE_EXCEEDED timed out.
func failure(ctx context.Context, err error) (cancelled, timedOut bool) {
	switch status.Code(err) {
	case codes.Canceled:
		return true, false
	case codes.DeadlineExceeded:
		return false, true
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return true, false
	}
	return false, false
}

// --- read-write transactions -------------------------------------------------

// txnState is a read-write transaction attempt in progress.
type txnState struct {
	db, session, tag string
	start            time.Time
	repeatableRead   bool
	optimistic       bool
	retry            bool
	readCols         map[string]bool
	writeCols        map[string]bool
	delTables        map[string]bool
	ops              map[string]*tableOps
	bytes            int64
}

// txnTracker follows the read-write transactions the front sees, by id.
type txnTracker struct {
	mu   sync.Mutex
	open map[string]*txnState
	// aborted are the attempts that aborted, for the retries that name
	// them (multiplexed_session_previous_transaction_id), and the last
	// attempt of each session, which a retry on the session follows
	aborted     map[string]time.Time
	sessionLast map[string]bool
	pdml        map[string]time.Time
	// endedTags are the tags of the attempts that ended, for the lock
	// waits that name them after they ended (sysstatslocks2388.go)
	endedTags map[string]endedTag
}

type endedTag struct {
	tag string
	at  time.Time
}

func newTxnTracker() *txnTracker {
	return &txnTracker{open: map[string]*txnState{}, aborted: map[string]time.Time{}, sessionLast: map[string]bool{}, pdml: map[string]time.Time{},
		endedTags: map[string]endedTag{}}
}

// txnIdle is how long a transaction the front saw no end of is kept.
const txnIdle = time.Hour

// begin records a transaction begun with opts on session.
func (tt *txnTracker) begin(id []byte, session string, opts *spannerpb.TransactionOptions, tag string, at time.Time) {
	if len(id) == 0 {
		return
	}
	tt.mu.Lock()
	defer tt.mu.Unlock()
	for k, t := range tt.open {
		if at.Sub(t.start) > txnIdle {
			delete(tt.open, k)
		}
	}
	for k, t := range tt.aborted {
		if at.Sub(t) > txnIdle {
			delete(tt.aborted, k)
		}
	}
	for k, t := range tt.pdml {
		if at.Sub(t) > txnIdle {
			delete(tt.pdml, k)
		}
	}
	for k, t := range tt.endedTags {
		if at.Sub(t.at) > txnIdle {
			delete(tt.endedTags, k)
		}
	}
	if opts.GetPartitionedDml() != nil {
		tt.pdml[string(id)] = at
		return
	}
	rw := opts.GetReadWrite()
	if rw == nil {
		return
	}
	st := &txnState{db: databaseOfSession(session), session: session, tag: tag, start: at,
		repeatableRead: opts.GetIsolationLevel() == spannerpb.TransactionOptions_REPEATABLE_READ,
		optimistic:     rw.GetReadLockMode() == spannerpb.TransactionOptions_ReadWrite_OPTIMISTIC,
		readCols:       map[string]bool{}, writeCols: map[string]bool{}, delTables: map[string]bool{}, ops: map[string]*tableOps{}}
	if prev := rw.GetMultiplexedSessionPreviousTransactionId(); len(prev) > 0 {
		_, st.retry = tt.aborted[string(prev)]
	} else if tt.sessionLast[session] {
		st.retry = true
	}
	tt.open[string(id)] = st
}

// get is the open read-write transaction id names.
func (tt *txnTracker) get(id []byte) *txnState {
	if len(id) == 0 {
		return nil
	}
	tt.mu.Lock()
	defer tt.mu.Unlock()
	return tt.open[string(id)]
}

// isPDML says whether id is a partitioned DML transaction.
func (tt *txnTracker) isPDML(id []byte) bool {
	if len(id) == 0 {
		return false
	}
	tt.mu.Lock()
	defer tt.mu.Unlock()
	_, ok := tt.pdml[string(id)]
	return ok
}

// note adds what a statement or read of the transaction did.
func (tt *txnTracker) note(t *txnState, tag string, read, write, del []string, ops map[string]*tableOps, bytes int64) {
	if t == nil {
		return
	}
	tt.mu.Lock()
	defer tt.mu.Unlock()
	if t.tag == "" {
		t.tag = tag
	}
	for _, c := range read {
		t.readCols[c] = true
	}
	for _, c := range write {
		t.writeCols[c] = true
	}
	for _, c := range del {
		t.delTables[c] = true
	}
	for table, o := range ops {
		e := t.ops[table]
		if e == nil {
			e = &tableOps{}
			t.ops[table] = e
		}
		e.Count += o.Count
		e.Bytes += o.Bytes
	}
	t.bytes += bytes
}

// end ends the attempt id and returns it as the statistics count it.
func (tt *txnTracker) end(id []byte, t *txnState, at time.Time, committed, aborted bool) txnAttempt {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	if len(id) > 0 {
		delete(tt.open, string(id))
		if t.tag != "" {
			tt.endedTags[string(id)] = endedTag{t.tag, at}
		}
		if aborted {
			tt.aborted[string(id)] = at
		}
	}
	tt.sessionLast[t.session] = aborted
	keys := func(m map[string]bool) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	ops := map[string]*tableOps{}
	for k, o := range t.ops {
		c := *o
		ops[k] = &c
	}
	return txnAttempt{db: t.db, tag: t.tag, at: at, readCols: keys(t.readCols), writeCols: keys(t.writeCols), delTables: keys(t.delTables),
		committed: committed, aborted: aborted, retry: t.retry, repeatableRead: t.repeatableRead, optimistic: t.optimistic,
		total: at.Sub(t.start), bytes: t.bytes, ops: ops}
}

// selectorTxn is the read-write transaction a selector names, or nil, and
// whether the selector begins one (whose id the answer carries).
func (s *Instances) selectorTxn(sel *spannerpb.TransactionSelector) (*txnState, bool) {
	if b := sel.GetBegin(); b != nil {
		return nil, b.GetReadWrite() != nil
	}
	return s.txns.get(sel.GetId()), false
}

// begunInline records the transaction an answer began for a selector with
// Begin.
func (s *Instances) begunInline(req interface {
	GetSession() string
	GetTransaction() *spannerpb.TransactionSelector
	GetRequestOptions() *spannerpb.RequestOptions
}, tx *spannerpb.Transaction, at time.Time) *txnState {
	b := req.GetTransaction().GetBegin()
	if b == nil || tx == nil {
		return nil
	}
	s.txns.begin(tx.GetId(), req.GetSession(), b, req.GetRequestOptions().GetTransactionTag(), at)
	return s.txns.get(tx.GetId())
}

// abortedIn ends a transaction an operation in it aborted.
func (s *Instances) abortedIn(id []byte, t *txnState, err error) {
	if t == nil || status.Code(err) != codes.Aborted {
		return
	}
	s.stats.recordTxn(s.txns.end(id, t, s.now(), false, true))
}

// mutationEffects are what a commit's mutations write: their columns,
// deleted (or replaced) tables, and each table's rows and bytes.
func mutationEffects(ms []*spannerpb.Mutation) (write, del []string, ops map[string]*tableOps, bytes int64) {
	ops = map[string]*tableOps{}
	for _, m := range ms {
		var w *spannerpb.Mutation_Write
		replace := false
		switch {
		case m.GetInsert() != nil:
			w = m.GetInsert()
		case m.GetUpdate() != nil:
			w = m.GetUpdate()
		case m.GetInsertOrUpdate() != nil:
			w = m.GetInsertOrUpdate()
		case m.GetReplace() != nil:
			w, replace = m.GetReplace(), true
		case m.GetDelete() != nil:
			del = append(del, m.GetDelete().GetTable())
			continue
		}
		if w == nil {
			continue
		}
		if replace {
			del = append(del, w.GetTable())
		}
		for _, c := range w.GetColumns() {
			write = append(write, w.GetTable()+"."+c)
		}
		o := ops[w.GetTable()]
		if o == nil {
			o = &tableOps{}
			ops[w.GetTable()] = o
		}
		for _, row := range w.GetValues() {
			o.Count++
			for _, v := range row.GetValues() {
				// the values' types are not in the mutation: a string's
				// bytes, a number's 8, as the column's would be
				n := int64(8)
				if sv, ok := v.GetKind().(*structpb.Value_StringValue); ok {
					n += int64(len(sv.StringValue))
				} else if _, ok := v.GetKind().(*structpb.Value_BoolValue); ok {
					n++
				} else if lv := v.GetListValue(); lv != nil {
					for _, e := range lv.GetValues() {
						n += int64(len(e.GetStringValue())) + 8
					}
				} else if _, ok := v.GetKind().(*structpb.Value_NumberValue); ok {
					n += 8
				}
				o.Bytes += n
				bytes += n
			}
		}
	}
	return write, del, ops, bytes
}

// dmlEffects are a DML statement's target table and the columns it sets
// (INSERT's column list, UPDATE's SET), and whether it deletes.
func dmlEffects(sql string, pg bool) (table string, cols []string, del bool) {
	toks, err := lexSQL(sql, pg)
	if err != nil || len(toks) == 0 {
		return "", nil, false
	}
	i := 0
	if toks[0].kind == tkPunct && toks[0].text == "@{" {
		for i < len(toks) && !(toks[i].kind == tkPunct && toks[i].text == "}") {
			i++
		}
		i++
	}
	for i < len(toks) && toks[i].kind == tkPGHint {
		i++
	}
	word := func(j int) string {
		if j < len(toks) && toks[j].kind == tkIdent {
			return strings.ToUpper(toks[j].text)
		}
		return ""
	}
	ident := func(j int) (string, int) {
		if j >= len(toks) || (toks[j].kind != tkIdent && toks[j].kind != tkQIdent) {
			return "", j
		}
		name := toks[j].text
		for j+2 < len(toks) && toks[j+1].kind == tkPunct && toks[j+1].text == "." {
			name += "." + toks[j+2].text
			j += 2
		}
		return name, j + 1
	}
	switch word(i) {
	case "INSERT":
		i++
		if word(i) == "OR" {
			i += 2
		}
		if word(i) == "INTO" {
			i++
		}
		table, i = ident(i)
		if i < len(toks) && toks[i].kind == tkPunct && toks[i].text == "(" {
			for i++; i < len(toks) && !(toks[i].kind == tkPunct && toks[i].text == ")"); i++ {
				if toks[i].kind == tkIdent || toks[i].kind == tkQIdent {
					cols = append(cols, toks[i].text)
				}
			}
		}
	case "UPDATE":
		table, i = ident(i + 1)
		for ; i < len(toks) && word(i) != "SET"; i++ {
		}
		depth := 0
		expectCol := true
		for i++; i < len(toks); i++ {
			t := toks[i]
			if t.kind == tkPunct {
				switch t.text {
				case "(", "[":
					depth++
				case ")", "]":
					depth--
				case ",":
					if depth == 0 {
						expectCol = true
					}
				}
				continue
			}
			if depth == 0 && (word(i) == "WHERE" || word(i) == "THEN" || word(i) == "RETURNING") {
				break
			}
			if depth == 0 && expectCol && (t.kind == tkIdent || t.kind == tkQIdent) {
				name := t.text
				if i+2 < len(toks) && toks[i+1].kind == tkPunct && toks[i+1].text == "." {
					name = toks[i+2].text
				}
				cols = append(cols, name)
				expectCol = false
			}
		}
	case "DELETE":
		i++
		if word(i) == "FROM" {
			i++
		}
		table, _ = ident(i)
		del = true
	}
	return table, cols, del
}

// queryRecord is one execution being measured.
type queryRecord struct {
	s       *Instances
	exec    queryExec
	start   time.Time
	txn     *txnState
	txnID   []byte
	begins  bool
	pg      bool
	req     *spannerpb.ExecuteSqlRequest
	engine  time.Duration
	hasCPU  bool
	sampled bool
	// sink collects the call's trailers: its DML bytes written (round 3).
	sink *lockSink
}

// sinkOf notes the sink the call's trailers go to.
func (r *queryRecord) sinkOf(k *lockSink) {
	if r != nil {
		r.sink = k
	}
}

// dmlWritten is the bytes the statement wrote, when the emulator said.
func (r *queryRecord) dmlWritten() {
	b, ok := r.sink.written()
	if !ok || len(b) == 0 {
		return
	}
	var sum int64
	for _, n := range b {
		sum += n
	}
	r.exec.bytesWritten, r.exec.bytesKnown = sum, true
}

// startQuery begins measuring req, or is nil for a request that runs
// nothing (PLAN mode).
func (s *Instances) startQuery(ctx context.Context, req *spannerpb.ExecuteSqlRequest) *queryRecord {
	if req.GetQueryMode() == spannerpb.ExecuteSqlRequest_PLAN {
		return nil
	}
	tx := req.GetTransaction()
	r := &queryRecord{s: s, start: s.now(), req: req, txnID: tx.GetId()}
	r.txn, r.begins = s.selectorTxn(tx)
	r.exec = queryExec{db: databaseOfSession(req.GetSession()), text: req.GetSql(), tag: req.GetRequestOptions().GetRequestTag(),
		partitioned: len(req.GetPartitionToken()) > 0, pdml: s.txns.isPDML(tx.GetId()), rw: r.txn != nil || r.begins}
	return r
}

// optimizer notes the version and package the query ran with.
func (r *queryRecord) optimizer(eff optimizerInEffect) {
	if r == nil {
		return
	}
	r.exec.version, _ = strconv.ParseInt(eff.version, 10, 64)
	r.exec.pkg = eff.pkg
}

// measureMode is the mode the engine runs the request in, so that its
// time is measured: PROFILE, whose statistics the front takes and drops,
// for NORMAL and WITH_STATS (emulatorMode), but not for a partitioned
// query or partitioned DML, which the engine runs as they are.
func (r *queryRecord) measureMode(req *spannerpb.ExecuteSqlRequest) (*spannerpb.ExecuteSqlRequest, bool) {
	if r == nil || r.exec.partitioned || r.exec.pdml || req.GetQueryMode() != spannerpb.ExecuteSqlRequest_NORMAL {
		return emulatorMode(req)
	}
	out := proto.Clone(req).(*spannerpb.ExecuteSqlRequest)
	out.QueryMode = spannerpb.ExecuteSqlRequest_PROFILE
	return out, true
}

// stripStats drops what a request in NORMAL or WITH_STATS mode does not
// return from the PROFILE statistics the engine answered: the plan, and in
// NORMAL mode the query statistics too.
func stripStats(mode spannerpb.ExecuteSqlRequest_QueryMode, st *spannerpb.ResultSetStats) *spannerpb.ResultSetStats {
	if st == nil {
		return nil
	}
	st.QueryPlan = nil
	if mode == spannerpb.ExecuteSqlRequest_NORMAL {
		st.QueryStats = nil
		if st.GetRowCount() == nil {
			return nil
		}
	}
	return st
}

// engineStats notes the engine's time from the PROFILE statistics.
func (r *queryRecord) engineStats(st *spannerpb.ResultSetStats) {
	if r == nil {
		return
	}
	if d, ok := engineTime(st); ok {
		r.engine, r.hasCPU = d, true
	}
	// the plan's build time, which the profiled statistics carry as
	// query_plan_creation_time (planstats.go)
	if d, ok := parseMsecs(st.GetQueryStats().GetFields()["query_plan_creation_time"].GetStringValue()); ok {
		r.exec.planTime, r.exec.planKnown = d, true
	}
	if n := st.GetQueryStats().GetFields()["rows_scanned"].GetStringValue(); n != "" {
		r.exec.scanned, _ = strconv.ParseInt(n, 10, 64)
		r.exec.scannedKnown = true
	}
	if c := st.GetRowCountExact(); c > 0 {
		r.exec.written = c
	}
}

// began notes the transaction the answer began.
func (r *queryRecord) began(tx *spannerpb.Transaction) {
	if r == nil || !r.begins || tx == nil {
		return
	}
	r.txnID = tx.GetId()
	r.txn = r.s.begunInline(r.req, tx, r.start)
}

// done records the execution, its rows and bytes, or its error.
func (r *queryRecord) done(ctx context.Context, err error, rows, bytes int64) {
	if r == nil {
		return
	}
	now := r.s.now()
	r.exec.at = now
	r.exec.latency = now.Sub(r.start)
	r.exec.cpu = r.exec.latency
	if r.hasCPU {
		r.exec.cpu = min(r.engine, r.exec.latency)
	}
	r.exec.rows, r.exec.bytes = rows, bytes
	if r.exec.stmts <= 1 && isDML(r.req.GetSql()) {
		r.dmlWritten()
	}
	if err != nil {
		r.exec.failed = true
		r.exec.cancelled, r.exec.timedOut = failure(ctx, err)
		r.exec.written, r.exec.scannedKnown, r.exec.planKnown = 0, false, false
	}
	r.s.stats.recordQuery(r.exec)
	if r.txn != nil {
		if err != nil {
			r.s.abortedIn(r.txnID, r.txn, err)
			return
		}
		read, write, del, ops := r.s.statementEffects(ctx, r.req, r.exec.written)
		var written int64
		if r.exec.bytesKnown {
			written = r.exec.bytesWritten
			for _, o := range ops {
				o.Bytes = written
			}
		}
		r.s.txns.note(r.txn, r.req.GetRequestOptions().GetTransactionTag(), read, write, del, ops, written)
	}
}

// statementEffects are a statement's read columns (its plan's scans) and,
// for DML, its written columns, deleted table and rows written.
func (s *Instances) statementEffects(ctx context.Context, req *spannerpb.ExecuteSqlRequest, written int64) (read, write, del []string, ops map[string]*tableOps) {
	sc := s.cachedSchema(ctx, req.GetSession())
	if sc == nil {
		return nil, nil, nil, nil
	}
	read = scanColumns(req.GetSql(), sc)
	if !isDML(req.GetSql()) {
		return read, nil, nil, nil
	}
	table, cols, isDel := dmlEffects(req.GetSql(), sc.pg)
	if table == "" {
		return read, nil, nil, nil
	}
	if t := sc.table(table); t != nil {
		table = t.name
	}
	if isDel {
		return read, nil, []string{table}, nil
	}
	for _, c := range cols {
		write = append(write, table+"."+c)
	}
	return read, write, nil, map[string]*tableOps{table: {Count: written}}
}

// schemaCacheTTL is how long the front reuses a database's schema to name
// the columns a transaction's statements read.
const schemaCacheTTL = 10 * time.Second

type cachedPlanSchema struct {
	sc *planSchema
	at time.Time
}

// cachedSchema is the database's schema, read at most every
// schemaCacheTTL; nil when it cannot be read.
func (s *Instances) cachedSchema(ctx context.Context, session string) *planSchema {
	db := databaseOfSession(session)
	s.schemaMu.Lock()
	c, ok := s.schemas[db]
	s.schemaMu.Unlock()
	if ok && s.now().Sub(c.at) < schemaCacheTTL {
		return c.sc
	}
	sc, err := s.readPlanSchema(ctx, session)
	if err != nil {
		return nil
	}
	s.schemaMu.Lock()
	s.schemas[db] = cachedPlanSchema{sc: sc, at: s.now()}
	s.schemaMu.Unlock()
	return sc
}

// forgetSchema drops database's cached schema (its DDL changed it).
func (s *Instances) forgetSchema(database string) {
	s.schemaMu.Lock()
	delete(s.schemas, database)
	s.schemaMu.Unlock()
}

// scanColumns are the "table.column"s a statement's plan scans, empty
// when the planner does not plan it.
func scanColumns(sql string, sc *planSchema) []string {
	ps, stmt, err := parseStatementSQL(sql, sc.pg)
	if err != nil {
		return nil
	}
	b := &planBuilder{ps: ps, schema: sc, ctes: map[string]*sqlCTE{}, cols: map[*sqlExpr]colRef{},
		subPlans: map[*sqlExpr]*planOp{}, orderFor: map[*sqlSelect][]sqlOrder{}}
	var root *planOp
	if stmt.dml != nil {
		root, err = b.buildDML(stmt.dml)
	} else {
		root, err = b.buildPlan(stmt.query)
	}
	if err != nil {
		return nil
	}
	nodes, _ := planNodes(root)
	seen := map[string]bool{}
	for _, n := range nodes {
		if n.GetDisplayName() != "Scan" {
			continue
		}
		f := n.GetMetadata().GetFields()
		target := f["scan_target"].GetStringValue()
		table := target
		if f["scan_type"].GetStringValue() == "IndexScan" {
			if ix := sc.index(target); ix != nil {
				table = ix.table
			}
		}
		if t := sc.table(table); t != nil {
			table = t.name
		}
		for _, l := range n.GetChildLinks() {
			if v := l.GetVariable(); v != "" && table != "" {
				seen[table+"."+v] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}
