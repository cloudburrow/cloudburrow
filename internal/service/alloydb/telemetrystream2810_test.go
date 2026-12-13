package alloydb

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// scaleFileReads sets the stream's chunk, its bound on a file's read in a
// pass, and how many reads it keeps ahead, for one test.
func scaleFileReads(t *testing.T, chunk, readMax int64, ahead int) {
	t.Helper()
	c, r, a := telemetryFileChunk, telemetryFileReadMax, telemetryStreamAhead
	telemetryFileChunk, telemetryFileReadMax, telemetryStreamAhead = chunk, readMax, ahead
	t.Cleanup(func() { telemetryFileChunk, telemetryFileReadMax, telemetryStreamAhead = c, r, a })
}

func (e *filesEngine) counts() (reads, opened, open int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.reads), e.opened, e.open
}

// TestTelemetryLogStreamAcrossPasses2810: the log's files are read through
// telemetryStreams streams that stay open from pass to pass; a pass that
// stops at its bound leaves the next chunks asked, read before the next
// pass begins, which takes them rather than asking again; every line is
// shipped once, in the server's order; the streams close with the state.
func TestTelemetryLogStreamAcrossPasses2810(t *testing.T) {
	scaleLogBounds(t, 64<<20, 64<<10, 1<<20, 1<<30)
	scaleFileReads(t, 64<<10, 256<<10, 4)
	log := newMemLog()
	want := burstFiles(log, 1, 6000) // about 1.5 MB, six passes' bound
	s, st, fe, logged := filesServer(t, log, nil)
	var shipped []LogLine
	s.SetLogSink(func(ls []LogLine) { shipped = append(shipped, ls...) })
	ctx := context.Background()
	if err := s.readLogFrom(ctx, s.withFiles(log, st), st); err != nil {
		t.Fatal(err)
	}
	reads, opened, _ := fe.counts()
	if took := len(shippedMessages(shipped)); took == 0 || took >= len(want) {
		t.Fatalf("the first pass shipped %d lines of %d: want its bound's", took, len(want))
	}
	st.mu.Lock()
	offset := st.files["postgresql-30.csv"].offset
	st.mu.Unlock()
	// The pass's bound read, and the next chunks asked after it.
	if asked := int64(reads) * telemetryFileChunk; asked < offset+int64(telemetryStreamAhead)*telemetryFileChunk {
		t.Errorf("after the first pass, %d reads asked (%d bytes) for %d bytes taken: want %d more chunks asked ahead",
			reads, asked, offset, telemetryStreamAhead)
	}
	for i := 0; i < 20 && len(shipped) < len(want); i++ {
		if err := s.readLogFrom(ctx, s.withFiles(log, st), st); err != nil {
			t.Fatal(err)
		}
	}
	if got := shippedMessages(shipped); !slices.Equal(got, want) {
		t.Fatalf("shipped %d lines, want %d in the server's order", len(got), len(want))
	}
	reads, opened2, open := fe.counts()
	if opened != telemetryStreams || opened2 != opened || open != telemetryStreams {
		t.Errorf("streams opened %d then %d, %d open: want %d, kept from pass to pass", opened, opened2, open, telemetryStreams)
	}
	size := int64(len(log.files["postgresql-30.csv"]))
	if max := size/telemetryFileChunk + 1; int64(reads) > max {
		t.Errorf("%d reads for %d bytes: want each chunk asked once (%d)", reads, size, max)
	}
	for _, l := range *logged {
		if strings.Contains(l, "bytes of the server log were not read") || strings.Contains(l, "read over SQL") {
			t.Errorf("logged %q", l)
		}
	}
	st.end()
	if _, _, open := fe.counts(); open != 0 {
		t.Errorf("after end, %d streams open", open)
	}
}

// TestTelemetryLogStreamRewritten2810: chunks read ahead of a file that
// is then overwritten (log_truncate_on_rotation) are never taken for its
// new bytes: the new lines are shipped, in order, after the old ones
// read, and none twice.
func TestTelemetryLogStreamRewritten2810(t *testing.T) {
	scaleLogBounds(t, 64<<20, 64<<10, 1<<20, 1<<30)
	scaleFileReads(t, 64<<10, 128<<10, 6)
	log := newMemLog()
	old := burstFiles(log, 1, 3000)
	s, st, _, _ := filesServer(t, log, nil)
	var shipped []LogLine
	s.SetLogSink(func(ls []LogLine) { shipped = append(shipped, ls...) })
	ctx := context.Background()
	if err := s.readLogFrom(ctx, s.withFiles(log, st), st); err != nil {
		t.Fatal(err)
	}
	firstPass := len(shipped)
	// The file starts over, a minute on, with more lines than it had.
	at := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)
	log.rotate("postgresql-30.csv", at)
	var fresh []string
	for i := 0; i < 5000; i++ {
		msg := fmt.Sprintf("new line %d %s", i, strings.Repeat("z", 200))
		fresh = append(fresh, msg)
		log.write("postgresql-30.csv", at, csvRecord(at, 101, i+1, msg))
	}
	for i := 0; i < 30; i++ {
		if err := s.readLogFrom(ctx, s.withFiles(log, st), st); err != nil {
			t.Fatal(err)
		}
	}
	got := shippedMessages(shipped)
	if !slices.Equal(got[:firstPass], old[:firstPass]) {
		t.Fatalf("the first pass shipped other lines than the file's first %d", firstPass)
	}
	if !slices.Equal(got[firstPass:], fresh) {
		t.Fatalf("after the file was overwritten, shipped %d lines, want its %d new ones in order", len(got)-firstPass, len(fresh))
	}
}

// TestTelemetryLogStreamRace2810 (run with -race): passes with short
// deadlines read a log a writer appends to meanwhile, their reads ahead
// answered beside them; every line is shipped once, in order.
func TestTelemetryLogStreamRace2810(t *testing.T) {
	scaleLogBounds(t, 64<<20, 64<<10, 1<<20, 1<<30)
	scaleFileReads(t, 32<<10, 256<<10, 4)
	log := newMemLog()
	s, st, _, _ := filesServer(t, log, nil)
	var mu sync.Mutex
	var shipped []LogLine
	s.SetLogSink(func(ls []LogLine) {
		mu.Lock()
		shipped = append(shipped, ls...)
		mu.Unlock()
	})
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var want []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 8000; i++ {
			msg := fmt.Sprintf("line %d %s", i, strings.Repeat("r", 100+i%300))
			want = append(want, msg)
			log.write("postgresql-40.csv", at, csvRecord(at, 100, i+1, msg))
			if i%200 == 199 {
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	pass := func(d time.Duration) {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		_ = s.readLogFrom(ctx, s.withFiles(log, st), st)
	}
	for i := 0; ; i++ {
		select {
		case <-done:
		default:
			pass(time.Duration(1+i%3) * time.Second)
			continue
		}
		break
	}
	for i := 0; i < 50; i++ {
		pass(5 * time.Second)
	}
	mu.Lock()
	got := shippedMessages(shipped)
	mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("shipped %d lines, want %d in the server's order", len(got), len(want))
	}
	st.end()
}

// TestTelemetryLogBurstReadsEveryTick2810: a pass that read a stream chunk
// or more counts as behind, though it read all the server had written,
// so the collector reads again at its next tick (a burst writes on); one
// that read less does not.
func TestTelemetryLogBurstReadsEveryTick2810(t *testing.T) {
	scaleLogBounds(t, 64<<20, 64<<10, 1<<20, 1<<30)
	scaleFileReads(t, 64<<10, 64<<20, 4)
	log := newMemLog()
	burstFiles(log, 1, 1000) // about 250 KB: a few chunks
	s, st, _, _ := filesServer(t, log, nil)
	ctx := context.Background()
	if err := s.readLogFrom(ctx, s.withFiles(log, st), st); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	behind, backlog := st.behind, st.auditBacklog
	st.mu.Unlock()
	if !behind || backlog != 0 {
		t.Errorf("after a pass that read a chunk or more and caught up: behind %v, %d bytes unread; want behind, none unread", behind, backlog)
	}
	at := time.Date(2026, 12, 13, 10, 5, 0, 0, time.UTC)
	log.write("postgresql-30.csv", at, csvRecord(at, 100, 1, "one more line"))
	if err := s.readLogFrom(ctx, s.withFiles(log, st), st); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	behind = st.behind
	st.mu.Unlock()
	if behind {
		t.Error("after a pass that read one line: want not behind")
	}
	st.end()
}
