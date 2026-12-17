package alloydb

// Query insights' per-execution readings (#2253), from each instance's own
// PostgreSQL server, where #2251 had only pg_stat_statements' totals:
//
//   - the server's log, which every server writes as csvlog
//     (TelemetryArgs) and the collector reads back over SQL
//     (pg_ls_logdir, pg_read_binary_file): each line is written to Cloud
//     Logging as alloydb.googleapis.com/postgres.log on the instance's
//     alloydb.googleapis.com/Instance (System insights' Log errors card
//     counts them), and each statement's duration line
//     (log_min_duration_statement = 0), with its query_id, user, database
//     and client address, is one execution's latency: the latency
//     distributions per query, per application tag (sqlcommenter comments
//     in the statement's text, docs.cloud.google.com/alloydb/docs/
//     using-query-insights#adding-tags-to-sql-queries) and in aggregate;
//   - auto_explain, logging every top-level execution's plan with EXPLAIN
//     (ANALYZE, BUFFERS) (#2261), as the extensions image's copy of it,
//     alloydb_insights_explain (#2311 round 5, insightsExplain), whose
//     settings and "insights plan:" lines are apart from the user's own
//     auto_explain (alloydb.enable_auto_explain and the auto_explain.*
//     flags), or auto_explain itself on a server without that image: its rows (retrieved or affected), shared
//     blocks hit and read, and IO read and write time (the track_io_timing
//     flag on, as PostgreSQL counts it), with its query_id, user, database,
//     client address and tags, the per-execution figures of the
//     aggregate, perquery and pertag execution_time, io_time, row_count
//     and shared_blk_access_count, and the Query plan samples, no more
//     than query_plans_per_minute a minute kept;
//   - pg_stat_activity, sampled every second: the wait events of the
//     processes doing work (wait_count, wait_time), and each query's lock
//     waits (lock_time per query, per tag and in aggregate), which a 1 s
//     sample measures to within that second.
//
// The collector's own statements are not logged (its connections set
// log_min_duration_statement and both auto_explains' log_min_duration to
// -1),
// and the lines of CloudBurrow's management role are left out, as
// Google's pages leave out AlloyDB's own.

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

// The server's log, as TelemetryArgs has every server write it: csvlog
// in $PGDATA/log, a file a minute (postgresql-MM.csv), each overwritten
// an hour later, so an hour of lines is kept on the volume, and never
// more than about telemetryLogDiskMax of them (boundLogDisk, #2659).
const (
	telemetryLogDir  = "log"
	telemetryLogFile = "postgresql-%M.log"
)

// The bounds on reading the log and on its disk (readLogFrom, #2659,
// #2810): variables so a test can scale them down.
var (
	// telemetryReadMax bounds one file's read in one pass, which the
	// pass's time bounds too; a collector behind reads the log again at
	// its next tick, not logReadEvery ticks later (collect).
	telemetryReadMax int64 = 256 << 20
	// telemetryChunk is one pg_read_binary_file call's length.
	telemetryChunk int64 = 4 << 20
	// telemetryMaxRecord is the most of one csvlog record kept: a longer
	// one is taken as its first telemetryMaxRecord bytes. Well over Cloud
	// Logging's 256 KiB entry, which its line is truncated to anyway.
	telemetryMaxRecord = 4 << 20
	// telemetryLogDiskMax bounds the server's csvlog files' total.
	telemetryLogDiskMax int64 = 1 << 30
	// telemetryHeldMax bounds the log bytes a pass holds the lines of
	// while an older file is read (readLogFrom).
	telemetryHeldMax int64 = 64 << 20
)

// telemetryProcessStart is when this process started: a server started
// after it is read from its start (readLog).
var telemetryProcessStart = time.Now()

// The collector's cadence: pg_stat_activity every second, the log every
// five, and auto_explain's logging checked once a minute.
const (
	waitSampleEvery = time.Second
	logReadEvery    = 5
	planTuneEvery   = 60
)

// Bounds on what one instance keeps.
const (
	maxLatencyKeys = 5000
	maxPlanSamples = 200
)

// LatencyBuckets are the latency distributions' buckets, in microseconds:
// exponential, growth factor 1.4 from 1 us, 64 finite buckets (to about
// 36 minutes). UNVERIFIED: Google publishes no bucket options for the
// insights latencies; these are CloudBurrow's. Docs re-read 2026-11-25,
// still unanswered: https://docs.cloud.google.com/monitoring/api/metrics_gcp_a_b.
var LatencyBuckets = struct {
	Count         int
	Growth, Scale float64
}{64, 1.4, 1}

// insightsExplain is the extensions image's copy of auto_explain that
// Query insights' plans come from (components.AlloyDBInsightsExplain):
// its settings are insightsExplain.*, and its log line "duration: ...
// ms  insights plan:".
const insightsExplain = "alloydb_insights_explain"

// TelemetryArgs are the postgres arguments that have a server write the
// log the collector reads, appended to args (a server's command line,
// whose last setting of a name wins): its shared_preload_libraries keep
// what args preload and add pg_stat_statements, and auto_explain unless
// they preload insightsExplain, whose settings are then the ones set
// here, so the instance's own auto_explain.* flags stay the user's (#2311
// round 5). With insightsExplain, whose settings are CloudBurrow's alone,
// log_min_duration and sample_rate are set here too, so every execution
// has its plan (its rows, blocks and IO time) from the server's first
// statement (#3080: set by the collector's second tick, ALTER SYSTEM and
// a reload a second or two after the instance is READY, a client's first
// INSERT ran before its backend logged plans while its SELECTs just after
// had theirs, and perquery/row_count had no rows for it). With
// auto_explain itself they are left to the collector, which sets them
// with ALTER SYSTEM (an argument would override the user's flags).
func TelemetryArgs(args []string) []string {
	preload := []string{"pg_stat_statements"}
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-c" {
			continue
		}
		if v, ok := strings.CutPrefix(args[i+1], "shared_preload_libraries="); ok {
			preload = nil
			for _, l := range strings.Split(strings.Trim(v, `'"`), ",") {
				if l = strings.TrimSpace(l); l != "" {
					preload = append(preload, l)
				}
			}
		}
	}
	explain := "auto_explain"
	for _, l := range preload {
		if l == insightsExplain {
			explain = insightsExplain
		}
	}
	for _, need := range []string{"pg_stat_statements", explain} {
		have := false
		for _, l := range preload {
			have = have || l == need
		}
		if !have {
			preload = append(preload, need)
		}
	}
	out := append([]string{}, args...)
	if len(out) == 0 {
		out = []string{"postgres"}
	}
	for _, kv := range []string{
		"shared_preload_libraries=" + strings.Join(preload, ","),
		"logging_collector=on", "log_destination=csvlog", "log_directory=" + telemetryLogDir,
		"log_filename=" + telemetryLogFile, "log_rotation_age=1min", "log_rotation_size=0", "log_truncate_on_rotation=on",
		"log_timezone=UTC", "log_min_duration_statement=0", "compute_query_id=on",
		explain + ".log_format=json", explain + ".log_analyze=on", explain + ".log_buffers=on",
		explain + ".log_timing=on", explain + ".log_nested_statements=off",
	} {
		out = append(out, "-c", kv)
	}
	if explain == insightsExplain {
		out = append(out, "-c", explain+".log_min_duration=0", "-c", explain+".sample_rate=1")
	}
	return out
}

// Tags are a statement's application tags, the sqlcommenter keys Query
// insights keeps (others are dropped).
type Tags struct {
	Action, Application, Controller, DBDriver, Framework, Route string
}

// Hash is the tags' tag_hash: a hash of their string.
func (t Tags) Hash() string {
	h := fnv.New64a()
	h.Write([]byte(t.String()))
	return fmt.Sprintf("%016x", h.Sum64())
}

// String is the tags as sqlcommenter writes them, sorted by key.
func (t Tags) String() string {
	var parts []string
	for _, kv := range [][2]string{{"action", t.Action}, {"application", t.Application}, {"controller", t.Controller},
		{"db_driver", t.DBDriver}, {"framework", t.Framework}, {"route", t.Route}} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+"='"+url.QueryEscape(kv[1])+"'")
		}
	}
	return strings.Join(parts, ",")
}

func (t Tags) empty() bool { return t == Tags{} }

var commentRE = regexp.MustCompile(`(?s)/\*(.*?)\*/`)
var commentPairRE = regexp.MustCompile(`([A-Za-z0-9_%.\-]+)\s*=\s*'((?:[^'\\]|\\.)*)'`)

// ParseTags reads the sqlcommenter tags in a statement's comments
// (google.github.io/sqlcommenter/spec: key='value' pairs, separated by
// commas, keys and values URL-encoded): action, application, controller,
// db_driver (or "db driver"), framework and route. ok is whether any was.
func ParseTags(statement string) (Tags, bool) {
	var t Tags
	for _, m := range commentRE.FindAllStringSubmatch(statement, -1) {
		for _, p := range commentPairRE.FindAllStringSubmatch(m[1], -1) {
			k, err := url.QueryUnescape(p[1])
			if err != nil {
				k = p[1]
			}
			raw := strings.ReplaceAll(p[2], `\'`, `'`)
			v, err := url.QueryUnescape(raw)
			if err != nil {
				v = raw
			}
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "action":
				t.Action = v
			case "application":
				t.Application = v
			case "controller":
				t.Controller = v
			case "db_driver", "db driver":
				t.DBDriver = v
			case "framework":
				t.Framework = v
			case "route":
				t.Route = v
			}
		}
	}
	return t, !t.empty()
}

// Histogram is a cumulative latency distribution over LatencyBuckets, in
// microseconds: Buckets has LatencyBuckets.Count+2 counts (underflow,
// the finite buckets, overflow).
type Histogram struct {
	Count      int64
	Sum, SumSq float64
	Buckets    []int64
}

func (h *Histogram) add(us float64) {
	if h.Buckets == nil {
		h.Buckets = make([]int64, LatencyBuckets.Count+2)
	}
	h.Count++
	h.Sum += us
	h.SumSq += us * us
	h.Buckets[latencyBucket(us)]++
}

// latencyBucket is us's bucket index: 0 below Scale, i for
// [Scale*G^(i-1), Scale*G^i), Count+1 beyond.
func latencyBucket(us float64) int {
	if us < LatencyBuckets.Scale {
		return 0
	}
	i := int(math.Floor(math.Log(us/LatencyBuckets.Scale)/math.Log(LatencyBuckets.Growth))) + 1
	if i > LatencyBuckets.Count+1 {
		i = LatencyBuckets.Count + 1
	}
	return i
}

func (h Histogram) clone() Histogram {
	h.Buckets = append([]int64(nil), h.Buckets...)
	return h
}

// LatencyBound is bucket i's upper bound in microseconds (+Inf for the
// overflow).
func LatencyBound(i int) float64 {
	if i > LatencyBuckets.Count {
		return math.Inf(1)
	}
	return LatencyBuckets.Scale * math.Pow(LatencyBuckets.Growth, float64(i))
}

// Percentile is q's latency in microseconds, interpolated within its
// bucket, from bucket counts over LatencyBuckets; 0 for none.
func Percentile(counts []int64, q float64) float64 {
	var total int64
	for _, c := range counts {
		total += c
	}
	if total == 0 {
		return 0
	}
	rank := q * float64(total)
	var seen float64
	for i, c := range counts {
		if c == 0 {
			continue
		}
		if seen+float64(c) >= rank {
			lo := 0.0
			if i > 0 {
				lo = LatencyBound(i - 1)
			}
			hi := LatencyBound(i)
			if math.IsInf(hi, 1) {
				return lo
			}
			return lo + (hi-lo)*(rank-seen)/float64(c)
		}
		seen += float64(c)
	}
	return LatencyBound(len(counts) - 2)
}

// LatencyStat is one key's latency distribution since the collector
// started reading the server: per (database, user, client address), and
// per query (QueryID) or per tag (TagHash) when set.
type LatencyStat struct {
	Database, User, Client string
	QueryID                int64
	TagHash                string
	Hist                   Histogram
}

// LockStat is the time, in microseconds, one key's backends were seen
// waiting on a lock of one type (lw, hw, buffer_pin), by query and tag.
type LockStat struct {
	Database, User, Client, LockType string
	QueryID                          int64
	TagHash                          string
	Us                               int64
}

// ExecStat is one key's executions since the collector started reading
// the server, per (database, user, client address), and per query
// (QueryID) or per tag (TagHash) when set (#2261): Calls and ExecUs from
// the duration lines (the latencies' count and sum), the rest from the
// executions' plans: rows retrieved or affected, shared blocks hit and
// read, IO read and write time in microseconds.
type ExecStat struct {
	Database, User, Client string
	QueryID                int64
	TagHash                string
	Calls                  int64
	ExecUs                 float64
	Rows, SharedHit        int64
	SharedRead             int64
	IOReadUs, IOWriteUs    float64
}

// WaitEventStat is one wait event's waits seen (a process found waiting
// on it at a sample where it was not at the last) and their time.
type WaitEventStat struct {
	Type, Name string
	Count      int64
	Us         float64
}

// PlanSample is one execution's plan, sampled by auto_explain.
type PlanSample struct {
	At                     time.Time
	Database, User, Client string
	QueryID                int64
	DurationMs             float64
	// Plan is EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)'s output.
	Plan json.RawMessage
}

// LogLine is one line of a server's log, for Cloud Logging.
type LogLine struct {
	// Instance is the instance's full name; Project, Location, Cluster and
	// InstanceID its parts.
	Instance, Project, Location, Cluster, InstanceID string
	At                                               time.Time
	// Severity is Cloud Logging's (DEBUG, INFO, NOTICE, WARNING, ERROR,
	// ALERT).
	Severity string
	// Text is the line as PostgreSQL's stderr log would print it, with
	// Cloud SQL's log_line_prefix, and its DETAIL, HINT, CONTEXT and
	// STATEMENT lines after it.
	Text string
	// Fields are the csvlog's columns, by name.
	Fields map[string]string
}

// Telemetry is one instance's readings since the collector started
// reading its server: cumulative, so a reader takes differences.
type Telemetry struct {
	// Reading is whether the collector reads the server.
	Reading bool
	// LogsRead is whether its log was read (its server writes csvlog).
	LogsRead                    bool
	Aggregate, PerQuery, PerTag []LatencyStat
	// Executions is whether the server's log is read, so AggregateExec,
	// PerQueryExec and PerTagExec hold every execution's figures (#2261):
	// its duration line's, and its plan's once auto_explain logs every
	// execution (sample_rate 1: from the server's start with
	// insightsExplain, TelemetryArgs, else set the collector's second
	// tick).
	Executions                              bool
	AggregateExec, PerQueryExec, PerTagExec []ExecStat
	Locks                                   []LockStat
	Waits                                   []WaitEventStat
	// TagValues are the tags by hash; Queries the normalized queries by
	// query_id, as pg_stat_statements names them.
	TagValues map[string]Tags
	Queries   map[int64]string
	// QueryStringLength is the instance's query_string_length.
	QueryStringLength int
	// Advanced is whether the instance has advanced query insights on,
	// and Load then its database load by minute and dimension, the last
	// day's, and LoadHours by hour, the last 30 days' (#2353).
	Advanced  bool
	Load      []LoadSample
	LoadHours []LoadSample
	// AuditBytes and AuditEntries are the pgAudit records' bytes and
	// entries processed, AuditBacklog the bytes of the server's log not
	// read yet (#2278).
	AuditBytes, AuditEntries, AuditBacklog int64
}

// telemetryState is the collector's state for one server.
type telemetryState struct {
	mu       sync.Mutex
	instance MetricInstance
	// eff is the Query insights configuration the collector follows
	// (MetricInstance.effective).
	eff *alloydbpb.Instance_QueryInsightsInstanceConfig
	// load is the database load of the client backends doing work, by
	// minute (its Unix time) and dimension, the last day's, and loadHours
	// by hour, the last 30 days': advanced query insights' dashboard
	// (#2353). loadEntries counts the keys of both.
	load        map[int64]map[LoadKey]*LoadValue
	loadHours   map[int64]map[LoadKey]*LoadValue
	loadEntries int
	conn        *pgx.Conn
	busy        bool
	ticks       int
	// files are the log files read, by name.
	files map[string]*logFile
	// primed is whether the first listing set the offsets (the lines
	// written before the collector started are not read).
	primed  bool
	pending map[string]float64 // a session's bind time, before its execute
	agg     map[latKey]*Histogram
	perQ    map[latKey]*Histogram
	perT    map[latKey]*Histogram
	// exA, exQ and exT are the executions' figures (#2261).
	exA, exQ, exT map[latKey]*ExecStat
	// shown is the executions' figures as they were when a log read
	// began (shownAt, zero when the readings are the live figures): what
	// the readings give until the queries it saw have their texts
	// (readLogNamed, #3080).
	shownAt time.Time
	shown   [3][]ExecStat
	tags    map[string]Tags
	queries map[int64]string
	locks   map[lockKey]int64
	waits   map[[2]string]*WaitEventStat
	// lastWait is each process's wait event at the last sample.
	lastWait  map[int32][2]string
	lastAt    time.Time
	planMin   time.Time
	planCount int
	plans     []PlanSample
	rate      float64 // auto_explain.sample_rate set (1), or -2 before
	// explain is the library the plans come from, once tunePlans has
	// found it: insightsExplain, whose "insights plan:" lines are the
	// samples (the user's auto_explain's "plan:" lines then go to
	// Cloud Logging), or auto_explain, whose "plan:" lines are.
	explain  string
	logsRead bool
	// audits are the pgAudit records read and not yet handed to the audit
	// sink; auditBytes and auditEntries the records' bytes and entries
	// processed, and auditBacklog the bytes of the log not read yet at the
	// last read (#2278).
	audits                                 []AuditEntry
	auditBytes, auditEntries, auditBacklog int64
	// logSkipped are the bytes of the log passed over unread (unread
	// bytes over the disk bound, each pass over announced in postgres.log
	// by a line of its own, #2810), logFreed the bytes freed to keep the
	// log to telemetryLogDiskMax, and diskWarned whether some could not
	// be (#2659).
	logSkipped, logFreed int64
	diskWarned           bool
	// behind is whether the last read left bytes of the log unread, or
	// read a stream chunk or more (a burst).
	behind bool
	// dataDir is the server's data directory (data_directory), read
	// when the collector connects, where the Engine reads its log files
	// (LogFileStreamer, #2810), and stream reads them, ahead of the
	// passes; fileReadFailed is when such a read last failed: the log is
	// read over SQL for fileReadRetry after one.
	dataDir        string
	stream         *logStream
	fileReadFailed time.Time
}

type latKey struct {
	db, user, client string
	query            int64
	tag              string
}

type lockKey struct {
	db, user, client, lock string
	query                  int64
	tag                    string
}

type logFile struct {
	offset int64
	head   []byte
	// partial is the record begun before offset and not ended yet (no
	// more than telemetryMaxRecord of it), and quoted whether offset is
	// inside one of its quoted fields.
	partial []byte
	quoted  bool
	// skip is whether the record begun is longer than telemetryMaxRecord
	// (its first part taken, its rest passed over to its end); resync
	// whether offset may be inside a record (the collector skipped ahead,
	// or the file was emptied), so the next record's start is looked for.
	skip, resync bool
	// freed is how much of the file's start boundLogDisk punched out.
	freed int64
}

// clone is a copy of lf.
func (lf *logFile) clone() *logFile {
	c := *lf
	c.head = append([]byte(nil), lf.head...)
	c.partial = append([]byte(nil), lf.partial...)
	return &c
}

// logPosition is how far a server's log was read: its files' offsets,
// copied, and the server they are of.
type logPosition struct {
	server string
	files  map[string]*logFile
}

// logPosition copies how far st has read its server's log, ok false
// before its first read (which sets the offsets). The caller holds st.mu.
func (st *telemetryState) logPosition() (logPosition, bool) {
	if !st.primed {
		return logPosition{}, false
	}
	files := make(map[string]*logFile, len(st.files))
	for name, lf := range st.files {
		files[name] = lf.clone()
	}
	return logPosition{server: st.instance.Server, files: files}, true
}

// resume has a new st read its server's log on from pos rather than as a
// server first seen (readLog): what the server wrote after the last read,
// before its instance stopped serving (an update restarts its server), is
// neither lost nor shipped twice.
func (st *telemetryState) resume(pos logPosition) {
	if pos.files == nil || pos.server != st.instance.Server {
		return
	}
	st.files, st.primed = pos.files, true
}

func newTelemetryState(mi MetricInstance) *telemetryState {
	return &telemetryState{instance: mi, eff: mi.effective(), load: map[int64]map[LoadKey]*LoadValue{}, files: map[string]*logFile{}, pending: map[string]float64{},
		agg: map[latKey]*Histogram{}, perQ: map[latKey]*Histogram{}, perT: map[latKey]*Histogram{}, tags: map[string]Tags{},
		exA: map[latKey]*ExecStat{}, exQ: map[latKey]*ExecStat{}, exT: map[latKey]*ExecStat{},
		queries: map[int64]string{}, locks: map[lockKey]int64{}, waits: map[[2]string]*WaitEventStat{},
		lastWait: map[int32][2]string{}, rate: -2}
}

// SetLogSink has the collector hand every server log line to sink, in
// the order the server wrote them, a batch at a time (#2810: the writer
// makes one Cloud Logging write of each, not one a line).
func (s *Server) SetLogSink(sink func([]LogLine)) {
	s.telMu.Lock()
	defer s.telMu.Unlock()
	s.logSink = sink
}

// RunTelemetry reads every serving instance's server until stop closes.
func (s *Server) RunTelemetry(stop <-chan struct{}) {
	t := time.NewTicker(waitSampleEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			s.telMu.Lock()
			for _, st := range s.tel {
				st.end()
			}
			s.telMu.Unlock()
			return
		case <-t.C:
			s.telemetryTick()
		}
	}
}

func (st *telemetryState) close() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.conn != nil {
		_ = st.conn.Close(context.Background())
		st.conn = nil
	}
}

// end closes st's connection and its log's streams: st is not read again.
func (st *telemetryState) end() {
	st.close()
	st.mu.Lock()
	stream := st.stream
	st.stream = nil
	st.mu.Unlock()
	stream.close()
}

func (s *Server) telemetryTick() {
	if s.opts.Engine == nil {
		return
	}
	seen := map[string]bool{}
	// known are every instance's servers, serving or not, by key: a
	// server whose instance does not serve keeps its log's position.
	known := map[string]string{}
	var nodes []MetricInstance
	for _, mi := range s.MetricInstances("") {
		for _, srv := range mi.Servers {
			known[telemetryKey(mi.Name, srv)] = srv
		}
		if !mi.Serving {
			continue
		}
		// Each node's server is read on its own (#2277).
		for _, srv := range mi.Servers {
			n := mi
			n.Server = srv
			nodes = append(nodes, n)
		}
	}
	for _, mi := range nodes {
		key := telemetryKey(mi.Name, mi.Server)
		seen[key] = true
		s.telMu.Lock()
		if s.tel == nil {
			s.tel = map[string]*telemetryState{}
		}
		st := s.tel[key]
		// Advanced query insights turned on or off reset the instance's
		// dashboard, as Google's (#2353).
		if st == nil || st.instance.Server != mi.Server || st.instance.advanced() != mi.advanced() {
			pos, ok := s.telLogs[key]
			delete(s.telLogs, key)
			if st != nil {
				st.mu.Lock()
				pos, ok = st.logPosition()
				st.mu.Unlock()
				st.end()
			}
			st = newTelemetryState(mi)
			if ok {
				st.resume(pos)
			}
			s.tel[key] = st
		}
		s.telMu.Unlock()
		st.mu.Lock()
		if st.busy {
			st.mu.Unlock()
			continue
		}
		st.busy = true
		st.instance = mi
		st.eff = mi.effective()
		st.mu.Unlock()
		go func(st *telemetryState) {
			s.collect(st)
			st.mu.Lock()
			st.busy = false
			st.mu.Unlock()
		}(st)
	}
	s.telMu.Lock()
	for k, st := range s.tel {
		if !seen[k] {
			// An instance that stops serving (an update that restarts its
			// server, a stop) keeps how far its server's log was read: the
			// lines written since the last read, up to the server's
			// shutdown, are read when it serves again. Read as a new
			// server's, those in a file not written since its restart were
			// lost (main CI 47759122003: auto_explain's plan of a query run
			// just before UpdateInstance never reached postgres.log).
			st.mu.Lock()
			pos, ok := st.logPosition()
			st.mu.Unlock()
			if ok && known[k] == pos.server {
				if s.telLogs == nil {
					s.telLogs = map[string]logPosition{}
				}
				s.telLogs[k] = pos
			}
			st.end()
			delete(s.tel, k)
		}
	}
	for k, pos := range s.telLogs {
		if known[k] != pos.server {
			// The instance is gone.
			delete(s.telLogs, k)
		}
	}
	s.telMu.Unlock()
}

// telemetryConn connects as the management role with the collector's own
// statements left out of the server's log.
func (s *Server) telemetryConn(ctx context.Context, server string) (*pgx.Conn, error) {
	if s.opts.Engine == nil {
		return nil, fmt.Errorf("no engine")
	}
	addr := s.opts.Engine.Addr(server)
	if addr == "" {
		return nil, fmt.Errorf("the server does not answer")
	}
	cfg, err := pgx.ParseConfig("postgres://" + addr + "/postgres?sslmode=disable&connect_timeout=5")
	if err != nil {
		return nil, err
	}
	cfg.User, cfg.Password = builtinUser, ""
	if s.opts.AdminUser != "" && s.opts.AdminPassword != "" {
		cfg.User, cfg.Password = s.opts.AdminUser, s.opts.AdminPassword
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.RuntimeParams["application_name"] = insightsMarker
	cfg.RuntimeParams["log_min_duration_statement"] = "-1"
	cfg.RuntimeParams["log_statement"] = "none"
	cfg.RuntimeParams["auto_explain.log_min_duration"] = "-1"
	cfg.RuntimeParams[insightsExplain+".log_min_duration"] = "-1"
	// Nor audited by pgAudit (#2278): its reads of the log would be.
	cfg.RuntimeParams["pgaudit.log"] = "none"
	return pgx.ConnectConfig(ctx, cfg)
}

// collect is one tick for one server.
func (s *Server) collect(st *telemetryState) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	st.mu.Lock()
	conn := st.conn
	mi := st.instance
	st.ticks++
	tick := st.ticks
	st.mu.Unlock()
	if conn == nil || conn.IsClosed() {
		c, err := s.telemetryConn(ctx, mi.Server)
		if err != nil {
			return
		}
		conn = c
		explain, err := explainLibrary(ctx, c)
		if err != nil {
			// Not known, the user's auto_explain lines could be taken for
			// Query insights' (observeRecord): the next tick asks again.
			_ = c.Close(context.Background())
			return
		}
		// Where the Engine reads the log's files (#2810).
		var dataDir string
		if _, ok := s.opts.Engine.(LogFileStreamer); ok {
			if err := c.QueryRow(ctx, `SELECT /* `+insightsMarker+` */ current_setting('data_directory')`).Scan(&dataDir); err != nil {
				dataDir = ""
			}
		}
		st.mu.Lock()
		st.conn = c
		st.explain = explain
		st.dataDir = dataDir
		st.mu.Unlock()
	}
	fail := func(err error) {
		if err != nil && (conn.IsClosed() || ctx.Err() != nil) {
			st.close()
		}
	}
	fail(s.sampleActivity(ctx, conn, st))
	st.mu.Lock()
	behind := st.behind
	st.mu.Unlock()
	// A collector behind (a burst, #2810) reads the log at every tick
	// until it has caught up, not every logReadEvery: the server is read
	// in order, its lines never passed over to catch up.
	if tick%logReadEvery == 1 || logReadEvery == 1 || behind {
		fail(s.readLogNamed(ctx, conn, st))
		// A primary's read pool nodes, for query forwarding (#2354).
		fail(s.syncForwarding(ctx, conn, mi))
	} else {
		// The log's disk bound every second, between reads: a burst
		// writes hundreds of MB a second (#2659).
		fail(s.boundLog(ctx, pgLogSource{c: conn}, st))
		// The texts a log read did not get yet (readLogNamed).
		if st.holding() {
			s.nameQueries(ctx, conn, st)
		}
	}
	if tick%planTuneEvery == 2 {
		s.tunePlans(ctx, conn, st)
		s.readQueryTexts(ctx, conn, st)
	}
}

// catchUpWait bounds how long CatchUpLog waits for a collector tick in
// progress on the same server.
const catchUpWait = 3 * time.Second

// CatchUpLog reads instance name's (node 0's) server log now, so its
// readings hold every execution the server has logged so far rather than
// those of the collector's last read, up to logReadEvery seconds old: a
// page reading the readings beside pg_stat_statements then counts the
// same executions (Times called, #2251). It waits for a tick in progress
// (the collector's connection serves one statement at a time) and does
// nothing for a server the collector is not reading yet.
func (s *Server) CatchUpLog(ctx context.Context, name string) {
	st := s.telemetryOf(name)
	if st == nil {
		return
	}
	for deadline := time.Now().Add(catchUpWait); ; {
		st.mu.Lock()
		if !st.busy {
			st.busy = true
			st.mu.Unlock()
			break
		}
		st.mu.Unlock()
		if time.Now().After(deadline) || ctx.Err() != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer func() {
		st.mu.Lock()
		st.busy = false
		st.mu.Unlock()
	}()
	st.mu.Lock()
	conn, primed := st.conn, st.primed
	st.mu.Unlock()
	if conn == nil || conn.IsClosed() || !primed {
		// Not connected, or the first read (which sets the offsets) not
		// made yet: the collector's next tick reads the log.
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := s.readLogNamed(ctx, conn, st); err != nil && (conn.IsClosed() || ctx.Err() != nil) {
		st.close()
	}
}

// namedWait bounds how long the readings keep a log read's executions
// back for their queries' texts (readLogNamed): a query whose text
// pg_stat_statements no longer has is then given without it.
const namedWait = 10 * time.Second

// readLogNamed reads the server's log (readLog) and then the texts of the
// queries just seen, so their per-query series carry their querystring
// from the start (#2261). Until those texts are read (the collector's
// next ticks read them again, nameQueries) the readings give the
// executions as they were before the read (#3080), for up to namedWait:
// a sample taken while a new query had no text yet had its executions in
// its per-tag and aggregate figures while its per-query ones waited for a
// later sample, and a reader saw the tagged SELECT's rows but no
// per-query rows at all (perquery/row_count: SELECT 0, INSERT 0).
func (s *Server) readLogNamed(ctx context.Context, c *pgx.Conn, st *telemetryState) error {
	st.beginNamedRead(time.Now())
	err := s.readLog(ctx, c, st)
	s.nameQueries(ctx, c, st)
	return err
}

// nameQueries reads the texts of the queries executed with none yet, and
// gives the readings the live figures once all have theirs (or namedWait
// is over).
func (s *Server) nameQueries(ctx context.Context, c *pgx.Conn, st *telemetryState) {
	if ids := st.unnamedQueries(); len(ids) > 0 {
		s.readQueryTexts(ctx, c, st, ids...)
	}
	st.endNamedRead(time.Now())
}

// beginNamedRead has the readings give the executions' figures as they
// are at now, unless they already give earlier ones, until endNamedRead
// lets them go (readLogNamed).
func (st *telemetryState) beginNamedRead(now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.shownAt.IsZero() {
		st.shown = [3][]ExecStat{execStats(st.exA), execStats(st.exQ), execStats(st.exT)}
		st.shownAt = now
	}
}

// endNamedRead has the readings give the live figures again once every
// query executed has its text, or the figures were held namedWait by now.
func (st *telemetryState) endNamedRead(now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.shownAt.IsZero() || len(st.unnamedLocked()) > 0 && now.Sub(st.shownAt) < namedWait {
		return
	}
	st.shown, st.shownAt = [3][]ExecStat{}, time.Time{}
}

// holding is whether the readings give held figures (readLogNamed).
func (st *telemetryState) holding() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return !st.shownAt.IsZero()
}

// execStats are m's figures, copies, in a stable order.
func execStats(m map[latKey]*ExecStat) []ExecStat {
	o := make([]ExecStat, 0, len(m))
	for _, e := range m {
		o = append(o, *e)
	}
	sort.Slice(o, func(i, j int) bool {
		a, b := o[i], o[j]
		return fmt.Sprint(a.Database, a.User, a.Client, a.QueryID, a.TagHash) < fmt.Sprint(b.Database, b.User, b.Client, b.QueryID, b.TagHash)
	})
	return o
}

// unnamedQueries are the query_ids executed whose text is not kept yet.
func (st *telemetryState) unnamedQueries() []int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.unnamedLocked()
}

// unnamedLocked is unnamedQueries; the caller holds st.mu.
func (st *telemetryState) unnamedLocked() []int64 {
	seen := map[int64]bool{}
	var out []int64
	for k := range st.exQ {
		if _, ok := st.queries[k.query]; !ok && !seen[k.query] && len(st.queries) < maxLatencyKeys {
			seen[k.query] = true
			out = append(out, k.query)
		}
	}
	for _, m := range st.load {
		for k := range m {
			if _, ok := st.queries[k.QueryID]; k.QueryID != 0 && !ok && !seen[k.QueryID] && len(st.queries) < maxLatencyKeys {
				seen[k.QueryID] = true
				out = append(out, k.QueryID)
			}
		}
	}
	return out
}

// ---- pg_stat_activity ----

// activityRow is one process at a sample.
type activityRow struct {
	PID                    int32
	Backend, State         string
	Database, User, Client string
	QueryID                int64
	WaitType, WaitName     string
	Query                  string
}

func (s *Server) sampleActivity(ctx context.Context, c *pgx.Conn, st *telemetryState) error {
	admin := s.opts.AdminUser
	rows, err := c.Query(ctx, `SELECT /* `+insightsMarker+` */ pid, COALESCE(backend_type, ''), COALESCE(state, ''),
		COALESCE(datname, ''), COALESCE(usename, ''), COALESCE(host(client_addr), ''), COALESCE(query_id, 0),
		COALESCE(wait_event_type, ''), COALESCE(wait_event, ''), COALESCE(query, '')
		FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND COALESCE(usename, '') <> $1`, admin)
	if err != nil {
		return err
	}
	var out []activityRow
	for rows.Next() {
		var r activityRow
		if rows.Scan(&r.PID, &r.Backend, &r.State, &r.Database, &r.User, &r.Client, &r.QueryID, &r.WaitType, &r.WaitName, &r.Query) == nil {
			out = append(out, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.observeActivity(out, s.now())
	return nil
}

// lockTypeOf is Query insights' lock_type of a wait event type: lw
// (LWLock), hw (Lock, heavyweight) or buffer_pin, "" for no lock.
func lockTypeOf(waitType string) string {
	switch waitType {
	case "LWLock":
		return "lw"
	case "Lock":
		return "hw"
	case "BufferPin":
		return "buffer_pin"
	}
	return ""
}

// observeActivity adds one sample: the time since the last one, to each
// waiting process's wait event and to each lock wait. A client backend
// counts while it is active; another process unless it waits in its main
// loop (wait_event_type Activity). UNVERIFIED: which processes Google's
// wait_count and wait_time count; idle sessions, all waiting on
// ClientRead, would swamp them (docs re-read 2026-11-25, still
// unanswered: "processes waited", https://docs.cloud.google.com/monitoring/api/metrics_gcp_a_b). The caller holds st.mu.
func (st *telemetryState) observeActivity(rows []activityRow, now time.Time) {
	elapsed := waitSampleEvery
	if !st.lastAt.IsZero() {
		elapsed = now.Sub(st.lastAt)
		if elapsed <= 0 || elapsed > 10*waitSampleEvery {
			// A gap (a server restart, a stalled read): charge a sample's
			// worth, not the gap.
			elapsed = waitSampleEvery
		}
	}
	st.lastAt = now
	us := elapsed.Microseconds()
	cur := map[int32][2]string{}
	q := st.eff
	for _, r := range rows {
		client := r.Backend == "client backend"
		if client && r.State == "active" && st.instance.advanced() {
			st.observeLoad(r, now, us)
		}
		if client && r.State != "active" || r.WaitType == "" || !client && r.WaitType == "Activity" {
			continue
		}
		ev := [2]string{r.WaitType, r.WaitName}
		cur[r.PID] = ev
		w := st.waits[ev]
		if w == nil {
			w = &WaitEventStat{Type: ev[0], Name: ev[1]}
			st.waits[ev] = w
		}
		if st.lastWait[r.PID] != ev {
			w.Count++
		}
		w.Us += float64(us)
		lt := lockTypeOf(r.WaitType)
		if !client || lt == "" {
			continue
		}
		addr := r.Client
		if !q.GetRecordClientAddress() {
			addr = ""
		}
		tag := ""
		if q.GetRecordApplicationTags() {
			if t, ok := ParseTags(r.Query); ok {
				tag = t.Hash()
				st.tags[tag] = t
			}
		}
		k := lockKey{db: r.Database, user: r.User, client: addr, lock: lt, query: r.QueryID, tag: tag}
		if _, ok := st.locks[k]; ok || len(st.locks) < maxLatencyKeys {
			st.locks[k] += us
		}
	}
	st.lastWait = cur
}

// ---- the server's log ----

// logEntry is one file of the server's log directory.
type logEntry struct {
	name     string
	size     int64
	modified time.Time
}

// logSource is a server's log directory as the collector reads it:
// pgLogSource over SQL, or a test's.
type logSource interface {
	// list is the csvlog files, oldest first.
	list(ctx context.Context) ([]logEntry, error)
	// started is when the server started.
	started(ctx context.Context) (time.Time, error)
	// read is n bytes of name from offset on (fewer at its end).
	read(ctx context.Context, name string, offset, n int64) ([]byte, error)
	// free punches name's bytes before upTo out (they read as zeros,
	// and take no disk), keeping its length.
	free(ctx context.Context, name string, upTo int64) error
	// truncate empties name.
	truncate(ctx context.Context, name string) error
}

// bodyReader is a logSource with a faster way to read the log's bytes than
// read, which the pass reads the files' bodies with: chunk bytes a call.
type bodyReader interface {
	readBody(ctx context.Context, name string, offset, n int64) ([]byte, error)
	chunk() int64
	// readMax bounds one file's read in one pass.
	readMax() int64
	// readAhead has name's bytes from offset on, up to end, read ahead,
	// beside the pass and after it.
	readAhead(name string, offset, end int64)
	// via says how the bodies are read, for the pass's rate line.
	via() string
}

// fileLogSource is a log source whose files' bodies the Engine reads
// where they are (LogFileStreamer, through st's logStream), and the source
// itself when that fails.
type fileLogSource struct {
	logSource
	stream *logStream
	// failed is called when a read fails, which the source then made.
	failed func(error)
	// down is set once a read failed: the pass's other reads are the
	// source's.
	down *atomic.Bool
}

func (f fileLogSource) via() string    { return "from its files" }
func (f fileLogSource) chunk() int64   { return telemetryFileChunk }
func (f fileLogSource) readMax() int64 { return telemetryFileReadMax }

func (f fileLogSource) readAhead(name string, offset, end int64) {
	if f.down.Load() || !logFileName.MatchString(name) {
		return
	}
	f.stream.ahead(name, offset, end)
}

// readBody reads through the stream, and from the source when it cannot.
func (f fileLogSource) readBody(ctx context.Context, name string, offset, n int64) ([]byte, error) {
	if f.down.Load() {
		return f.read(ctx, name, offset, min(n, telemetryChunk))
	}
	if !logFileName.MatchString(name) {
		return nil, fmt.Errorf("log file %q: not a csvlog file name", name)
	}
	b, err := f.stream.read(ctx, name, offset, n)
	if err == nil || ctx.Err() != nil {
		return b, err
	}
	if f.down.CompareAndSwap(false, true) && f.failed != nil {
		f.failed(err)
	}
	return f.read(ctx, name, offset, min(n, telemetryChunk))
}

// pgLogSource reads the log over the collector's connection.
type pgLogSource struct{ c *pgx.Conn }

func (p pgLogSource) list(ctx context.Context) ([]logEntry, error) {
	rows, err := p.c.Query(ctx, `SELECT /* `+insightsMarker+` */ name, size, modification FROM pg_ls_logdir() WHERE name LIKE '%.csv' ORDER BY modification, name`)
	if err != nil {
		return nil, err
	}
	var files []logEntry
	for rows.Next() {
		var e logEntry
		if rows.Scan(&e.name, &e.size, &e.modified) == nil {
			files = append(files, e)
		}
	}
	rows.Close()
	return files, rows.Err()
}

func (p pgLogSource) started(ctx context.Context) (time.Time, error) {
	var t time.Time
	err := p.c.QueryRow(ctx, `SELECT /* `+insightsMarker+` */ pg_postmaster_start_time()`).Scan(&t)
	return t, err
}

func (p pgLogSource) read(ctx context.Context, name string, offset, n int64) ([]byte, error) {
	return readChunk(ctx, p.c, name, offset, n)
}

// logFileName is a name the collector may truncate (TelemetryArgs'
// log_filename, as csvlog).
var logFileName = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.csv$`)

// truncate empties the file in place, as the server's own user (the
// collector's role is the server's superuser, as CloudBurrow's Cloud SQL
// servers' is for their pg_hba.conf). The logging collector writes it
// with O_APPEND, so its next line lands at the new end.
func (p pgLogSource) truncate(ctx context.Context, name string) error {
	if !logFileName.MatchString(name) {
		return fmt.Errorf("log file %q: not a csvlog file name", name)
	}
	_, err := p.c.Exec(ctx, `COPY (SELECT 1 WHERE false) TO PROGRAM `+quotePGLiteral(": > '"+telemetryLogDir+"/"+name+"'"))
	return err
}

// logFreeProgram punches a file's first bytes out: fallocate(2) with
// FALLOC_FL_PUNCH_HOLE|FALLOC_FL_KEEP_SIZE, through the python3 the
// server image has for plpython3u (its busybox fallocate has no
// --punch-hole).
const logFreeProgram = `python3 -c 'import ctypes,os,sys
fd=os.open(sys.argv[1],os.O_WRONLY)
r=ctypes.CDLL(None,use_errno=True).fallocate(fd,3,ctypes.c_longlong(0),ctypes.c_longlong(int(sys.argv[2])))
sys.exit(0 if r==0 else 1)'`

func (p pgLogSource) free(ctx context.Context, name string, upTo int64) error {
	if !logFileName.MatchString(name) {
		return fmt.Errorf("log file %q: not a csvlog file name", name)
	}
	_, err := p.c.Exec(ctx, `COPY (SELECT 1 WHERE false) TO PROGRAM `+
		quotePGLiteral(logFreeProgram+" '"+telemetryLogDir+"/"+name+"' "+strconv.FormatInt(upTo, 10)))
	return err
}

// quotePGLiteral is s as a PostgreSQL string literal.
func quotePGLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// readLog reads what the server's log files gained since the last read.
func (s *Server) readLog(ctx context.Context, c *pgx.Conn, st *telemetryState) error {
	return s.readLogFrom(ctx, s.logSourceOf(c, st), st)
}

// logSourceOf is st's server's log over c, its bytes read by the Engine
// where it reads them (LogFileStreamer, #2810) but for fileReadRetry after
// such a read failed.
func (s *Server) logSourceOf(c *pgx.Conn, st *telemetryState) logSource {
	return s.withFiles(pgLogSource{c: c}, st)
}

// withFiles is src with its files' bodies read by the Engine where it
// reads them, but for fileReadRetry after such a read failed.
func (s *Server) withFiles(src logSource, st *telemetryState) logSource {
	files, ok := s.opts.Engine.(LogFileStreamer)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !ok || st.dataDir == "" || time.Since(st.fileReadFailed) < fileReadRetry {
		return src
	}
	if st.stream == nil || st.stream.server != st.instance.Server || st.stream.dir != newLogStream(files, st.instance.Server, st.dataDir).dir {
		st.stream.close()
		st.stream = newLogStream(files, st.instance.Server, st.dataDir)
	}
	name := st.instance.Name
	stream := st.stream
	fs := fileLogSource{logSource: src, stream: stream, down: new(atomic.Bool)}
	fs.failed = func(err error) {
		// Its reads ahead are dropped; the streams open again after
		// fileReadRetry.
		stream.close()
		st.mu.Lock()
		st.fileReadFailed = time.Now()
		st.mu.Unlock()
		if s.opts.Logf != nil {
			s.opts.Logf("AlloyDB: %s's server log: read over SQL for %s: its files cannot be read where they are: %v", name, fileReadRetry, err)
		}
	}
	return fs
}

// readLogFrom is readLog's pass over src (#2659 for its bounds):
//
//   - a record longer than telemetryMaxRecord (auto_explain's plan of a
//     statement of a 1 MB extension script, which carries the script as
//     its query text) is taken as its first telemetryMaxRecord bytes, and
//     the rest passed over: Cloud Logging is given its line truncated
//     (alloyDBLogWriter, logging.FitEntry), and no record, however long,
//     stops the read;
//   - every file is read in order, as the server wrote it, however far
//     behind: no line is passed over because a burst followed it, as
//     Cloud Logging loses none (#2810: the collector used to read on from
//     a file's last 32 MB once it was 256 MB behind, and so dropped an
//     auto_explain plan logged just before an extension script's flood).
//     A pass reads up to telemetryReadMax of each file in the time it
//     has, and a collector behind reads again at its next tick (collect);
//   - a pass reads a chunk of each file behind a round, newest file
//     first, so one far behind, however slow its reads, never keeps the
//     newer ones from being read; their lines are still shipped oldest
//     file first;
//   - the disk the csvlog files take is kept to telemetryLogDiskMax:
//     past it, the bytes read are freed (boundLogDisk), and only if the
//     unread bytes alone are over it are some passed over, announced by a
//     line of their own in postgres.log (logGapLine).
func (s *Server) readLogFrom(ctx context.Context, src logSource, st *telemetryState) error {
	files, err := src.list(ctx)
	if err != nil {
		return err
	}
	st.mu.Lock()
	primed := st.primed
	st.mu.Unlock()
	// A server started after this process was (a new instance's, or one
	// restarted since) is read from its start: its first statements, and
	// their pgAudit records (#2278), are not lost to the collector's
	// first tick. One this process found running is read from now on.
	var started time.Time
	if !primed {
		if t, err := src.started(ctx); err == nil && !t.Before(telemetryProcessStart) {
			started = t
		}
	}
	st.mu.Lock()
	st.primed = true
	// The server writes csvlog: its log is read from here on.
	st.logsRead = st.logsRead || len(files) > 0
	st.mu.Unlock()
	// The files with lines unread, set up for the pass oldest first.
	type passFile struct {
		f      logEntry
		lf     *logFile
		read   int64
		done   bool
		lines  []LogLine
		audits []AuditEntry
		// held is the bytes of the file's lines read and not shipped.
		held int64
	}
	var pass []*passFile
	began, passBytes := time.Now(), int64(0)
	// The files' bodies: through the source's faster reads where it has
	// them (LogFileStreamer, #2810), a chunk of its size each.
	// Where the pass's time goes, for its rate line.
	var readDur, parseDur, shipDur time.Duration
	readBody, chunk, readMax, via := src.read, telemetryChunk, telemetryReadMax, "over SQL"
	readAhead := func(string, int64, int64) {}
	if br, ok := src.(bodyReader); ok {
		readBody, chunk, readMax, via, readAhead = br.readBody, br.chunk(), br.readMax(), br.via(), br.readAhead
	}
	for _, f := range files {
		head, err := src.read(ctx, f.name, 0, 64)
		if err != nil {
			continue
		}
		st.mu.Lock()
		lf := st.files[f.name]
		if lf == nil {
			lf = &logFile{}
			if !primed && (started.IsZero() || f.modified.Before(started)) {
				// Lines written before the collector started are not read,
				// but for a server started since this process was.
				lf.offset = f.size
			}
			st.files[f.name] = lf
		}
		if f.size < lf.offset || len(lf.head) > 0 && !bytes.HasPrefix(head, lf.head) && !bytes.HasPrefix(lf.head, head) {
			// The file was overwritten (log_truncate_on_rotation) or
			// emptied (boundLogDisk): read it from its start, from its
			// first whole record.
			lf.restart(0)
			lf.freed = 0
		}
		lf.head = head
		st.mu.Unlock()
		pass = append(pass, &passFile{f: f, lf: lf})
	}
	// The lines read go to the sinks as soon as they may (#2810: a pass
	// that held a burst's lines until its end held hundreds of MB): those
	// of the oldest file not read to its end in this pass, and of the
	// files before it, at once; a newer file's once the older ones are
	// done, so they still go out as the server wrote them, file by file,
	// oldest first.
	// They are handed to the sinks by a goroutine of their own, in the
	// order given, while the pass parses the next chunk (#2810: parsing
	// and shipping, one after the other, took a burst's pass's time);
	// the pass waits for it before its end.
	s.telMu.Lock()
	sink, auditSink := s.logSink, s.auditSink
	s.telMu.Unlock()
	type shipBatch struct {
		lines  []LogLine
		audits []AuditEntry
	}
	shipQ := make(chan shipBatch, 2)
	shipped := make(chan time.Duration)
	go func() {
		var busy time.Duration
		for b := range shipQ {
			t := time.Now()
			if sink != nil && len(b.lines) > 0 {
				sink(b.lines)
			}
			if auditSink != nil {
				for _, a := range b.audits {
					auditSink(a)
				}
			}
			busy += time.Since(t)
		}
		shipped <- busy
	}()
	// held is the bytes of the lines read of files newer than the oldest
	// not done, which wait for it: past telemetryHeldMax, those files are
	// read no further in this pass (#2875: a burst over four files held
	// each newer one's gigabyte of lines, 9 GB, until the oldest was read).
	head, held := 0, int64(0)
	ship := func(all bool) {
		for head < len(pass) {
			p := pass[head]
			if len(p.lines) > 0 || len(p.audits) > 0 {
				shipQ <- shipBatch{lines: p.lines, audits: p.audits}
			}
			held -= p.held
			p.lines, p.audits, p.held = nil, nil, 0
			if !p.done && !all {
				return
			}
			head++
		}
	}
	// The reads go in rounds, a chunk of each file with lines unread a
	// round, newest file first: one far behind, however slow its reads
	// (a slow connection, a loaded host's parse), never keeps the newer
	// ones, which hold the latest lines, from being read, and the pass's
	// time is shared among the files behind. Each file's offset is its
	// own, so the order of the reads moves none.
	for more := true; more; {
		more = false
		for i := len(pass) - 1; i >= 0; i-- {
			p := pass[i]
			if p.done {
				continue
			}
			if d, ok := ctx.Deadline(); ok && time.Until(d) < time.Second {
				more = false
				break // the rest next pass
			}
			if i > head && held >= telemetryHeldMax {
				continue // read once the older files are shipped
			}
			st.mu.Lock()
			offset := p.lf.offset
			st.mu.Unlock()
			if offset >= p.f.size || p.read >= readMax {
				p.done = true
				ship(false)
				continue
			}
			n := min(chunk, p.f.size-offset, readMax-p.read)
			t0 := time.Now()
			b, err := readBody(ctx, p.f.name, offset, n)
			if err == nil && len(b) > 0 {
				// The file's next chunks, read while this one is parsed
				// and shipped, and on after the pass; a scan that keeps
				// some bytes back (a resync) moves the offset elsewhere,
				// and they are dropped.
				readAhead(p.f.name, offset+int64(len(b)), p.f.size)
			}
			t1 := time.Now()
			readDur += t1.Sub(t0)
			if err != nil || len(b) == 0 {
				p.done = true
				ship(false)
				continue
			}
			st.mu.Lock()
			recs, used := p.lf.scan(b)
			p.lf.offset += int64(used)
			for _, rec := range recs {
				if l, ok := st.observeRecord(rec, s.opts.AdminUser); ok {
					p.lines = append(p.lines, l)
				}
			}
			p.audits = append(p.audits, st.audits...)
			st.audits = nil
			st.mu.Unlock()
			parseDur += time.Since(t1)
			p.read += int64(len(b))
			p.held += int64(len(b))
			held += int64(len(b))
			passBytes += int64(len(b))
			if used == 0 {
				p.done = true // a resync's few bytes: more next pass
			} else {
				more = true
			}
			ship(false)
		}
		// A round that read nothing but files held back still has the
		// oldest one to read (it became the oldest not done this round).
		if !more && head < len(pass) && !pass[head].done {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) >= time.Second {
				more = true
			}
		}
	}
	ship(true)
	close(shipQ)
	shipDur = <-shipped
	// The files still behind are read on until the next pass, newest
	// first, as the pass's rounds go (#2810: the node read nothing between
	// passes).
	for i := len(pass) - 1; i >= 0; i-- {
		st.mu.Lock()
		offset := pass[i].lf.offset
		st.mu.Unlock()
		if offset < pass[i].f.size {
			readAhead(pass[i].f.name, offset, pass[i].f.size)
		}
	}
	// Its own few seconds: the reads may have taken the pass's.
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	s.boundLogDisk(bctx, src, st, files)
	cancel()
	// The audit backlog: what the server wrote that is not read yet.
	backlog := int64(0)
	st.mu.Lock()
	for _, f := range files {
		if lf := st.files[f.name]; lf != nil && f.size > lf.offset {
			backlog += f.size - lf.offset
		}
	}
	st.auditBacklog = backlog
	wasBehind := st.behind
	// A pass that read a stream chunk or more is in a burst, which writes
	// on: the next tick reads again, not logReadEvery ticks on (#2810: a
	// pass that caught up with its listing left the collector idle for
	// seconds while the burst wrote hundreds of MB, and the reads ahead,
	// bounded, stopped).
	st.behind = backlog > 0 || passBytes >= telemetryFileChunk
	// Forget the files the server removed.
	for name := range st.files {
		found := false
		for _, f := range files {
			found = found || f.name == name
		}
		if !found {
			delete(st.files, name)
		}
	}
	st.mu.Unlock()
	// A pass behind, or that caught up, or that read a stream chunk or more (a
	// burst the reads ahead keep up with), says how fast it read (#2810),
	// in CloudBurrow's own log, so a run's diagnostics show whether the
	// collector keeps up with a burst.
	if read := passBytes; (backlog > 0 || wasBehind || read >= telemetryFileChunk) && read > 0 && s.opts.Logf != nil {
		d := time.Since(began)
		s.opts.Logf("AlloyDB: %s's server log: read %d bytes %s in %s (%.1f MB/s; reads %s, parsing %s, shipping %s), %d bytes behind",
			st.instance.Name, read, via, d.Round(time.Millisecond), float64(read)/1e6/max(d.Seconds(), 1e-3),
			readDur.Round(time.Millisecond), parseDur.Round(time.Millisecond), shipDur.Round(time.Millisecond), backlog)
	}
	return nil
}

// boundLog is boundLogDisk on its own, between the log's reads: on the
// bytes read so far, once the collector has read the log.
func (s *Server) boundLog(ctx context.Context, src logSource, st *telemetryState) error {
	st.mu.Lock()
	primed := st.primed
	st.mu.Unlock()
	if !primed {
		return nil
	}
	files, err := src.list(ctx)
	if err != nil {
		return err
	}
	s.boundLogDisk(ctx, src, st, files)
	return nil
}

// boundLogDisk keeps the disk the csvlog files take to
// telemetryLogDiskMax: past it, each file's bytes the collector has read
// (or passed over) are freed, oldest file first, by punching them out
// (the file keeps its length and the server appends on, so no line yet
// unread is lost), or, where that is refused, a file read to its end is
// emptied; only if the unread parts alone are over the bound are they
// passed over, oldest first. UNVERIFIED: Google documents no disk bound
// or retention for an AlloyDB instance's own log files (its logs are read
// in Cloud Logging, alloydb.googleapis.com/postgres.log); AlloyDB Omni's
// log rotation page (docs.cloud.google.com/alloydb/omni/kubernetes/
// current/docs/configure-log-rotation, re-read 2026-12-07) rotates at
// 200 MB and keeps archives 7 days, gzipped. This bound is CloudBurrow's:
// a server's log takes no more than about telemetryLogDiskMax plus what
// it writes in a second or two (boundLog runs every second).
func (s *Server) boundLogDisk(ctx context.Context, src logSource, st *telemetryState, files []logEntry) {
	// The bytes passed over unread, each announced in postgres.log once
	// the pass is done (logGapLine, #2810).
	var gaps []LogLine
	defer func() {
		s.telMu.Lock()
		sink := s.logSink
		s.telMu.Unlock()
		for _, l := range gaps {
			if s.opts.Logf != nil {
				s.opts.Logf("AlloyDB: %s's server log: %s", st.instance.Name, l.Text)
			}
		}
		if sink != nil && len(gaps) > 0 {
			sink(gaps)
		}
	}()
	st.mu.Lock()
	total := int64(0)
	for _, f := range files {
		total += f.size
		if lf := st.files[f.name]; lf != nil {
			total -= min(lf.freed, f.size)
		}
	}
	st.mu.Unlock()
	for overUnread := false; total > telemetryLogDiskMax; overUnread = true {
		for _, f := range files {
			if total <= telemetryLogDiskMax {
				return
			}
			st.mu.Lock()
			lf := st.files[f.name]
			if lf == nil {
				st.mu.Unlock()
				continue
			}
			if to := max(f.size-2, 0); overUnread && lf.offset < to {
				// Every byte read is freed and the unread ones alone are
				// over the bound: pass over this file's, to its end (the
				// server may be inside a record there: read on from the
				// first whole one, its start found from the last one's
				// end, two bytes before, which are kept, so a file the
				// server no longer writes is not passed over again).
				st.logSkipped += to - lf.offset
				gaps = append(gaps, st.logGapLine(f.name, lf.offset, to))
				lf.restart(to)
			}
			upTo := lf.offset &^ (logBlock - 1)
			freed, read := lf.freed, lf.offset >= f.size
			st.mu.Unlock()
			if upTo <= freed {
				continue
			}
			err := src.free(ctx, f.name, upTo)
			emptied := false
			if err != nil && read {
				err, emptied = src.truncate(ctx, f.name), true
			}
			if err != nil {
				st.mu.Lock()
				warned := st.diskWarned
				st.diskWarned = true
				st.mu.Unlock()
				if !warned && s.opts.Logf != nil {
					s.opts.Logf("AlloyDB: %s's server log: %d bytes of csvlog, over %d, and %s's cannot be freed: %v",
						st.instance.Name, total, telemetryLogDiskMax, f.name, err)
				}
				return
			}
			st.mu.Lock()
			if emptied {
				total -= f.size - freed
				lf.restart(0)
				lf.freed = 0
			} else {
				total -= upTo - freed
				lf.freed = upTo
			}
			// The file's head is zeros, or gone: the next pass takes it as
			// it then is (readLogFrom's overwrite check).
			lf.head = nil
			st.logFreed += upTo - freed
			st.mu.Unlock()
		}
		if overUnread {
			return
		}
	}
}

// logGapLine is the line postgres.log is given for the bytes from to to
// of file name, passed over unread: a reader of the log sees that lines
// are missing there, and why, rather than a silent gap (#2810).
// UNVERIFIED (re-read 2026-12-13): its text and severity; Google
// documents no AlloyDB or Cloud SQL notice for a server log's lines not
// ingested (docs.cloud.google.com/alloydb/docs/using-query-insights,
// docs.cloud.google.com/sql/docs/postgres/logging). The caller holds
// st.mu.
func (st *telemetryState) logGapLine(name string, from, to int64) LogLine {
	mi := st.instance
	now := time.Now().UTC()
	text := fmt.Sprintf("%s [0]: [0-1] db=,user= WARNING:  %d bytes of the server log were not read (%s, bytes %d to %d): its csvlog files held more than %d bytes not yet read, so these lines are missing from this log",
		now.Format("2006-01-02 15:04:05.000")+" UTC", to-from, name, from, to, telemetryLogDiskMax)
	return LogLine{Instance: mi.Name, Project: mi.Project, Location: mi.Location, Cluster: mi.Cluster, InstanceID: mi.Instance,
		At: now, Severity: "WARNING", Text: text, Fields: map[string]string{}}
}

// logBlock is the unit freed: a file system block.
const logBlock = 4096

// restart has lf read on from offset, at the first whole record there
// (offset 0: the file's start, or its first record after a line cut in
// two by an emptying).
func (lf *logFile) restart(offset int64) {
	lf.offset, lf.partial, lf.quoted, lf.skip, lf.resync = offset, nil, false, false, true
}

// recordStartRE is where a csvlog record starts: after the last one's
// query_id (an integer, the last column from PostgreSQL 14 on) and its
// newline, its log_time (log_timezone UTC, TelemetryArgs).
var recordStartRE = regexp.MustCompile(`[0-9]\n[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3} [A-Z]{1,6},`)

// fileStartRE is a record at a file's start.
var fileStartRE = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3} [A-Z]{1,6},`)

// recordStartLen bounds recordStartRE's match: a resync keeps that much
// of a buffer's end to look at again with the next bytes.
const recordStartLen = 40

// scan takes b, the file's bytes from lf.offset on, and returns the
// records they complete and how many of b's bytes were taken (all of
// them, but for a resync that has not found a record's start, which
// keeps the last few). A record's bytes are kept in lf.partial until its
// end, up to telemetryMaxRecord: a longer one is returned then, as its
// first telemetryMaxRecord bytes, its last field cut, and its rest passed
// over. The caller holds the state's lock.
func (lf *logFile) scan(b []byte) ([][]string, int) {
	i := 0
	if lf.resync {
		if lf.offset == 0 && fileStartRE.Match(b) {
			i = 0
		} else if loc := recordStartRE.FindIndex(b); loc != nil {
			i = loc[0] + 2
		} else {
			if len(b) <= recordStartLen {
				return nil, 0
			}
			return nil, len(b) - recordStartLen
		}
		lf.resync, lf.skip, lf.quoted, lf.partial = false, false, false, nil
	}
	var out [][]string
	start := i
	// The bytes between quotes and newlines are passed over with
	// IndexByte, not looked at one by one (#2810: the loop over every
	// byte was half a burst's parse): nextQ is b's next quote from i on
	// (len(b) for none), and nextNL its next newline before nextQ (nextQ
	// for none: a newline inside quotes is not looked for), each found
	// again once i is past it.
	nextQ, nextNL := -1, -1
	for i < len(b) {
		if !lf.skip && len(lf.partial)+i-start >= telemetryMaxRecord {
			head := append(lf.partial, b[start:i]...)
			if rec, ok := parseRecordHead(head, lf.quoted); ok {
				out = append(out, rec)
			}
			lf.partial, lf.skip = nil, true
		}
		if nextQ < i {
			nextQ = indexFrom(b, i, '"')
		}
		j := nextQ
		if !lf.quoted {
			if nextNL < i {
				nextNL = nextQ
				if k := bytes.IndexByte(b[i:nextQ], '\n'); k >= 0 {
					nextNL = i + k
				}
			}
			j = min(j, nextNL)
		}
		if c := start + telemetryMaxRecord - len(lf.partial); !lf.skip && c <= j {
			i = c // the record reaches the cap first
			continue
		}
		if i = j; i >= len(b) {
			break
		}
		switch b[i] {
		case '"':
			if lf.quoted && i+1 < len(b) && b[i+1] == '"' && (lf.skip || start+telemetryMaxRecord-len(lf.partial) > i+1) {
				i++ // a quote doubled inside quotes: still inside them
				break
			}
			lf.quoted = !lf.quoted
		case '\n': // outside quotes: j is a quote inside them
			if !lf.skip {
				whole := b[start : i+1]
				if len(lf.partial) > 0 {
					whole = append(lf.partial, whole...)
				}
				if rec, ok := parseRecord(whole); ok {
					out = append(out, rec)
				}
			}
			lf.partial, lf.skip, start = nil, false, i+1
		}
		i++
	}
	if !lf.skip && start < len(b) {
		lf.partial = append(lf.partial, b[start:]...)
	}
	return out, len(b)
}

// indexFrom is the index in b of the first c from i on, len(b) for none.
func indexFrom(b []byte, i int, c byte) int {
	if k := bytes.IndexByte(b[i:], c); k >= 0 {
		return i + k
	}
	return len(b)
}

// parseRecord is one whole csvlog record: the first record
// encoding/csv's Reader (LazyQuotes, any number of fields) reads from b.
// A record that ends in a newline and holds no carriage return (as
// PostgreSQL's csvlog does, but for a message with one in it) is parsed
// here, with two allocations, by the Reader's own steps (#2810: a Reader
// a record, with its 4 KB buffer and its copies, allocated about 11 KB a
// line and held a burst of short lines to about 130 MB/s); any other goes
// to the Reader.
func parseRecord(b []byte) ([]string, bool) {
	if len(b) == 0 || b[len(b)-1] != '\n' || bytes.IndexByte(b, '\r') >= 0 {
		r := csv.NewReader(bytes.NewReader(b))
		r.FieldsPerRecord = -1
		r.LazyQuotes = true
		rec, err := r.Read()
		if err == nil && len(b) > detachRecordMin {
			detachShort(rec)
		}
		return rec, err == nil
	}
	// Every line of b ends in a newline: the Reader skips the empty ones
	// before the record.
	pos := 0
	for pos < len(b) && b[pos] == '\n' {
		pos++
	}
	if pos == len(b) {
		return nil, false // io.EOF
	}
	// nextLine is the line from pos on, through its newline.
	nextLine := func() []byte {
		if pos >= len(b) {
			return nil
		}
		end := pos + bytes.IndexByte(b[pos:], '\n') + 1
		line := b[pos:end]
		pos = end
		return line
	}
	line := nextLine()
	var buf strings.Builder
	buf.Grow(len(b))
	var ends [csvColumns + 8]int
	idx := ends[:0]
field:
	for {
		if len(line) == 0 || line[0] != '"' {
			// A field not quoted: up to the comma, or the line's end.
			i := bytes.IndexByte(line, ',')
			f := line
			if i >= 0 {
				f = f[:i]
			} else if len(f) > 0 && f[len(f)-1] == '\n' {
				f = f[:len(f)-1]
			}
			buf.Write(f)
			idx = append(idx, buf.Len())
			if i < 0 {
				break field
			}
			line = line[i+1:]
			continue
		}
		// A quoted field.
		line = line[1:]
		for {
			if i := bytes.IndexByte(line, '"'); i >= 0 {
				buf.Write(line[:i])
				line = line[i+1:]
				switch {
				case len(line) > 0 && line[0] == '"':
					buf.WriteByte('"')
					line = line[1:]
				case len(line) > 0 && line[0] == ',':
					line = line[1:]
					idx = append(idx, buf.Len())
					continue field
				case len(line) == 0 || len(line) == 1 && line[0] == '\n':
					idx = append(idx, buf.Len())
					break field
				default:
					buf.WriteByte('"') // a bare quote (LazyQuotes)
				}
			} else if len(line) > 0 {
				// The field goes on on the next line.
				buf.Write(line)
				line = nextLine()
			} else {
				// b's end inside the quotes (LazyQuotes).
				idx = append(idx, buf.Len())
				break field
			}
		}
	}
	str := buf.String()
	rec := make([]string, len(idx))
	prev := 0
	for i, end := range idx {
		rec[i], prev = str[prev:end], end
	}
	if len(str) > detachRecordMin {
		detachShort(rec)
	}
	return rec, true
}

// A record longer than detachRecordMin has its fields shorter than
// detachFieldMax copied out of it (parseRecord).
const (
	detachRecordMin = 16 << 10
	detachFieldMax  = 1 << 10
)

// detachShort makes rec's short fields copies of their own (#2875): a
// record's fields are cuts of one string, and one kept (a Cloud Logging
// entry's labels, a latency key's database and user) kept the whole
// record, up to telemetryMaxRecord, alive.
func detachShort(rec []string) {
	for i, f := range rec {
		if len(f) < detachFieldMax {
			rec[i] = strings.Clone(f)
		}
	}
}

// parseRecordHead is a record's first part, its last field cut (quoted:
// inside its quotes), with the columns after it empty.
func parseRecordHead(head []byte, quoted bool) ([]string, bool) {
	b := append([]byte(nil), head...)
	if quoted {
		b = append(b, '"')
	}
	rec, ok := parseRecord(append(b, '\n'))
	if !ok || len(rec) <= csvMessage {
		return nil, false
	}
	for len(rec) < csvColumns {
		rec = append(rec, "")
	}
	return rec, true
}

// readChunk is n bytes of the log file name from offset on, in the
// binary result format (#2810): the collector's connection uses the
// simple protocol, whose text result is a bytea's hex, twice its bytes
// to send over the server's tunnel and to decode.
func readChunk(ctx context.Context, c *pgx.Conn, name string, offset, n int64) ([]byte, error) {
	const (
		textOID, int8OID, boolOID = 25, 20, 16
		binary                    = 1
	)
	rr := c.PgConn().ExecParams(ctx, `SELECT /* `+insightsMarker+` */ pg_read_binary_file($1, $2, $3, true)`,
		[][]byte{[]byte(telemetryLogDir + "/" + name), strconv.AppendInt(nil, offset, 10), strconv.AppendInt(nil, n, 10), []byte("true")},
		[]uint32{textOID, int8OID, int8OID, boolOID}, nil, []int16{binary})
	var b []byte
	rows := 0
	for rr.NextRow() {
		if v := rr.Values(); len(v) == 1 && rows == 0 {
			// The row's bytes are the connection's buffer's until the
			// next read: copied.
			b = append(make([]byte, 0, len(v[0])), v[0]...)
		}
		rows++
	}
	if _, err := rr.Close(); err != nil {
		return nil, err
	}
	if rows != 1 {
		return nil, fmt.Errorf("pg_read_binary_file: %d rows", rows)
	}
	return b, nil
}

// splitCSVRecords splits buf into its complete csvlog records (a record
// ends at a newline outside quotes), and says how many bytes they took.
func splitCSVRecords(buf []byte) ([][]string, int) {
	var out [][]string
	start, quoted := 0, false
	for i, b := range buf {
		switch b {
		case '"':
			quoted = !quoted
		case '\n':
			if quoted {
				continue
			}
			if rec, ok := parseRecord(buf[start : i+1]); ok {
				out = append(out, rec)
			}
			start = i + 1
		}
	}
	return out, start
}

// The csvlog columns (PostgreSQL 14 to 17).
const (
	csvTime = iota
	csvUser
	csvDatabase
	csvPID
	csvFrom
	csvSession
	csvLine
	csvTag
	csvSessionStart
	csvVXID
	csvXID
	csvSeverity
	csvState
	csvMessage
	csvDetail
	csvHint
	csvInternalQuery
	csvInternalPos
	csvContext
	csvQuery
	csvQueryPos
	csvLocation
	csvApplication
	csvBackend
	csvLeader
	csvQueryID
	csvColumns
)

var csvNames = []string{"log_time", "user_name", "database_name", "process_id", "connection_from", "session_id", "session_line_num",
	"command_tag", "session_start_time", "virtual_transaction_id", "transaction_id", "error_severity", "sql_state_code", "message",
	"detail", "hint", "internal_query", "internal_query_pos", "context", "query", "query_pos", "location", "application_name",
	"backend_type", "leader_pid", "query_id"}

// parseDuration parses a duration line's message, as the pattern
//
//	(?s)^duration: ([0-9.]+) ms  (statement|execute [^:]*|bind [^:]*|parse [^:]*|plan|insights plan):\s?(.*)$
//
// would, returning its three groups: the milliseconds, the kind and the
// body. It is that pattern written out by hand (#2810): the regexp ran
// over every byte of the body, an auto_explain plan's whole extension
// script, and took 80% of the collector's time in a burst, holding it to
// about 45 MB/s on a fast machine.
func parseDuration(msg string) (ms, kind, body string, ok bool) {
	rest, found := strings.CutPrefix(msg, "duration: ")
	if !found {
		return "", "", "", false
	}
	n := 0
	for n < len(rest) && (rest[n] >= '0' && rest[n] <= '9' || rest[n] == '.') {
		n++
	}
	if n == 0 {
		return "", "", "", false
	}
	ms = rest[:n]
	if rest, found = strings.CutPrefix(rest[n:], " ms  "); !found {
		return "", "", "", false
	}
	switch {
	case strings.HasPrefix(rest, "statement:"):
		kind = "statement"
	case strings.HasPrefix(rest, "plan:"):
		kind = "plan"
	case strings.HasPrefix(rest, "insights plan:"):
		kind = "insights plan"
	case strings.HasPrefix(rest, "execute "), strings.HasPrefix(rest, "bind "), strings.HasPrefix(rest, "parse "):
		// The word, then anything up to the first colon.
		c := strings.IndexByte(rest, ':')
		if c < 0 {
			return "", "", "", false
		}
		kind = rest[:c]
	default:
		return "", "", "", false
	}
	rest = rest[len(kind)+1:]
	if rest != "" && strings.IndexByte(" \t\n\f\r", rest[0]) >= 0 {
		rest = rest[1:]
	}
	return ms, kind, rest, true
}

// severityOf is Cloud Logging's severity of a PostgreSQL message level.
// Google lists INFO, NOTICE, WARNING, ERROR and ALERT for postgres.log
// (docs.cloud.google.com/logging/docs/api/platform-logs, re-read 2026-11-25); UNVERIFIED:
// FATAL and PANIC are ALERT here, DEBUG levels DEBUG (still unanswered).
func severityOf(level string) string {
	switch {
	case strings.HasPrefix(level, "DEBUG"):
		return "DEBUG"
	case level == "LOG" || level == "INFO":
		return "INFO"
	case level == "NOTICE", level == "WARNING", level == "ERROR":
		return level
	case level == "FATAL" || level == "PANIC":
		return "ALERT"
	}
	return "DEFAULT"
}

// observeRecord takes one csvlog record: an execution's latency, a plan
// sample, and the line Cloud Logging is given (ok false for none: the
// management role's lines, and the duration and plan lines the server
// writes for the collector, which the instance's own
// log_min_duration_statement flag would not have it write). The caller
// holds st.mu.
func (st *telemetryState) observeRecord(rec []string, admin string) (LogLine, bool) {
	if len(rec) < csvQueryID {
		return LogLine{}, false
	}
	for len(rec) < csvColumns {
		rec = append(rec, "")
	}
	if admin != "" && rec[csvUser] == admin || rec[csvApplication] == insightsMarker {
		return LogLine{}, false
	}
	at, err := parseLogTime(rec[csvTime])
	if err != nil {
		at = time.Now()
	}
	at = at.UTC()
	if es, ok := parseAudit(rec); ok {
		// A pgAudit record goes to the audit sink, not postgres.log
		// (#2278), while alloydb.enable_pgaudit is on (off, the server
		// keeps pgaudit loaded, components.AlloyDBPgAuditSet, and its
		// records are dropped); CloudBurrow's own sessions (the server's
		// socket) are not audited, as AlloyDB's own are not. Nor are the
		// emulator's background workers (ScaNN index maintenance, the
		// columnar engine's scheduler, #2317), which run SQL with no
		// client connection, so no connection_from, user or database:
		// pgaudit records them, but they are not the customer's
		// statements (main CI 46831933133: TestAlloyDBPgAudit2278 read the
		// maintenance worker's probe as entries with no user or database).
		if rec[csvFrom] != "[local]" && rec[csvFrom] != "" && strings.EqualFold(st.instance.Flags["alloydb.enable_pgaudit"], "on") {
			mi := st.instance
			node := ""
			for i, srv := range mi.Servers {
				if srv == mi.Server && i < len(mi.NodeIDs) {
					node = mi.NodeIDs[i]
				}
			}
			for _, e := range es {
				e.Instance, e.Project, e.Location, e.Cluster, e.InstanceID, e.NodeID, e.At =
					mi.Name, mi.Project, mi.Location, mi.Cluster, mi.Instance, node, at
				st.audits = append(st.audits, e)
			}
			st.auditBytes += recordBytes(rec)
			st.auditEntries += int64(len(es))
		}
		return LogLine{}, false
	}
	queryID, _ := strconv.ParseInt(rec[csvQueryID], 10, 64)
	q := st.eff
	client := ""
	if q.GetRecordClientAddress() {
		client = clientHost(rec[csvFrom])
	}
	ship := true
	// A session on the server's own socket is CloudBurrow's (its set-up
	// runs psql in the server's pod; clients connect over TCP): its
	// executions are left out of Query insights, as AlloyDB's own are.
	// So are the emulator's background workers' (ScaNN index maintenance,
	// the columnar engine's scheduler, #2317), which run SQL with no
	// client connection (no connection_from): their plans are logged from
	// the server's start (TelemetryArgs, #3080), and they are not the
	// customer's queries (a local run read their SELECT as a per-query
	// series with no user or client_addr).
	own := rec[csvFrom] == "[local]" || rec[csvFrom] == ""
	if msText, durKind, body, isDur := parseDuration(rec[csvMessage]); isDur && rec[csvSeverity] == "LOG" {
		ms, _ := strconv.ParseFloat(msText, 64)
		kind, _, _ := strings.Cut(durKind, " ")
		session := rec[csvSession]
		if own {
			kind = "own"
		}
		if kind == "plan" && st.explain == insightsExplain {
			// The user's auto_explain (alloydb.enable_auto_explain or a
			// member's LOAD), logging by the instance's auto_explain.*
			// flags: postgres.log has its lines as the server writes them.
			kind = "user plan"
		}
		if kind == "insights" {
			kind = "plan"
		}
		switch kind {
		case "bind":
			st.pending[session] += ms
		case "statement", "execute":
			total := ms + st.pending[session]
			delete(st.pending, session)
			st.observeExecution(rec[csvDatabase], rec[csvUser], client, queryID, body, total*1000)
		case "plan":
			st.observePlanStats(rec[csvDatabase], rec[csvUser], client, queryID, body)
			st.observePlan(at, rec[csvDatabase], rec[csvUser], client, queryID, ms, body)
		}
		ship = kind == "user plan" || kind != "plan" && kind != "own" && userLogsDuration(st.instance.Flags, ms)
	}
	if !ship {
		return LogLine{}, false
	}
	return st.logLine(rec, at), true
}

// logTimeLayout is csvlog's log_time.
const logTimeLayout = "2006-01-02 15:04:05.000 MST"

// parseLogTime is time.Parse(logTimeLayout, s). The server's own form,
// in UTC (log_timezone, TelemetryArgs), is read here by hand (#2810:
// time.Parse was a seventh of a flood of short lines' parse); any other
// goes to time.Parse.
func parseLogTime(s string) (time.Time, error) {
	// "2006-01-02 15:04:05.000 UTC"
	if len(s) != 27 || s[4] != '-' || s[7] != '-' || s[10] != ' ' || s[13] != ':' || s[16] != ':' || s[19] != '.' || s[23:] != " UTC" {
		return time.Parse(logTimeLayout, s)
	}
	num := func(i, n int) int {
		v := 0
		for _, c := range []byte(s[i : i+n]) {
			if c < '0' || c > '9' {
				return -1
			}
			v = v*10 + int(c-'0')
		}
		return v
	}
	y, mo, d, h, mi, sec, ms := num(0, 4), num(5, 2), num(8, 2), num(11, 2), num(14, 2), num(17, 2), num(20, 3)
	if y < 0 || mo < 1 || mo > 12 || d < 1 || h < 0 || h > 23 || mi < 0 || mi > 59 || sec < 0 || sec > 59 || ms < 0 {
		return time.Parse(logTimeLayout, s)
	}
	t := time.Date(y, time.Month(mo), d, h, mi, sec, ms*int(time.Millisecond), time.UTC)
	if t.Day() != d {
		return time.Parse(logTimeLayout, s) // a day past the month's end
	}
	return t, nil
}

// userLogsDuration is whether the instance's log_min_duration_statement
// flag logs a statement of ms (-1, the default, logs none).
func userLogsDuration(flags map[string]string, ms float64) bool {
	v, ok := flags["log_min_duration_statement"]
	if !ok {
		return false
	}
	n, err := strconv.ParseFloat(v, 64)
	return err == nil && n >= 0 && ms >= n
}

// clientHost is a connection_from's host ("" for the socket).
func clientHost(from string) string {
	if from == "" || from == "[local]" {
		return ""
	}
	if i := strings.LastIndex(from, ":"); i > 0 {
		return strings.Trim(from[:i], "[]")
	}
	return from
}

func (st *telemetryState) logLine(rec []string, at time.Time) LogLine {
	mi := st.instance
	// "<time> [<pid>]: [<line>-1] db=<db>,user=<user> <severity>:  <message>",
	// then a line for each of the record's extra fields, written once
	// into a buffer of their size (#2810: Sprintf and a concatenation an
	// extra copied a burst's 100 KB lines three times).
	extras := [...][2]string{{"DETAIL", rec[csvDetail]}, {"HINT", rec[csvHint]}, {"CONTEXT", rec[csvContext]}, {"STATEMENT", rec[csvQuery]}}
	n := 40 + len(rec[csvTime]) + len(rec[csvPID]) + len(rec[csvLine]) + len(rec[csvDatabase]) + len(rec[csvUser]) +
		len(rec[csvSeverity]) + len(rec[csvMessage])
	for _, extra := range extras {
		n += 4 + len(extra[0]) + len(extra[1])
	}
	var b strings.Builder
	b.Grow(n)
	for _, part := range [...]string{rec[csvTime], " [", rec[csvPID], "]: [", rec[csvLine], "-1] db=", rec[csvDatabase], ",user=", rec[csvUser],
		" ", rec[csvSeverity], ":  ", rec[csvMessage]} {
		b.WriteString(part)
	}
	for _, extra := range extras {
		if extra[1] != "" {
			b.WriteString("\n")
			b.WriteString(extra[0])
			b.WriteString(":  ")
			b.WriteString(extra[1])
		}
	}
	text := b.String()
	fields := map[string]string{}
	for i, name := range csvNames {
		if i < len(rec) && rec[i] != "" {
			fields[name] = rec[i]
		}
	}
	return LogLine{Instance: mi.Name, Project: mi.Project, Location: mi.Location, Cluster: mi.Cluster, InstanceID: mi.Instance,
		At: at, Severity: severityOf(rec[csvSeverity]), Text: text, Fields: fields}
}

// observeExecution adds one execution's latency, in microseconds. The
// caller holds st.mu.
func (st *telemetryState) observeExecution(db, user, client string, queryID int64, statement string, us float64) {
	add := func(m map[latKey]*Histogram, k latKey) {
		h := m[k]
		if h == nil {
			if len(m) >= maxLatencyKeys {
				return
			}
			h = &Histogram{}
			m[k] = h
		}
		h.add(us)
	}
	call := func(e *ExecStat) {
		e.Calls++
		e.ExecUs += us
	}
	add(st.agg, latKey{db: db, user: user, client: client})
	st.exec(st.exA, latKey{db: db, user: user, client: client}, call)
	if queryID != 0 {
		add(st.perQ, latKey{db: db, user: user, client: client, query: queryID})
		st.exec(st.exQ, latKey{db: db, user: user, client: client, query: queryID}, call)
	}
	if h := st.tagOf(statement); h != "" {
		add(st.perT, latKey{db: db, user: user, client: client, tag: h})
		st.exec(st.exT, latKey{db: db, user: user, client: client, tag: h}, call)
	}
}

// tagOf is the hash of statement's tags, kept, when the instance records
// them ("" otherwise). The caller holds st.mu.
func (st *telemetryState) tagOf(statement string) string {
	if !st.eff.GetRecordApplicationTags() {
		return ""
	}
	t, ok := ParseTags(statement)
	if !ok {
		return ""
	}
	h := t.Hash()
	st.tags[h] = t
	return h
}

// exec applies f to m's figures of k, made when m has room. The caller
// holds st.mu.
func (st *telemetryState) exec(m map[latKey]*ExecStat, k latKey, f func(*ExecStat)) {
	e := m[k]
	if e == nil {
		if len(m) >= maxLatencyKeys {
			return
		}
		e = &ExecStat{Database: k.db, User: k.user, Client: k.client, QueryID: k.query, TagHash: k.tag}
		m[k] = e
	}
	f(e)
}

// planDoc is auto_explain's JSON (EXPLAIN (ANALYZE, BUFFERS, FORMAT
// JSON)), as much of it as an execution's figures need.
type planDoc struct {
	Text string   `json:"Query Text"`
	Plan planNode `json:"Plan"`
}

// planNode is one plan node: a top node's buffers and IO time are its
// whole tree's (EXPLAIN counts a node's children in its own).
type planNode struct {
	NodeType    string   `json:"Node Type"`
	Relation    string   `json:"Parent Relationship"`
	ActualRows  *float64 `json:"Actual Rows"`
	ActualLoops *float64 `json:"Actual Loops"`
	SharedHit   int64    `json:"Shared Hit Blocks"`
	SharedRead  int64    `json:"Shared Read Blocks"`
	// PostgreSQL 14 to 16's IO time (shared and local blocks), and 17's.
	IORead        float64 `json:"I/O Read Time"`
	IOWrite       float64 `json:"I/O Write Time"`
	SharedIORead  float64 `json:"Shared I/O Read Time"`
	SharedIOWrite float64 `json:"Shared I/O Write Time"`
	LocalIORead   float64 `json:"Local I/O Read Time"`
	LocalIOWrite  float64 `json:"Local I/O Write Time"`
	// A ModifyTable's: INSERT ... ON CONFLICT's and MERGE's tuples.
	Resolution  string     `json:"Conflict Resolution"`
	Inserted    *float64   `json:"Tuples Inserted"`
	Conflicting float64    `json:"Conflicting Tuples"`
	Updated     float64    `json:"Tuples Updated"`
	Deleted     float64    `json:"Tuples Deleted"`
	Plans       []planNode `json:"Plans"`
}

// rows are the node's rows over all its loops.
func (n planNode) rows() float64 {
	if n.ActualRows == nil {
		return 0
	}
	loops := 1.0
	if n.ActualLoops != nil && *n.ActualLoops > 0 {
		loops = *n.ActualLoops
	}
	return *n.ActualRows * loops
}

// statementRows are the rows an execution retrieved or affected, as
// pg_stat_statements counts them: the top node's rows, or, for an INSERT,
// UPDATE, DELETE or MERGE without RETURNING (a ModifyTable returning
// none), the rows it wrote: ON CONFLICT's and MERGE's tuples as EXPLAIN
// counts them, else the rows its subplan fed it.
func (n planNode) statementRows() int64 {
	r := n.rows()
	if n.NodeType == "ModifyTable" && r == 0 {
		switch {
		case n.Inserted != nil:
			r = *n.Inserted + n.Updated + n.Deleted
			if n.Resolution == "UPDATE" {
				r += n.Conflicting
			}
		default:
			for _, c := range n.Plans {
				if c.Relation == "Outer" || c.Relation == "Member" {
					r = c.rows()
					break
				}
			}
		}
	}
	return int64(math.Round(r))
}

// observePlanStats adds one execution's plan figures: rows, shared blocks
// and IO time. The caller holds st.mu.
func (st *telemetryState) observePlanStats(db, user, client string, queryID int64, body string) {
	var doc planDoc
	if json.Unmarshal([]byte(body), &doc) != nil {
		return
	}
	n := doc.Plan
	read := (n.IORead + n.SharedIORead + n.LocalIORead) * 1000
	write := (n.IOWrite + n.SharedIOWrite + n.LocalIOWrite) * 1000
	rows := n.statementRows()
	f := func(e *ExecStat) {
		e.Rows += rows
		e.SharedHit += n.SharedHit
		e.SharedRead += n.SharedRead
		e.IOReadUs += read
		e.IOWriteUs += write
	}
	st.exec(st.exA, latKey{db: db, user: user, client: client}, f)
	if queryID != 0 {
		st.exec(st.exQ, latKey{db: db, user: user, client: client, query: queryID}, f)
	}
	if h := st.tagOf(doc.Text); h != "" {
		st.exec(st.exT, latKey{db: db, user: user, client: client, tag: h}, f)
	}
}

// observePlan keeps a sampled plan, no more than query_plans_per_minute a
// minute. The caller holds st.mu.
func (st *telemetryState) observePlan(at time.Time, db, user, client string, queryID int64, ms float64, body string) {
	limit := planLimit(st.eff)
	if limit == 0 {
		return
	}
	minute := at.Truncate(time.Minute)
	if !minute.Equal(st.planMin) {
		st.planMin, st.planCount = minute, 0
	}
	if st.planCount >= limit {
		return
	}
	var plan json.RawMessage
	if json.Unmarshal([]byte(body), &plan) != nil {
		return
	}
	st.planCount++
	st.plans = append(st.plans, PlanSample{At: at, Database: db, User: user, Client: client, QueryID: queryID, DurationMs: ms, Plan: plan})
	if len(st.plans) > maxPlanSamples {
		st.plans = st.plans[len(st.plans)-maxPlanSamples:]
	}
}

// planLimit is the instance's query_plans_per_minute (5 by default).
func planLimit(q *alloydbpb.Instance_QueryInsightsInstanceConfig) int {
	if q == nil || q.QueryPlansPerMinute == nil {
		return 5
	}
	return int(q.GetQueryPlansPerMinute())
}

// explainLibrary is the library the server's plans come from:
// insightsExplain where the server has it loaded (the extensions image,
// TelemetryArgs), else auto_explain; an error when the server does not
// say.
func explainLibrary(ctx context.Context, c *pgx.Conn) (string, error) {
	var n int
	if err := c.QueryRow(ctx, "SELECT count(*) FROM pg_settings WHERE name = $1", insightsExplain+".sample_rate").Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return insightsExplain, nil
	}
	return "auto_explain", nil
}

// staleExplainSettings are the settings an older CloudBurrow's tunePlans
// left in a server's postgresql.auto.conf when Query insights' plans came
// from auto_explain itself: the user's auto_explain would log by them.
var staleExplainSettings = []string{"auto_explain.log_min_duration", "auto_explain.sample_rate"}

// tunePlans has the server's explain library (explainLibrary) log every
// top-level execution's plan (sample_rate 1, #2261): each execution's
// rows, shared blocks and IO time are in its plan, and the Query plan
// samples are the first query_plans_per_minute of them a minute
// (observePlan). The setting is kept in the server's postgresql.auto.conf,
// on its volume; a new server is a new telemetryState, which sets it
// again (with insightsExplain, the server's command line has had the same
// settings from its start, TelemetryArgs, and overrides the file's: a
// server started by an older CloudBurrow is the one this sets them for).
// With insightsExplain, the auto_explain settings an older
// CloudBurrow kept there are reset, so the user's auto_explain logs by
// the instance's flags alone (#2311 round 5).
func (s *Server) tunePlans(ctx context.Context, c *pgx.Conn, st *telemetryState) {
	st.mu.Lock()
	set := st.rate == 1
	explain := st.explain
	st.mu.Unlock()
	if set {
		return
	}
	var err error
	if explain == "" {
		if explain, err = explainLibrary(ctx, c); err != nil {
			return
		}
	}
	_, err = c.Exec(ctx, "ALTER SYSTEM SET "+explain+".log_min_duration = 0")
	if err == nil {
		_, err = c.Exec(ctx, "ALTER SYSTEM SET "+explain+".sample_rate = 1")
	}
	if err == nil && explain == insightsExplain {
		// Best effort: Query insights' own settings do not wait on it.
		var stale []string
		rows, rerr := c.Query(ctx, "SELECT DISTINCT name FROM pg_file_settings WHERE name = ANY($1) AND sourcefile LIKE '%/postgresql.auto.conf'", staleExplainSettings)
		if rerr == nil {
			stale, rerr = pgx.CollectRows(rows, pgx.RowTo[string])
		}
		for _, name := range stale {
			if rerr == nil {
				_, rerr = c.Exec(ctx, "ALTER SYSTEM RESET "+name)
			}
		}
		if rerr != nil {
			s.logf("AlloyDB: resetting %s's old auto_explain settings: %v", st.instance.Name, rerr)
		}
	}
	if err == nil {
		_, err = c.Exec(ctx, "SELECT /* "+insightsMarker+" */ pg_reload_conf()")
	}
	if err != nil {
		s.logf("AlloyDB: logging the executions' plans of %s: %v", st.instance.Name, err)
		return
	}
	st.mu.Lock()
	st.rate = 1
	st.explain = explain
	st.mu.Unlock()
}

// readQueryTexts keeps the normalized queries' texts by query_id: of
// only ids when given.
func (s *Server) readQueryTexts(ctx context.Context, c *pgx.Conn, st *telemetryState, ids ...int64) {
	q, args := `SELECT /* `+insightsMarker+` */ queryid, query FROM pg_stat_statements WHERE queryid IS NOT NULL`, []any{}
	if len(ids) > 0 {
		q, args = q+` AND queryid = ANY($1)`, []any{ids}
	}
	rows, err := c.Query(ctx, q, args...)
	if err != nil {
		return
	}
	defer rows.Close()
	m := map[int64]string{}
	for rows.Next() {
		var id int64
		var q string
		if rows.Scan(&id, &q) == nil && !strings.Contains(q, insightsMarker) {
			m[id] = q
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, q := range m {
		if _, ok := st.queries[id]; ok || len(st.queries) < maxLatencyKeys {
			st.queries[id] = q
		}
	}
}

// ---- reads ----

// telemetryKey is the collector's key of instance name's server: the
// instance's name for node 0's, and the server after it for the other
// nodes of a read pool.
func telemetryKey(name, server string) string {
	if server == serverName(name) {
		return name
	}
	return name + "\x00" + server
}

func (s *Server) telemetryOf(name string) *telemetryState {
	s.telMu.Lock()
	defer s.telMu.Unlock()
	return s.tel[name]
}

// TelemetryOf is instance name's readings so far: its node 0's.
func (s *Server) TelemetryOf(name string) Telemetry { return s.NodeTelemetry(name, 0) }

// NodeTelemetry is the readings of node's server of instance name.
func (s *Server) NodeTelemetry(name string, node int) Telemetry {
	st := s.telemetryOf(telemetryKey(name, nodeServer(name, node)))
	if st == nil {
		return Telemetry{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	out := Telemetry{Reading: true, LogsRead: st.logsRead, TagValues: map[string]Tags{}, Queries: map[int64]string{},
		QueryStringLength: int(st.instance.Insights.GetQueryStringLength()), Advanced: st.instance.advanced()}
	if out.QueryStringLength == 0 {
		out.QueryStringLength = 1024
	}
	conv := func(m map[latKey]*Histogram) []LatencyStat {
		var o []LatencyStat
		for k, h := range m {
			o = append(o, LatencyStat{Database: k.db, User: k.user, Client: k.client, QueryID: k.query, TagHash: k.tag, Hist: h.clone()})
		}
		sort.Slice(o, func(i, j int) bool {
			a, b := o[i], o[j]
			return fmt.Sprint(a.Database, a.User, a.Client, a.QueryID, a.TagHash) < fmt.Sprint(b.Database, b.User, b.Client, b.QueryID, b.TagHash)
		})
		return o
	}
	out.Aggregate, out.PerQuery, out.PerTag = conv(st.agg), conv(st.perQ), conv(st.perT)
	out.Executions = st.logsRead
	if !st.shownAt.IsZero() {
		// A log read in progress: the figures before it (readLogNamed).
		out.AggregateExec, out.PerQueryExec, out.PerTagExec = st.shown[0], st.shown[1], st.shown[2]
	} else {
		out.AggregateExec, out.PerQueryExec, out.PerTagExec = execStats(st.exA), execStats(st.exQ), execStats(st.exT)
	}
	for k, us := range st.locks {
		out.Locks = append(out.Locks, LockStat{Database: k.db, User: k.user, Client: k.client, LockType: k.lock, QueryID: k.query, TagHash: k.tag, Us: us})
	}
	for _, w := range st.waits {
		out.Waits = append(out.Waits, *w)
	}
	sort.Slice(out.Waits, func(i, j int) bool {
		return out.Waits[i].Type+"/"+out.Waits[i].Name < out.Waits[j].Type+"/"+out.Waits[j].Name
	})
	for k, v := range st.tags {
		out.TagValues[k] = v
	}
	for k, v := range st.queries {
		out.Queries[k] = v
	}
	out.AuditBytes, out.AuditEntries, out.AuditBacklog = st.auditBytes, st.auditEntries, st.auditBacklog
	out.Load = st.loadSamples()
	out.LoadHours = st.loadHourSamples()
	return out
}

// QueryPlans are instance name's sampled plans of query queryID (every
// query's when 0), newest first.
func (s *Server) QueryPlans(name string, queryID int64) []PlanSample {
	// Every node's: a read pool's queries run on each of its nodes.
	var out []PlanSample
	for _, srv := range s.NodeServers(name) {
		st := s.telemetryOf(telemetryKey(name, srv))
		if st == nil {
			continue
		}
		st.mu.Lock()
		for i := len(st.plans) - 1; i >= 0; i-- {
			if p := st.plans[i]; queryID == 0 || p.QueryID == queryID {
				out = append(out, p)
			}
		}
		st.mu.Unlock()
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// QueryHash is a query_id as the perquery metrics' query_hash label.
func QueryHash(queryID int64) string { return strconv.FormatUint(uint64(queryID), 10) }
