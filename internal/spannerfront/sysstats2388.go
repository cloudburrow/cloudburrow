package spannerfront

// Spanner's statistics tables (#2388): SPANNER_SYS.QUERY_STATS_*,
// READ_STATS_*, TXN_STATS_* and LOCK_STATS_*, each TOP and TOTAL, over
// 1-minute, 10-minute and 1-hour intervals, as Google's introspection
// pages describe them (docs re-read 2026-12-02:
// <https://docs.cloud.google.com/spanner/docs/introspection/query-statistics>,
// read-statistics, transaction-statistics, lock-statistics).
//
// The front sees every data call (Claims claims them all since #2388), so
// it measures each execution as it passes: a query's or a DML statement's
// latency (the request to its last row), CPU time (the engine's own time
// running it: the emulator's PROFILE elapsed_time, the engine evaluating a
// query in one thread, as planstats.go measures an operator), rows and
// bytes returned (the documented data sizes of the values, below), rows
// written (a DML statement's exact row count), whether it failed, was
// cancelled or timed out, and whether it ran in a read-write transaction;
// a read's rows, bytes and time; a read-write transaction's attempts,
// commits, aborts, retries, latencies, columns and bytes. Rows scanned are
// measured on the executions the front samples a plan of (PROFILE's
// scans), at most one a minute for each query (sampledPlanInterval).
//
// Each execution is added to the interval it ended in, for each of the
// three lengths. An interval is readable once it has ended (Google: "the
// most recent intervals available" at 11:59:30 end at 11:59:00, 11:50:00
// and 11:00:00) and for Google's minimum retention after: 6 hours, 4 days
// and 30 days.

import (
	"encoding/json"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// statsGrain is an interval length and its retention.
type statsGrain struct {
	suffix string // the table name's suffix: MINUTE, 10MINUTE, HOUR
	length time.Duration
	keep   time.Duration
}

var statsGrains = [3]statsGrain{
	{"MINUTE", time.Minute, 6 * time.Hour},
	{"10MINUTE", 10 * time.Minute, 4 * 24 * time.Hour},
	{"HOUR", time.Hour, 30 * 24 * time.Hour},
}

// statsTopN is how many rows a TOP table keeps for an interval. Google
// gives no number ("If Spanner is unable to store all queries run during
// the interval, the system prioritizes queries with the highest CPU
// usage"); Query insights' TopN table is "limited to 100" (using-query-
// insights), and CloudBurrow keeps that many in each TOP table, by
// Google's priority. UNVERIFIED (docs re-read 2026-12-02): the tables' own
// limit.
const statsTopN = 100

// statsTextLimit is "truncated to approximately 64KB".
const statsTextLimit = 64 << 10

// Distributions (LATENCY_DISTRIBUTION and the others) are Cloud
// Monitoring's exponential Distribution, one STRUCT in an ARRAY. Google
// documents the type, not the buckets Spanner uses: CloudBurrow's have
// distBuckets finite buckets growing by distGrowth from the column's
// scale, and an underflow and an overflow bucket, so BUCKET_COUNTS always
// has distBuckets+2 counts. UNVERIFIED (docs re-read 2026-12-02): Spanner's
// NUM_FINITE_BUCKETS, GROWTH_FACTOR and SCALE.
const (
	distBuckets = 40
	distGrowth  = 2.0
	// a latency's or CPU time's scale: 1 microsecond, in seconds; a
	// count's (rows scanned, participants) and a lock wait's (in
	// microseconds) scale is 1
	distScaleSeconds = 1e-6
	distScaleCount   = 1
)

// expDist is an exponential distribution.
type expDist struct {
	Count   int64   `json:"count"`
	Mean    float64 `json:"mean"`
	SSD     float64 `json:"ssd"`
	Scale   float64 `json:"scale"`
	Buckets []int64 `json:"buckets"`
}

func newDist(scale float64) *expDist {
	return &expDist{Scale: scale, Buckets: make([]int64, distBuckets+2)}
}

// bucketOf is v's bucket: 0 below the scale, i for [scale*g^(i-1),
// scale*g^i), distBuckets+1 at or past the last bound.
func bucketOf(v, scale float64) int {
	if !(v >= scale) {
		return 0
	}
	i := int(math.Floor(math.Log(v/scale)/math.Log(distGrowth))) + 1
	// the logarithm's rounding at a bound
	for i > 1 && v < scale*math.Pow(distGrowth, float64(i-1)) {
		i--
	}
	for i <= distBuckets && v >= scale*math.Pow(distGrowth, float64(i)) {
		i++
	}
	if i > distBuckets+1 {
		i = distBuckets + 1
	}
	return i
}

// add adds a value (Welford's update of the mean and the sum of squared
// deviations).
func (d *expDist) add(v float64) {
	d.Count++
	delta := v - d.Mean
	d.Mean += delta / float64(d.Count)
	d.SSD += delta * (v - d.Mean)
	d.Buckets[bucketOf(v, d.Scale)]++
}

// merge adds o's values.
func (d *expDist) merge(o *expDist) {
	if o == nil || o.Count == 0 {
		return
	}
	n := d.Count + o.Count
	delta := o.Mean - d.Mean
	d.SSD += o.SSD + delta*delta*float64(d.Count)*float64(o.Count)/float64(n)
	d.Mean += delta * float64(o.Count) / float64(n)
	d.Count = n
	for i := range d.Buckets {
		if i < len(o.Buckets) {
			d.Buckets[i] += o.Buckets[i]
		}
	}
}

func (d *expDist) clone() *expDist {
	if d == nil {
		return nil
	}
	c := *d
	c.Buckets = append([]int64(nil), d.Buckets...)
	return &c
}

// distJSON is a distribution as the _JSON_STRING columns write it: a JSON
// object with the STRUCT's fields. UNVERIFIED (docs re-read 2026-12-02):
// Google gives the structure ("a JSON object with the same structure as
// the STRUCT"), not an example, so the keys are the STRUCT's field names.
func distJSON(d *expDist) string {
	if d == nil {
		return ""
	}
	b, _ := json.Marshal(struct {
		Count   int64   `json:"COUNT"`
		Mean    float64 `json:"MEAN"`
		SSD     float64 `json:"SUM_OF_SQUARED_DEVIATION"`
		N       int64   `json:"NUM_FINITE_BUCKETS"`
		Growth  float64 `json:"GROWTH_FACTOR"`
		Scale   float64 `json:"SCALE"`
		Buckets []int64 `json:"BUCKET_COUNTS"`
	}{d.Count, d.Mean, d.SSD, distBuckets, distGrowth, d.Scale, d.Buckets})
	return string(b)
}

// queryAcc is one query's (or, for a TOTAL table, every query's)
// executions in an interval.
type queryAcc struct {
	Tag       string `json:"tag,omitempty"`
	Type      string `json:"type,omitempty"`
	Text      string `json:"text,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	FP        int64  `json:"fp,omitempty"`

	Exec      int64 `json:"exec"`
	Failed    int64 `json:"failed,omitempty"`
	Cancelled int64 `json:"cancelled,omitempty"`
	TimedOut  int64 `json:"timedOut,omitempty"`
	Stmts     int64 `json:"stmts,omitempty"`
	RW        int64 `json:"rw,omitempty"`

	Latency       float64 `json:"latency"`
	FailedLatency float64 `json:"failedLatency,omitempty"`
	Rows          float64 `json:"rows"`
	Bytes         float64 `json:"bytes"`
	CPU           float64 `json:"cpu"`
	RowsWritten   float64 `json:"rowsWritten,omitempty"`
	// BytesWritten is measured on BytesWrittenN executions (round 3: the
	// patched emulator reports a DML statement's).
	BytesWritten  float64 `json:"bytesWritten,omitempty"`
	BytesWrittenN int64   `json:"bytesWrittenN,omitempty"`
	// Scanned is measured on the sampled executions, ScannedN of them.
	Scanned  float64 `json:"scanned,omitempty"`
	ScannedN int64   `json:"scannedN,omitempty"`
	// PlanTime is the time the sampled executions' plans took to build,
	// PlanN of them (round 2).
	PlanTime float64 `json:"planTime,omitempty"`
	PlanN    int64   `json:"planN,omitempty"`

	LatDist  *expDist `json:"latDist"`
	CPUDist  *expDist `json:"cpuDist"`
	ScanDist *expDist `json:"scanDist"`

	Versions []int64  `json:"versions,omitempty"`
	Packages []string `json:"packages,omitempty"`
}

func newQueryAcc() *queryAcc {
	return &queryAcc{LatDist: newDist(distScaleSeconds), CPUDist: newDist(distScaleSeconds), ScanDist: newDist(distScaleCount)}
}

// readAcc is one read shape's (or every read's) executions.
type readAcc struct {
	Tag  string   `json:"tag,omitempty"`
	Type string   `json:"type,omitempty"`
	Cols []string `json:"cols,omitempty"`
	FP   int64    `json:"fp,omitempty"`

	Exec       int64   `json:"exec"`
	Rows       float64 `json:"rows"`
	Bytes      float64 `json:"bytes"`
	CPU        float64 `json:"cpu"`
	ClientWait float64 `json:"clientWait"`
	LockWait   float64 `json:"lockWait,omitempty"`
	RW         int64   `json:"rw,omitempty"`
}

// tableOps is OPERATIONS_BY_TABLE's entry for a table.
type tableOps struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
}

// txnAcc is one transaction's (or every transaction's) attempts.
type txnAcc struct {
	Tag       string   `json:"tag,omitempty"`
	FP        int64    `json:"fp,omitempty"`
	ReadCols  []string `json:"readCols,omitempty"`
	WriteCols []string `json:"writeCols,omitempty"`
	DelTables []string `json:"delTables,omitempty"`

	Attempts, Commits, Aborts, Retries, FailedPre int64
	SerPess, SerOpt, RRPess, RROpt                int64

	Participants float64 `json:"participants"`
	TotalLatency float64 `json:"totalLatency"`
	CommitLat    float64 `json:"commitLatency"`
	Bytes        float64 `json:"bytes"`

	TotalDist  *expDist             `json:"totalDist"`
	CommitDist *expDist             `json:"commitDist"`
	PartDist   *expDist             `json:"partDist"`
	Ops        map[string]*tableOps `json:"ops,omitempty"`
}

func newTxnAcc() *txnAcc {
	return &txnAcc{TotalDist: newDist(distScaleSeconds), CommitDist: newDist(distScaleSeconds), PartDist: newDist(distScaleCount),
		Ops: map[string]*tableOps{}}
}

// statsInterval is a database's statistics for one interval.
type statsInterval struct {
	Queries map[string]*queryAcc `json:"queries,omitempty"`
	QTotal  *queryAcc            `json:"qTotal,omitempty"`
	Reads   map[string]*readAcc  `json:"reads,omitempty"`
	RTotal  *readAcc             `json:"rTotal,omitempty"`
	Txns    map[string]*txnAcc   `json:"txns,omitempty"`
	TTotal  *txnAcc              `json:"tTotal,omitempty"`
	// Locks are the lock waits by row key range (sysstatslocks2388.go).
	Locks  map[string]*lockAcc `json:"locks,omitempty"`
	LTotal *lockAcc            `json:"lTotal,omitempty"`
}

// planSample is a query execution whose plan the front sampled, for Query
// insights' Query plan samples.
type planSample struct {
	At      time.Time `json:"at"`
	Latency float64   `json:"latency"`
	CPU     float64   `json:"cpu"`
	Rows    int64     `json:"rows"`
	Scanned int64     `json:"scanned"`
	// Plan is the QueryPlan with its execution statistics, in its wire
	// form.
	Plan []byte `json:"plan"`
}

// samplesKept is how many plan samples the front keeps for a query, the
// newest. UNVERIFIED (docs re-read 2026-12-02 <https://docs.cloud.google.com/spanner/docs/using-query-insights>):
// Google states neither how often it samples a plan nor how many it keeps.
const samplesKept = 60

// sampledPlanInterval is how often the front samples a query's plan: at
// most once in each minute. UNVERIFIED (docs re-read 2026-12-02), as
// samplesKept.
const sampledPlanInterval = time.Minute

// dbStats is a database's statistics: its intervals by length (the index
// in statsGrains) and end (Unix seconds), and its queries' plan samples by
// fingerprint.
type dbStats struct {
	Grains  [3]map[int64]*statsInterval `json:"grains"`
	Samples map[int64][]*planSample     `json:"samples,omitempty"`
}

func newDBStats() *dbStats {
	d := &dbStats{Samples: map[int64][]*planSample{}}
	for i := range d.Grains {
		d.Grains[i] = map[int64]*statsInterval{}
	}
	return d
}

// sysStats is every database's statistics.
type sysStats struct {
	mu  sync.Mutex
	dbs map[string]*dbStats
	// saved changes identity whenever the statistics are written out
	// (state.go's copy), at most every statsSaveEvery.
	saved     *int
	dirty     bool
	lastSaved time.Time
}

const statsSaveEvery = 30 * time.Second

func newSysStats() *sysStats { return &sysStats{dbs: map[string]*dbStats{}} }

// intervalEnd is the end of the interval of length d that t falls in: an
// execution at 11:58:30 is in the minute that ends at 11:59:00.
func intervalEnd(t time.Time, d time.Duration) int64 {
	return t.UTC().Truncate(d).Add(d).Unix()
}

// fingerprint is TEXT_FINGERPRINT and FPRINT: a 64-bit hash, kept
// non-negative. UNVERIFIED (docs re-read 2026-12-02): Google does not say
// which hash; its examples are non-negative.
func fingerprint(s string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return int64(h.Sum64() & math.MaxInt64)
}

// truncText is text cut to statsTextLimit bytes on a character boundary.
func truncText(text string) (string, bool) {
	if len(text) <= statsTextLimit {
		return text, false
	}
	cut := statsTextLimit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut], true
}

// batchText is a batch DML's TEXT: "the set of SQL statements are
// flattened into a single row, concatenated using a semicolon delimiter.
// Consecutive identical SQL texts are deduplicated". UNVERIFIED (docs
// re-read 2026-12-02): whether a space follows the semicolon.
func batchText(stmts []string) string {
	var out []string
	for i, s := range stmts {
		if i > 0 && s == stmts[i-1] {
			continue
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

// queryExec is one execution the front measured.
type queryExec struct {
	db, text, tag string
	partitioned   bool
	pdml          bool
	stmts         int64
	at            time.Time
	latency, cpu  time.Duration
	rows, bytes   int64
	scanned       int64
	scannedKnown  bool
	planTime      time.Duration
	planKnown     bool
	written       int64
	// bytesWritten is a DML statement's bytes written, when the emulator
	// reported them (round 3).
	bytesWritten int64
	bytesKnown   bool
	rw           bool
	failed       bool
	cancelled    bool
	timedOut     bool
	version      int64
	pkg          string
}

// db is database's statistics, made when absent. st.mu is held.
func (st *sysStats) db(database string) *dbStats {
	d := st.dbs[database]
	if d == nil {
		d = newDBStats()
		st.dbs[database] = d
	}
	return d
}

// interval is database's interval of grain g that at falls in. st.mu is
// held.
func (st *sysStats) interval(database string, g int, at time.Time) *statsInterval {
	d := st.db(database)
	end := intervalEnd(at, statsGrains[g].length)
	iv := d.Grains[g][end]
	if iv == nil {
		iv = &statsInterval{Queries: map[string]*queryAcc{}, Reads: map[string]*readAcc{}, Txns: map[string]*txnAcc{}, Locks: map[string]*lockAcc{}}
		d.Grains[g][end] = iv
	}
	return iv
}

// prune drops the intervals past their retention. st.mu is held.
func (st *sysStats) prune(now time.Time) {
	for _, d := range st.dbs {
		for g, m := range d.Grains {
			oldest := now.Add(-statsGrains[g].keep).Unix()
			for end := range m {
				if end <= oldest {
					delete(m, end)
				}
			}
		}
		for fp, ss := range d.Samples {
			kept := ss[:0]
			for _, s := range ss {
				if now.Sub(s.At) < statsGrains[2].keep {
					kept = append(kept, s)
				}
			}
			if len(kept) == 0 {
				delete(d.Samples, fp)
			} else {
				d.Samples[fp] = kept
			}
		}
	}
}

func (st *sysStats) touched(now time.Time) {
	st.dirty = true
	st.prune(now)
}

// queryKey is a query's row in a TOP table: its fingerprint and type.
func queryKey(fp int64, typ string) string {
	return typ + "/" + strconv.FormatInt(fp, 10)
}

// recordQuery adds an execution.
func (st *sysStats) recordQuery(e queryExec) {
	// "A partitioned DML statement that failed, is canceled, or is
	// executing has an execution count of zero"
	if e.pdml && e.failed {
		return
	}
	typ := "QUERY"
	if e.partitioned || e.pdml {
		typ = "PARTITIONED_QUERY"
	}
	text, truncated := truncText(e.text)
	fp := fingerprint(text)
	if e.tag != "" && !e.pdml {
		// "For partitioned DMLs, TEXT_FINGERPRINT is always the hash of
		// the TEXT value"
		fp = fingerprint(e.tag)
	}
	if e.stmts == 0 {
		e.stmts = 1
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for g := range statsGrains {
		iv := st.interval(e.db, g, e.at)
		k := queryKey(fp, typ)
		q := iv.Queries[k]
		if q == nil {
			q = newQueryAcc()
			q.Tag, q.Type, q.Text, q.Truncated, q.FP = e.tag, typ, text, truncated, fp
			iv.Queries[k] = q
		}
		q.add(e)
		if iv.QTotal == nil {
			iv.QTotal = newQueryAcc()
		}
		iv.QTotal.add(e)
	}
	st.touched(e.at)
}

func (q *queryAcc) add(e queryExec) {
	lat, cpu := e.latency.Seconds(), e.cpu.Seconds()
	q.Exec++
	q.Stmts += e.stmts
	q.Latency += lat
	q.LatDist.add(lat)
	q.CPU += cpu
	q.CPUDist.add(cpu)
	q.Rows += float64(e.rows)
	q.Bytes += float64(e.bytes)
	q.RowsWritten += float64(e.written)
	if e.bytesKnown && !e.failed {
		q.BytesWritten += float64(e.bytesWritten)
		q.BytesWrittenN++
	}
	if e.rw {
		q.RW++
	}
	if e.failed && !e.pdml {
		q.Failed++
		q.FailedLatency += lat
		if e.cancelled {
			q.Cancelled++
		}
		if e.timedOut {
			q.TimedOut++
		}
	}
	if e.planKnown {
		q.PlanTime += e.planTime.Seconds()
		q.PlanN++
	}
	if e.scannedKnown {
		q.Scanned += float64(e.scanned)
		q.ScannedN++
		q.ScanDist.add(float64(e.scanned))
	}
	if e.version != 0 && !containsInt(q.Versions, e.version) {
		q.Versions = append(q.Versions, e.version)
		sort.Slice(q.Versions, func(i, j int) bool { return q.Versions[i] < q.Versions[j] })
	}
	if e.pkg != "" && !containsString(q.Packages, e.pkg) {
		q.Packages = append(q.Packages, e.pkg)
		sort.Strings(q.Packages)
	}
}

func containsInt(s []int64, v int64) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func containsString(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// readExec is one read the front measured.
type readExec struct {
	db, tag     string
	cols        []string
	partitioned bool
	at          time.Time
	cpu, wait   time.Duration
	lockWait    time.Duration
	rows, bytes int64
	rw          bool
}

// recordRead adds a read.
func (st *sysStats) recordRead(e readExec) {
	typ := "READ"
	if e.partitioned {
		typ = "PARTITIONED_READ"
	}
	cols := append([]string(nil), e.cols...)
	sort.Strings(cols)
	fp := fingerprint(strings.Join(cols, ","))
	if e.tag != "" {
		fp = fingerprint(e.tag)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for g := range statsGrains {
		iv := st.interval(e.db, g, e.at)
		k := typ + "/" + strconv.FormatInt(fp, 10)
		r := iv.Reads[k]
		if r == nil {
			r = &readAcc{Tag: e.tag, Type: typ, Cols: cols, FP: fp}
			iv.Reads[k] = r
		}
		r.add(e)
		if iv.RTotal == nil {
			iv.RTotal = &readAcc{}
		}
		iv.RTotal.add(e)
	}
	st.touched(e.at)
}

func (r *readAcc) add(e readExec) {
	r.Exec++
	r.Rows += float64(e.rows)
	r.Bytes += float64(e.bytes)
	r.CPU += e.cpu.Seconds()
	r.ClientWait += e.wait.Seconds()
	r.LockWait += e.lockWait.Seconds()
	if e.rw {
		r.RW++
	}
}

// txnAttempt is one read-write transaction attempt that ended.
type txnAttempt struct {
	db, tag             string
	at                  time.Time
	readCols, writeCols []string
	delTables           []string
	committed           bool // it called Commit
	aborted             bool
	retry               bool
	failedPrecondition  bool
	repeatableRead      bool
	optimistic          bool
	total, commit       time.Duration
	bytes               int64
	ops                 map[string]*tableOps
}

// txnFingerprint is FPRINT: the tag's hash, else "the hash calculated
// based on the operations involved in the transaction": its read and
// written columns and deleted tables. UNVERIFIED (docs re-read 2026-12-02):
// the operations Google hashes.
func (a *txnAttempt) fingerprint() int64 {
	if a.tag != "" {
		return fingerprint(a.tag)
	}
	return fingerprint("r:" + strings.Join(a.readCols, ",") + "|w:" + strings.Join(a.writeCols, ",") + "|d:" + strings.Join(a.delTables, ","))
}

// recordTxn adds a transaction attempt.
func (st *sysStats) recordTxn(a txnAttempt) {
	for _, s := range [][]string{a.readCols, a.writeCols, a.delTables} {
		sort.Strings(s)
	}
	fp := a.fingerprint()
	st.mu.Lock()
	defer st.mu.Unlock()
	for g := range statsGrains {
		iv := st.interval(a.db, g, a.at)
		k := strconv.FormatInt(fp, 10)
		t := iv.Txns[k]
		if t == nil {
			t = newTxnAcc()
			t.Tag, t.FP = a.tag, fp
			iv.Txns[k] = t
		}
		t.add(a)
		if iv.TTotal == nil {
			iv.TTotal = newTxnAcc()
		}
		iv.TTotal.add(a)
	}
	st.touched(a.at)
}

func (t *txnAcc) add(a txnAttempt) {
	t.ReadCols = unionSorted(t.ReadCols, a.readCols)
	t.WriteCols = unionSorted(t.WriteCols, a.writeCols)
	t.DelTables = unionSorted(t.DelTables, a.delTables)
	t.Attempts++
	switch {
	case a.repeatableRead && a.optimistic:
		t.RROpt++
	case a.repeatableRead:
		t.RRPess++
	case a.optimistic:
		t.SerOpt++
	default:
		t.SerPess++
	}
	if a.aborted {
		t.Aborts++
	}
	if a.retry {
		t.Retries++
	}
	if !a.committed {
		return
	}
	t.Commits++
	if a.failedPrecondition {
		t.FailedPre++
	}
	// the engine keeps every table in one split: a commit has one
	// participant
	t.Participants++
	t.PartDist.add(1)
	t.TotalLatency += a.total.Seconds()
	t.TotalDist.add(a.total.Seconds())
	t.CommitLat += a.commit.Seconds()
	t.CommitDist.add(a.commit.Seconds())
	t.Bytes += float64(a.bytes)
	for table, o := range a.ops {
		e := t.Ops[table]
		if e == nil {
			e = &tableOps{}
			t.Ops[table] = e
		}
		e.Count += o.Count
		e.Bytes += o.Bytes
	}
}

// unionSorted is the sorted union of a and b.
func unionSorted(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string(nil), a...), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// wantSample says whether an execution of the query fp is to be sampled,
// and if so marks the minute taken.
func (st *sysStats) wantSample(database string, fp int64, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	ss := st.db(database).Samples[fp]
	if n := len(ss); n > 0 && now.Sub(ss[n-1].At) < sampledPlanInterval {
		return false
	}
	return true
}

// addSample keeps a plan sample of the query fp.
func (st *sysStats) addSample(database string, fp int64, s *planSample) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d := st.db(database)
	ss := append(d.Samples[fp], s)
	if len(ss) > samplesKept {
		ss = ss[len(ss)-samplesKept:]
	}
	d.Samples[fp] = ss
	st.touched(s.At)
}

// drop forgets database's statistics, or, for an instance's or a
// project's name, its databases'.
func (st *sysStats) drop(name string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for db := range st.dbs {
		if db == name || strings.HasPrefix(db, name+"/") {
			delete(st.dbs, db)
			st.dirty = true
		}
	}
}

// reset forgets everything.
func (st *sysStats) reset() {
	st.mu.Lock()
	st.dbs = map[string]*dbStats{}
	// nothing to write: the state directory is cleared
	st.saved, st.dirty = nil, false
	st.mu.Unlock()
}

// readable is database's intervals of grain g that have ended by now and
// are kept, oldest first, each with its end. The intervals are shared:
// the caller reads them under st.mu.
func (st *sysStats) readable(database string, g int, now time.Time) []int64 {
	d := st.dbs[database]
	if d == nil {
		return nil
	}
	oldest := now.Add(-statsGrains[g].keep).Unix()
	var ends []int64
	for end := range d.Grains[g] {
		if end <= now.Unix() && end > oldest {
			ends = append(ends, end)
		}
	}
	sort.Slice(ends, func(i, j int) bool { return ends[i] < ends[j] })
	return ends
}

// topQueries is an interval's TOP rows: the statsTopN with the highest
// CPU time, Google's priority.
func topQueries(iv *statsInterval) []*queryAcc {
	out := make([]*queryAcc, 0, len(iv.Queries))
	for _, q := range iv.Queries {
		out = append(out, q)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CPU != out[j].CPU {
			return out[i].CPU > out[j].CPU
		}
		return out[i].FP < out[j].FP
	})
	if len(out) > statsTopN {
		out = out[:statsTopN]
	}
	return out
}

// topReads is the read shapes with the highest CPU time.
func topReads(iv *statsInterval) []*readAcc {
	out := make([]*readAcc, 0, len(iv.Reads))
	for _, r := range iv.Reads {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CPU != out[j].CPU {
			return out[i].CPU > out[j].CPU
		}
		return out[i].FP < out[j].FP
	})
	if len(out) > statsTopN {
		out = out[:statsTopN]
	}
	return out
}

// topTxns is the transactions with "the highest latency, commit attempts,
// and bytes written", in that order.
func topTxns(iv *statsInterval) []*txnAcc {
	out := make([]*txnAcc, 0, len(iv.Txns))
	for _, t := range iv.Txns {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.TotalLatency != b.TotalLatency:
			return a.TotalLatency > b.TotalLatency
		case a.Commits != b.Commits:
			return a.Commits > b.Commits
		case a.Bytes != b.Bytes:
			return a.Bytes > b.Bytes
		}
		return a.FP < b.FP
	})
	if len(out) > statsTopN {
		out = out[:statsTopN]
	}
	return out
}

// sysStatsCopy is the name of the statistics' copy file (state.go).
const sysStatsCopy = "spanner-sys-stats"

// restored is the identity of the statistics just read from their copy.
func (st *sysStats) restored() *int {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.saved = new(int)
	st.dirty = false
	return st.saved
}

// encode is the statistics' copy file (state.go), and decode the reverse.
func (st *sysStats) encode() ([]byte, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return json.Marshal(st.dbs)
}

func (st *sysStats) decode(b []byte) error {
	dbs := map[string]*dbStats{}
	if err := json.Unmarshal(b, &dbs); err != nil {
		return err
	}
	for _, d := range dbs {
		for i := range d.Grains {
			if d.Grains[i] == nil {
				d.Grains[i] = map[int64]*statsInterval{}
			}
		}
		if d.Samples == nil {
			d.Samples = map[int64][]*planSample{}
		}
	}
	st.mu.Lock()
	st.dbs = dbs
	st.mu.Unlock()
	return nil
}

// toSave is the identity of the statistics to write: a new one when they
// changed and statsSaveEvery has passed since the last.
func (st *sysStats) toSave(now time.Time) *int {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.dirty && now.Sub(st.lastSaved) >= statsSaveEvery {
		st.saved = new(int)
		st.dirty = false
		st.lastSaved = now
	}
	return st.saved
}
