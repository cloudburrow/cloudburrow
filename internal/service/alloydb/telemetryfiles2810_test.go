package alloydb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// filesEngine is an Engine that reads the servers' files where they are
// (LogFileStreamer), from a memLog: as the kind node's docker exec would,
// each read when it is asked (the node reads on as soon as it may).
type filesEngine struct {
	*fakeEngine
	log *memLog
	mu  sync.Mutex
	// reads are the reads asked, and fail says whether the read numbered
	// n (from 1) fails; opened counts the streams opened, and open
	// those not closed.
	reads        []string
	fail         func(n int) bool
	opened, open int
}

func (e *filesEngine) StreamServerFiles(ctx context.Context, server string) (ServerFileStream, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.opened++
	e.open++
	return &fakeFileStream{e: e, server: server}, nil
}

type fakeAnswer struct {
	b   []byte
	err error
}

// fakeFileStream answers its reads in the order asked, as each was when
// it was asked.
type fakeFileStream struct {
	e      *filesEngine
	server string
	mu     sync.Mutex
	asked  []fakeAnswer
	failed error
	closed bool
}

func (f *fakeFileStream) Ask(path string, offset, n int64) error {
	e := f.e
	e.mu.Lock()
	e.reads = append(e.reads, fmt.Sprintf("%s %s %d %d", f.server, path, offset, n))
	k := len(e.reads)
	e.mu.Unlock()
	var a fakeAnswer
	name, ok := strings.CutPrefix(path, "/var/lib/postgresql/data/log/")
	switch {
	case e.fail != nil && e.fail(k):
		a.err = errors.New("exit status 1: dd: no such file")
	case !ok:
		a.err = fmt.Errorf("path %q", path)
	default:
		e.log.mu.Lock()
		if b := e.log.files[name]; offset < int64(len(b)) {
			a.b = append([]byte(nil), b[offset:min(offset+n, int64(len(b)))]...)
		}
		e.log.mu.Unlock()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.failed != nil {
		return errors.New("the stream is closed")
	}
	f.asked = append(f.asked, a)
	return nil
}

func (f *fakeFileStream) Answer() ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failed != nil {
		return nil, f.failed
	}
	if len(f.asked) == 0 {
		return nil, errors.New("no read asked")
	}
	a := f.asked[0]
	f.asked = f.asked[1:]
	f.failed = a.err
	return a.b, a.err
}

func (f *fakeFileStream) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		if f.failed == nil {
			f.failed = errors.New("the stream is closed")
		}
		f.e.mu.Lock()
		f.e.open--
		f.e.mu.Unlock()
	}
	return nil
}

// filesServer is burstServer's with an Engine that reads the log's files
// where they are, and the messages the server logs.
func filesServer(t *testing.T, log *memLog, fail func(int) bool) (*Server, *telemetryState, *filesEngine, *[]string) {
	t.Helper()
	fe := &filesEngine{fakeEngine: &fakeEngine{running: map[string]ServerSpec{}}, log: log, fail: fail}
	var logged []string
	var mu sync.Mutex
	s, err := NewServer("", "", Options{Engine: fe, Logf: func(f string, a ...any) {
		mu.Lock()
		logged = append(logged, fmt.Sprintf(f, a...))
		mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	st := testState(defaultInsights())
	st.explain = insightsExplain
	st.primed = true
	st.dataDir = "/var/lib/postgresql/data"
	st.instance.Server = "c1-i1"
	return s, st, fe, &logged
}

// headReads counts a memLog's reads, which are the source's own: with the
// Engine reading the files, only each file's head, once a pass.
func headReads(log *memLog) *int {
	n := 0
	log.slow = func(context.Context, string, int64) { n++ }
	return &n
}

func burstFiles(log *memLog, files, lines int) []string {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var want []string
	for f := 0; f < files; f++ {
		name := fmt.Sprintf("postgresql-%02d.csv", 30+f)
		for i := 0; i < lines; i++ {
			msg := fmt.Sprintf("file %d line %d %s", f, i, strings.Repeat("y", 200))
			want = append(want, msg)
			log.write(name, at.Add(time.Duration(f)*time.Minute), csvRecord(at, 100, i+1, msg))
		}
	}
	return want
}

func shippedMessages(batches []LogLine) []string {
	var got []string
	for _, l := range batches {
		got = append(got, l.Fields["message"])
	}
	return got
}

// TestTelemetryLogReadFromFiles2810: with an Engine that reads the
// server's files where they are (the kind node's, #2810), the pass reads
// the log's bodies through it, telemetryFileChunk at a time, at the path
// the server's data_directory names, and over the source (SQL) only each
// file's head: every line is shipped once, in the server's order.
func TestTelemetryLogReadFromFiles2810(t *testing.T) {
	scaleLogBounds(t, 64<<20, 64<<10, 1<<20, 1<<30)
	fc := telemetryFileChunk
	telemetryFileChunk = 256 << 10
	t.Cleanup(func() { telemetryFileChunk = fc })
	log := newMemLog()
	want := burstFiles(log, 2, 3000)
	s, st, fe, logged := filesServer(t, log, nil)
	var shipped []LogLine
	s.SetLogSink(func(ls []LogLine) { shipped = append(shipped, ls...) })
	heads := headReads(log)
	src := s.withFiles(log, st)
	if _, ok := src.(fileLogSource); !ok {
		t.Fatalf("withFiles: %T, want a fileLogSource", src)
	}
	if err := s.readLogFrom(context.Background(), src, st); err != nil {
		t.Fatal(err)
	}
	if got := shippedMessages(shipped); !slices.Equal(got, want) {
		t.Fatalf("shipped %d lines, want %d in the server's order", len(got), len(want))
	}
	if *heads != 2 {
		t.Errorf("the source read %d times, want each file's head only (2)", *heads)
	}
	if len(fe.reads) < 4 {
		t.Fatalf("the Engine read %d times: %q", len(fe.reads), fe.reads)
	}
	for _, r := range fe.reads {
		var server, path string
		var off, n int64
		if _, err := fmt.Sscanf(r, "%s %s %d %d", &server, &path, &off, &n); err != nil || n > telemetryFileChunk || server != "c1-i1" ||
			!strings.HasPrefix(path, "/var/lib/postgresql/data/log/postgresql-") {
			t.Errorf("read %q: want the log's file, at most %d bytes", r, telemetryFileChunk)
		}
	}
	for _, l := range *logged {
		if strings.Contains(l, "bytes of the server log were not read") || strings.Contains(l, "read over SQL") {
			t.Errorf("logged %q", l)
		}
	}
}

// TestTelemetryLogFilesFallBack2810: a read of the files that fails (the
// pod restarted, the node's docker exec refused) is made again, or over
// the source, so no line is lost or reordered; when the files cannot be
// read, the collector says so once, and reads over the source for
// fileReadRetry before it tries the files again.
func TestTelemetryLogFilesFallBack2810(t *testing.T) {
	scaleLogBounds(t, 64<<20, 64<<10, 1<<20, 1<<30)
	fc := telemetryFileChunk
	telemetryFileChunk = 256 << 10
	t.Cleanup(func() { telemetryFileChunk = fc })
	// One read that fails, a read ahead: read again, nothing lost, nothing
	// said.
	{
		log := newMemLog()
		want := burstFiles(log, 2, 3000)
		s, st, _, logged := filesServer(t, log, func(n int) bool { return n == 2 })
		var shipped []LogLine
		s.SetLogSink(func(ls []LogLine) { shipped = append(shipped, ls...) })
		if err := s.readLogFrom(context.Background(), s.withFiles(log, st), st); err != nil {
			t.Fatal(err)
		}
		if got := shippedMessages(shipped); !slices.Equal(got, want) {
			t.Fatalf("one failed read: shipped %d lines, want %d in the server's order", len(got), len(want))
		}
		// Nothing said but the pass's rate (it read a chunk or more).
		for _, l := range *logged {
			if !strings.Contains(l, "server log: read ") || strings.Contains(l, "read over SQL") {
				t.Errorf("one failed read ahead: logged %q", l)
			}
		}
	}
	// Every read after the first fails: the source reads the rest.
	log := newMemLog()
	want := burstFiles(log, 2, 3000)
	s, st, _, logged := filesServer(t, log, func(n int) bool { return n >= 2 })
	var shipped []LogLine
	s.SetLogSink(func(ls []LogLine) { shipped = append(shipped, ls...) })
	if err := s.readLogFrom(context.Background(), s.withFiles(log, st), st); err != nil {
		t.Fatal(err)
	}
	if got := shippedMessages(shipped); !slices.Equal(got, want) {
		t.Fatalf("shipped %d lines, want %d in the server's order", len(got), len(want))
	}
	said := 0
	for _, l := range *logged {
		if strings.Contains(l, "read over SQL for") && strings.Contains(l, "no such file") {
			said++
		}
	}
	if said != 1 {
		t.Errorf("logged %q: want the failed read once", *logged)
	}
	if src := s.withFiles(log, st); src != logSource(log) {
		t.Errorf("withFiles after a failed read: %T, want the source itself for %s", src, fileReadRetry)
	}
	st.mu.Lock()
	st.fileReadFailed = time.Now().Add(-fileReadRetry - time.Second)
	st.mu.Unlock()
	if _, ok := s.withFiles(log, st).(fileLogSource); !ok {
		t.Errorf("withFiles %s after a failed read: want the files read again", fileReadRetry)
	}
	// No data directory known (its query failed), or an Engine that
	// cannot read the files: the source alone.
	st.dataDir = ""
	if src := s.withFiles(log, st); src != logSource(log) {
		t.Errorf("withFiles with no data directory: %T", src)
	}
}
