package alloydb

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/service/logging"
)

// memLog is a server's log directory in memory, written by the test as
// the server would and read by readLogFrom.
type memLog struct {
	mu       sync.Mutex
	files    map[string][]byte
	modified map[string]time.Time
	punched  map[string]int64 // bytes punched out of each file's start
	delay    time.Duration    // each read's, as a slow connection's
	// slow, when set, is called before each read, as a loaded runner's
	// slow read or parse of one file (CI 49056471495).
	slow      func(ctx context.Context, name string, offset int64)
	truncated int
	freed     int64
}

func newMemLog() *memLog {
	return &memLog{files: map[string][]byte{}, modified: map[string]time.Time{}, punched: map[string]int64{}}
}

func (m *memLog) write(name string, at time.Time, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name] = append(m.files[name], b...)
	m.modified[name] = at
}

// rotate starts name over, as log_truncate_on_rotation does.
func (m *memLog) rotate(name string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name], m.punched[name] = nil, 0
	m.modified[name] = at
}

func (m *memLog) total() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := int64(0)
	for name, b := range m.files {
		n += int64(len(b)) - m.punched[name]
	}
	return n
}

func (m *memLog) list(context.Context) ([]logEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []logEntry
	for name, b := range m.files {
		out = append(out, logEntry{name: name, size: int64(len(b)), modified: m.modified[name]})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].modified.Equal(out[j].modified) {
			return out[i].modified.Before(out[j].modified)
		}
		return out[i].name < out[j].name
	})
	return out, nil
}

func (m *memLog) started(context.Context) (time.Time, error) { return time.Time{}, nil }

func (m *memLog) read(ctx context.Context, name string, offset, n int64) ([]byte, error) {
	time.Sleep(m.delay)
	if m.slow != nil {
		m.slow(ctx, name, offset)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.files[name]
	if offset >= int64(len(b)) {
		return nil, nil
	}
	end := min(offset+n, int64(len(b)))
	return append([]byte(nil), b[offset:end]...), nil
}

func (m *memLog) truncate(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err // as pgx's Exec on a context already done
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name], m.punched[name] = nil, 0
	m.truncated++
	return nil
}

// free punches name's first upTo bytes out: they read as zeros.
func (m *memLog) free(ctx context.Context, name string, upTo int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.files[name]
	upTo = min(upTo, int64(len(b)))
	if upTo <= m.punched[name] {
		return nil
	}
	clear(b[m.punched[name]:upTo])
	m.freed += upTo - m.punched[name]
	m.punched[name] = upTo
	return nil
}

// csvRecord is one csvlog record as PostgreSQL 16 writes it.
func csvRecord(at time.Time, pid int, line int, message string) []byte {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	rec := make([]string, csvColumns)
	rec[csvTime] = at.UTC().Format("2006-01-02 15:04:05.000") + " UTC"
	rec[csvUser], rec[csvDatabase], rec[csvPID] = "app", "shop", fmt.Sprint(pid)
	rec[csvFrom], rec[csvSession], rec[csvLine] = "10.0.0.7:51234", fmt.Sprintf("6750a1b2.%x", pid), fmt.Sprint(line)
	rec[csvTag], rec[csvSeverity], rec[csvState], rec[csvMessage] = "CREATE EXTENSION", "LOG", "00000", message
	rec[csvApplication], rec[csvBackend], rec[csvQueryID] = "psql", "client backend", "0"
	_ = w.Write(rec)
	w.Flush()
	return b.Bytes()
}

// autoExplainPlan is the user's auto_explain line for one INSERT of an
// extension script of about size bytes: the script is the query text,
// with its quotes and newlines (as postgis_tiger_geocoder's, #2659).
func autoExplainPlan(size int) string {
	stmt := "INSERT INTO tiger.pagc_lex (seq, word, stdword, token) VALUES (1, 'A \"B\"', 'A', 1);\n"
	script := strings.Repeat(stmt, size/len(stmt)+1)
	return fmt.Sprintf("duration: 0.050 ms  plan:\n{\n  \"Query Text\": %q,\n  \"Plan\": {\"Node Type\": \"ModifyTable\"}\n}", script)
}

// scaleLogBounds scales readLogFrom's bounds down for a test.
func scaleLogBounds(t *testing.T, readMax, chunk int64, record int, disk int64) {
	r, c, rec, d := telemetryReadMax, telemetryChunk, telemetryMaxRecord, telemetryLogDiskMax
	telemetryReadMax, telemetryChunk, telemetryMaxRecord, telemetryLogDiskMax = readMax, chunk, record, disk
	t.Cleanup(func() {
		telemetryReadMax, telemetryChunk, telemetryMaxRecord, telemetryLogDiskMax = r, c, rec, d
	})
}

func burstServer(t *testing.T) (*Server, *telemetryState, *[]LogLine) {
	t.Helper()
	s, err := NewServer("", "", Options{Engine: &fakeEngine{running: map[string]ServerSpec{}}})
	if err != nil {
		t.Fatal(err)
	}
	var shipped []LogLine
	s.SetLogSink(func(ls []LogLine) { shipped = append(shipped, ls...) })
	st := testState(defaultInsights())
	st.explain = insightsExplain
	st.primed = true // files first seen are read from their start
	return s, st, &shipped
}

// TestTelemetryLogRecords2659: within the bounds, every record is read
// once and shipped once, however long: records cut across reads, ones
// over Cloud Logging's 256 KiB entry (shipped whole, for the writer to
// truncate), and ones over telemetryMaxRecord, even over a whole pass's
// read (shipped as their first part), which never stop the read. Every
// line, through logging.FitEntry, is an entry Cloud Logging accepts.
func TestTelemetryLogRecords2659(t *testing.T) {
	// Whether or not the disk bound frees the bytes read as it goes: no
	// line unread is lost to it.
	for _, disk := range []int64{256 << 20, 10 << 20} {
		t.Run(fmt.Sprint(disk), func(t *testing.T) { testTelemetryLogRecords(t, disk) })
	}
}

func testTelemetryLogRecords(t *testing.T, disk int64) {
	scaleLogBounds(t, 4<<20, 256<<10, 1<<20, disk)
	s, st, shipped := burstServer(t)
	log := newMemLog()
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	sizes := []int{200, 300 << 10, 900 << 10, 3 << 20, 6 << 20, 40, 2 << 20, 100}
	var want []string
	for i, n := range sizes {
		msg := autoExplainPlan(n)
		if n < 1000 {
			msg = fmt.Sprintf("connection authorized: user=app database=shop (%d)", i)
		}
		want = append(want, msg)
		log.write("postgresql-00.csv", at, csvRecord(at.Add(time.Duration(i)*time.Millisecond), 100+i, i+1, msg))
	}
	for pass := 0; pass < 20; pass++ {
		if err := s.readLogFrom(context.Background(), log, st); err != nil {
			t.Fatal(err)
		}
		if pass == 2 {
			// More lines once some were read (and, with the small bound,
			// freed): read after the freed bytes, not from the file's
			// start again.
			for i := 0; i < 3; i++ {
				msg := fmt.Sprintf("later line %d", i)
				want = append(want, msg)
				log.write("postgresql-00.csv", at, csvRecord(at.Add(time.Second), 100+len(want)-1, len(want), msg))
			}
		}
	}
	if disk < 12<<20 && log.freed == 0 {
		t.Errorf("nothing was freed under a %d-byte bound", disk)
	}
	if len(*shipped) != len(want) {
		t.Fatalf("shipped %d lines, want %d", len(*shipped), len(want))
	}
	for i, l := range *shipped {
		w := want[i]
		if len(w) < telemetryMaxRecord-1000 && !strings.HasSuffix(l.Text, w) {
			t.Errorf("line %d (%d bytes) not shipped whole", i, len(w))
		}
		if len(w) >= telemetryMaxRecord {
			if !strings.Contains(l.Text, w[:1000]) || len(l.Text) > telemetryMaxRecord+200 {
				t.Errorf("line %d (%d bytes): shipped %d bytes, want its first part", i, len(w), len(l.Text))
			}
		}
		if l.Fields["process_id"] != fmt.Sprint(100+i) {
			t.Errorf("line %d: process_id %q", i, l.Fields["process_id"])
		}
		e := &loggingpb.LogEntry{LogName: "projects/proj-1/logs/alloydb.googleapis.com%2Fpostgres.log",
			Payload: &loggingpb.LogEntry_TextPayload{TextPayload: l.Text}}
		cut := logging.FitEntry(e)
		if n := proto.Size(e); n > logging.MaxEntryBytes || cut != (len(l.Text) > logging.MaxEntryBytes-200) {
			t.Errorf("line %d (%d bytes): entry %d bytes after FitEntry (cut %v)", i, len(l.Text), n, cut)
		}
	}
}

// TestTelemetryLogBurst2659: a burst like #2659's (auto_explain's 1 MB
// plans of CREATE EXTENSION postgis_tiger_geocoder's INSERTs, far more
// than a pass reads) keeps the csvlog files within telemetryLogDiskMax;
// no record, however long, stops the read; the user's line written after
// the burst is shipped once; and the bytes the disk bound passes over
// unread are announced in postgres.log, a WARNING line each (#2810), never
// dropped silently.
func TestTelemetryLogBurst2659(t *testing.T) {
	const (
		readMax = 2 << 20
		disk    = 24 << 20
	)
	scaleLogBounds(t, readMax, 512<<10, 1<<20, disk)
	s, st, shipped := burstServer(t)
	log := newMemLog()
	start := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	plan := autoExplainPlan(1 << 20)
	huge := autoExplainPlan(5 * readMax) // longer than a whole pass reads
	const marker = "after the burst: user line 2659"
	shippedPass := -1
	line := 0
	for pass := 0; pass < 60; pass++ {
		at := start.Add(time.Duration(pass) * 5 * time.Second) // a pass every 5 s
		name := fmt.Sprintf("postgresql-%02d.csv", at.Minute())
		if at.Second() == 0 && pass > 0 {
			log.rotate(name, at)
		}
		switch {
		case pass < 15: // the burst: about 12 MB every 5 s
			for i := 0; i < 12; i++ {
				line++
				msg := plan
				if i == 5 && pass%4 == 0 {
					msg = huge
				}
				log.write(name, at, csvRecord(at.Add(time.Duration(i)*time.Millisecond), 4242, line, msg))
			}
		case pass == 15:
			line++
			log.write(name, at, csvRecord(at, 5151, line, marker))
		}
		if err := s.readLogFrom(context.Background(), log, st); err != nil {
			t.Fatal(err)
		}
		if total := log.total(); total > disk {
			t.Fatalf("pass %d: the csvlog files hold %d bytes, over the bound %d", pass, total, disk)
		}
		for _, l := range *shipped {
			if strings.Contains(l.Text, marker) && shippedPass < 0 {
				shippedPass = pass
			}
		}
	}
	if shippedPass < 0 {
		t.Fatalf("the line after the burst was never shipped (%d lines shipped)", len(*shipped))
	}
	n, gaps := 0, int64(0)
	for _, l := range *shipped {
		if strings.Contains(l.Text, marker) {
			n++
		}
		if m := regexp.MustCompile(`WARNING:  ([0-9]+) bytes of the server log were not read \(postgresql-[0-9]+\.csv, bytes [0-9]+ to [0-9]+\)`).FindStringSubmatch(l.Text); m != nil {
			if l.Severity != "WARNING" || l.InstanceID != st.instance.Instance {
				t.Errorf("gap line %q: severity %s, instance %q", l.Text, l.Severity, l.InstanceID)
			}
			b, _ := strconv.ParseInt(m[1], 10, 64)
			gaps += b
		}
	}
	if n != 1 {
		t.Errorf("the line after the burst was shipped %d times", n)
	}
	st.mu.Lock()
	skipped, freed := st.logSkipped, st.logFreed
	st.mu.Unlock()
	if skipped == 0 || freed == 0 || log.freed == 0 {
		t.Errorf("a burst over the disk bound should have been passed over in part (skipped %d bytes) and its read bytes freed (%d)", skipped, freed)
	}
	if gaps != skipped {
		t.Errorf("the gap lines announce %d bytes passed over, want every one of the %d", gaps, skipped)
	}
	// A file passed over to its end is not passed over again once the
	// server has moved on (the instance's run: "2 bytes ... were not read"
	// for the same file at every pass).
	seen := map[string]bool{}
	for _, l := range *shipped {
		if m := regexp.MustCompile(`not read \((postgresql-[0-9]+\.csv, bytes [0-9]+ to [0-9]+)\)`).FindStringSubmatch(l.Text); m != nil {
			if seen[m[1]] {
				t.Errorf("the same gap announced twice: %s", m[1])
			}
			seen[m[1]] = true
		}
	}
	for _, l := range *shipped {
		e := &loggingpb.LogEntry{Payload: &loggingpb.LogEntry_TextPayload{TextPayload: l.Text}}
		logging.FitEntry(e)
		if proto.Size(e) > logging.MaxEntryBytes {
			t.Fatalf("a line is still over Cloud Logging's entry limit")
		}
	}
}

// TestTelemetryLogKeepsTheLinesBeforeABurst2810: main run 49089741994's
// alloydb 8/22. A line written just before a burst far bigger than a pass
// reads (the auto_explain plan of the test's mark, then CREATE EXTENSION
// scripts' plans, 445 MB a minute) is shipped, and so is every line of
// the burst, in order and once: the collector reads on in order, however
// far behind, while the disk bound holds (it used to read on from a
// file's last 32 MB once 256 MB behind, and the mark's line was lost).
func TestTelemetryLogKeepsTheLinesBeforeABurst2810(t *testing.T) {
	scaleLogBounds(t, 2<<20, 512<<10, 1<<20, 1<<30)
	s, st, shipped := burstServer(t)
	log := newMemLog()
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	const mark = "duration: 0.031 ms  plan:\nQuery Text: SELECT /* ae2311-on-1 */ count(*) FROM generate_series(1, 3)"
	log.write("postgresql-26.csv", at, csvRecord(at, 77, 1, mark))
	plan := autoExplainPlan(900 << 10)
	const burst = 40 // 36 MB, 18 times a pass's read
	for i := 0; i < burst; i++ {
		log.write("postgresql-26.csv", at, csvRecord(at.Add(time.Duration(i+1)*time.Millisecond), 88, i+2, plan))
	}
	log.write("postgresql-26.csv", at, csvRecord(at.Add(time.Second), 77, burst+2, "after the burst"))
	for pass := 0; pass < 40; pass++ {
		if err := s.readLogFrom(context.Background(), log, st); err != nil {
			t.Fatal(err)
		}
	}
	if len(*shipped) != burst+2 {
		t.Fatalf("shipped %d lines, want %d", len(*shipped), burst+2)
	}
	if !strings.Contains((*shipped)[0].Text, "ae2311-on-1") || !strings.Contains((*shipped)[burst+1].Text, "after the burst") {
		t.Errorf("the mark's line or the line after the burst is not where it was written")
	}
	for i, l := range *shipped {
		if l.Fields["session_line_num"] != fmt.Sprint(i+1) {
			t.Fatalf("line %d shipped as the server's line %s: out of order, or one passed over", i+1, l.Fields["session_line_num"])
		}
	}
	st.mu.Lock()
	skipped, behind := st.logSkipped, st.behind
	st.mu.Unlock()
	if skipped != 0 || behind {
		t.Errorf("passed over %d bytes (behind %v), want none", skipped, behind)
	}
}

// TestTelemetryLogDiskBoundAfterASlowPass2659: the disk bound holds when
// the pass's reads took all its time (an instance's run of #2659's
// compat test: "cannot be emptied: timeout: context already done").
func TestTelemetryLogDiskBoundAfterASlowPass2659(t *testing.T) {
	scaleLogBounds(t, 1<<20, 256<<10, 512<<10, 4<<20)
	s, st, _ := burstServer(t)
	log := newMemLog()
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		log.write("postgresql-00.csv", at, csvRecord(at, 7, i+1, autoExplainPlan(1<<20)))
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := s.readLogFrom(ctx, log, st); err != nil {
		t.Fatal(err)
	}
	if total := log.total(); total > telemetryLogDiskMax {
		t.Fatalf("the csvlog files hold %d bytes after the pass, over the bound %d", total, telemetryLogDiskMax)
	}
}

// TestTelemetryLogNewerFileRead2659: an older file far behind, on a slow
// connection, does not take a pass's whole time: the newer file, which
// holds the line written after the burst, is read in the same pass.
func TestTelemetryLogNewerFileRead2659(t *testing.T) {
	scaleLogBounds(t, 64<<20, 256<<10, 1<<20, 1<<30)
	s, st, shipped := burstServer(t)
	log := newMemLog()
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 40; i++ {
		log.write("postgresql-00.csv", at, csvRecord(at, 7, i+1, autoExplainPlan(1<<20)))
	}
	const marker = "the line in the newer file"
	log.write("postgresql-01.csv", at.Add(time.Minute), csvRecord(at.Add(time.Minute), 8, 1, marker))
	log.delay = 50 * time.Millisecond // 256 KiB a read: the old file's 40 MB would take 8 s
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.readLogFrom(ctx, log, st); err != nil {
		t.Fatal(err)
	}
	for _, l := range *shipped {
		if strings.Contains(l.Text, marker) {
			return
		}
	}
	t.Fatalf("the newer file's line was not read in the pass (%d lines shipped)", len(*shipped))
}

// TestTelemetryLogNewerFileReadUnderLoad2659: one read of the older
// file far behind that takes nearly the whole pass (Landing 202's CI,
// run 49056471495: a runner under -race and load took 10.86 s for
// TestTelemetryLogNewerFileRead2659) still leaves the newer file, which
// holds the latest line, read in that pass; the older file's lines are
// all read in the passes after, each once.
func TestTelemetryLogNewerFileReadUnderLoad2659(t *testing.T) {
	scaleLogBounds(t, 64<<20, 256<<10, 2<<20, 1<<30)
	s, st, shipped := burstServer(t)
	log := newMemLog()
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	const old = 8
	for i := 0; i < old; i++ {
		log.write("postgresql-00.csv", at, csvRecord(at, 7, i+1, autoExplainPlan(1<<20)))
	}
	const marker = "the line in the newer file"
	log.write("postgresql-01.csv", at.Add(time.Minute), csvRecord(at.Add(time.Minute), 8, 1, marker))
	// The older file's first read past its head takes the pass's time
	// but half a second: whatever the runner's speed, no time is left
	// after it for another read.
	slowed := false
	log.slow = func(ctx context.Context, name string, offset int64) {
		if name != "postgresql-00.csv" || offset == 0 || slowed {
			return
		}
		slowed = true
		if d, ok := ctx.Deadline(); ok {
			time.Sleep(time.Until(d) - 500*time.Millisecond)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.readLogFrom(ctx, log, st); err != nil {
		t.Fatal(err)
	}
	count := func(sub string) int {
		n := 0
		for _, l := range *shipped {
			if strings.Contains(l.Text, sub) {
				n++
			}
		}
		return n
	}
	if count(marker) != 1 {
		t.Fatalf("the newer file's line was not read in the pass (%d lines shipped)", len(*shipped))
	}
	log.slow = nil
	for pass := 0; pass < 5; pass++ {
		if err := s.readLogFrom(context.Background(), log, st); err != nil {
			t.Fatal(err)
		}
	}
	if n, m := count(" [7]: "), count(marker); n != old || m != 1 {
		t.Fatalf("shipped %d of the older file's %d lines and the newer one's %d times, want each once", n, old, m)
	}
}

// TestTelemetryLogPassOrder2659: the files of a pass are read newest
// first, but their lines are shipped as the server wrote them: the older
// file's, then the newer one's.
func TestTelemetryLogPassOrder2659(t *testing.T) {
	scaleLogBounds(t, 64<<20, 256<<10, 2<<20, 1<<30)
	s, st, shipped := burstServer(t)
	log := newMemLog()
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var want []string
	for f := 0; f < 3; f++ {
		name := fmt.Sprintf("postgresql-%02d.csv", f)
		ft := at.Add(time.Duration(f) * time.Minute)
		for i := 0; i < 3; i++ {
			msg := fmt.Sprintf("connection authorized: user=app database=shop (%d.%d)", f, i)
			want = append(want, msg)
			log.write(name, ft, csvRecord(ft, 7, f*3+i+1, msg))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.readLogFrom(ctx, log, st); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range *shipped {
		got = append(got, l.Fields["message"])
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("shipped %q, want %q", got, want)
	}
}

// TestTelemetryLogBoundBetweenReads2659: the bound the collector keeps
// every second between its reads (boundLog), with the unread bytes alone
// over it, passes them over to the file's end, says so in postgres.log,
// and the next line the server writes is read whole, not lost to the
// resync.
func TestTelemetryLogBoundBetweenReads2659(t *testing.T) {
	scaleLogBounds(t, 1<<20, 256<<10, 512<<10, 4<<20)
	s, st, shipped := burstServer(t)
	log := newMemLog()
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	log.write("postgresql-00.csv", at, csvRecord(at, 7, 1, "first"))
	if err := s.readLogFrom(context.Background(), log, st); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		log.write("postgresql-00.csv", at, csvRecord(at, 7, i+2, autoExplainPlan(1<<20)))
	}
	if err := s.boundLog(context.Background(), log, st); err != nil {
		t.Fatal(err)
	}
	if total := log.total(); total > telemetryLogDiskMax {
		t.Fatalf("the csvlog files hold %d bytes after boundLog, over %d", total, telemetryLogDiskMax)
	}
	const marker = "the next line"
	log.write("postgresql-00.csv", at, csvRecord(at.Add(time.Second), 8, 1, marker))
	if err := s.readLogFrom(context.Background(), log, st); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range *shipped {
		got = append(got, l.Fields["message"])
	}
	// Between them, the line that says the bytes passed over were not
	// read (#2810).
	if len(got) != 3 || got[0] != "first" || got[2] != marker || !strings.Contains((*shipped)[1].Text, "bytes of the server log were not read") {
		t.Fatalf("shipped %q, want the first line, the gap's and the next one", got)
	}
}
