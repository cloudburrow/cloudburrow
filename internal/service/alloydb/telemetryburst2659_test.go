package alloydb

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"sort"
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
	mu        sync.Mutex
	files     map[string][]byte
	modified  map[string]time.Time
	truncated int
	reads     int64 // bytes read
}

func newMemLog() *memLog {
	return &memLog{files: map[string][]byte{}, modified: map[string]time.Time{}}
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
	m.files[name] = nil
	m.modified[name] = at
}

func (m *memLog) total() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := int64(0)
	for _, b := range m.files {
		n += int64(len(b))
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

func (m *memLog) read(_ context.Context, name string, offset, n int64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.files[name]
	if offset >= int64(len(b)) {
		return nil, nil
	}
	end := min(offset+n, int64(len(b)))
	m.reads += end - offset
	return append([]byte(nil), b[offset:end]...), nil
}

func (m *memLog) truncate(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err // as pgx's Exec on a context already done
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name] = nil
	m.truncated++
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
func scaleLogBounds(t *testing.T, readMax, chunk int64, record int, backlog, disk int64) {
	r, c, rec, b, d := telemetryReadMax, telemetryChunk, telemetryMaxRecord, telemetryMaxBacklog, telemetryLogDiskMax
	telemetryReadMax, telemetryChunk, telemetryMaxRecord, telemetryMaxBacklog, telemetryLogDiskMax = readMax, chunk, record, backlog, disk
	t.Cleanup(func() {
		telemetryReadMax, telemetryChunk, telemetryMaxRecord, telemetryMaxBacklog, telemetryLogDiskMax = r, c, rec, b, d
	})
}

func burstServer(t *testing.T) (*Server, *telemetryState, *[]LogLine) {
	t.Helper()
	s, err := NewServer("", "", Options{Engine: &fakeEngine{running: map[string]ServerSpec{}}})
	if err != nil {
		t.Fatal(err)
	}
	var shipped []LogLine
	s.SetLogSink(func(l LogLine) { shipped = append(shipped, l) })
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
	scaleLogBounds(t, 4<<20, 256<<10, 1<<20, 64<<20, 256<<20)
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
// than a pass reads) does not hold the lines after it back: the user's
// line written after the burst is shipped within a few passes of being
// written, not after the whole backlog; no record, however long, stops
// the read; and the csvlog files stay within telemetryLogDiskMax.
func TestTelemetryLogBurst2659(t *testing.T) {
	const (
		readMax = 2 << 20
		backlog = 8 << 20
		disk    = 24 << 20
	)
	scaleLogBounds(t, readMax, 512<<10, 1<<20, backlog, disk)
	s, st, shipped := burstServer(t)
	log := newMemLog()
	start := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	plan := autoExplainPlan(1 << 20)
	huge := autoExplainPlan(5 * readMax) // longer than a whole pass reads
	const marker = "after the burst: user line 2659"
	markerPass, shippedPass := -1, -1
	line := 0
	for pass := 0; pass < 40; pass++ {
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
			markerPass = pass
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
	if shippedPass-markerPass > 2 {
		t.Errorf("the line after the burst was shipped %d passes after it was written, want within 2", shippedPass-markerPass)
	}
	n := 0
	for _, l := range *shipped {
		if strings.Contains(l.Text, marker) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the line after the burst was shipped %d times", n)
	}
	st.mu.Lock()
	skipped, truncated := st.logSkipped, st.logTruncated
	st.mu.Unlock()
	if skipped == 0 || truncated == 0 || log.truncated == 0 {
		t.Errorf("the burst should have been passed over in part (skipped %d bytes) and files emptied (%d)", skipped, truncated)
	}
	for _, l := range *shipped {
		e := &loggingpb.LogEntry{Payload: &loggingpb.LogEntry_TextPayload{TextPayload: l.Text}}
		logging.FitEntry(e)
		if proto.Size(e) > logging.MaxEntryBytes {
			t.Fatalf("a line is still over Cloud Logging's entry limit")
		}
	}
}

// TestTelemetryLogDiskBoundAfterASlowPass2659: the disk bound holds when
// the pass's reads took all its time (an instance's run of #2659's
// compat test: "cannot be emptied: timeout: context already done").
func TestTelemetryLogDiskBoundAfterASlowPass2659(t *testing.T) {
	scaleLogBounds(t, 1<<20, 256<<10, 512<<10, 64<<20, 4<<20)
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
