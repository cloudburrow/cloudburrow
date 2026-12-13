package alloydb

import (
	"context"
	"errors"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// synthStreamer is an Engine whose servers' log files are a synthLog,
// read through streams as the node's are (LogFileStreamer).
type synthStreamer struct {
	*fakeEngine
	g *synthLog
}

func (e synthStreamer) StreamServerFiles(context.Context, string) (ServerFileStream, error) {
	return &synthStream{g: e.g, asked: make(chan [2]int64, 1024)}, nil
}

type synthStream struct {
	g     *synthLog
	asked chan [2]int64
}

func (s *synthStream) Ask(_ string, offset, n int64) error {
	s.asked <- [2]int64{offset, n}
	return nil
}

func (s *synthStream) Answer() ([]byte, error) {
	r, ok := <-s.asked
	if !ok {
		return nil, errors.New("closed")
	}
	return s.g.read(context.Background(), "", r[0], r[1])
}

func (s *synthStream) Close() error { return nil }

// liveHeapPeak samples the live heap (as of each collection) until stop
// is called, which returns the highest.
func liveHeapPeak() (stop func() uint64) {
	var peak atomic.Uint64
	done, quit := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			metrics.Read(sample)
			if v := sample[0].Value.Uint64(); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-quit:
				return
			case <-tick.C:
			}
		}
	}()
	return func() uint64 { close(quit); <-done; return peak.Load() }
}

// TestTelemetryBurstMemoryBound2875: the collector reads a 4 GiB burst of
// an extension script's auto_explain plans, over four of the server's
// per-minute files, through the node's streams, with its live heap under
// 512 MB, and hands every line on. #2875: it held each newer file's lines
// (a pass reads a gigabyte of each) until the oldest was read, and six
// 64 MB chunks ahead: 9.1 GB at its peak, and a CI runner ran out of
// memory in TestAlloyDBExtensions2311Postgres18.
func TestTelemetryBurstMemoryBound2875(t *testing.T) {
	if testing.Short() {
		t.Skip("reads 4 GiB")
	}
	if raceEnabled {
		t.Skip("the race detector's shadow memory is not the collector's")
	}
	d := telemetryLogDiskMax
	telemetryLogDiskMax = 1 << 40 // the source's bytes are never on disk
	t.Cleanup(func() { telemetryLogDiskMax = d })
	g := &synthLog{block: throughputBlock("plans"), size: 1 << 30,
		names: []string{"postgresql-10.csv", "postgresql-11.csv", "postgresql-12.csv", "postgresql-13.csv"}}
	s, err := NewServer("", "", Options{Engine: synthStreamer{&fakeEngine{running: map[string]ServerSpec{}}, g}})
	if err != nil {
		t.Fatal(err)
	}
	var lines, text atomic.Int64
	s.SetLogSink(func(ls []LogLine) {
		lines.Add(int64(len(ls)))
		for _, l := range ls {
			text.Add(int64(len(l.Text)))
		}
	})
	st := testState(defaultInsights())
	st.explain = insightsExplain
	st.primed = true
	st.dataDir, st.instance.Server = "/var/lib/postgresql/data", "c1-i1"
	t.Cleanup(st.end)
	runtime.GC()
	stop := liveHeapPeak()
	for pass := 0; ; pass++ {
		if err := s.readLogFrom(context.Background(), s.withFiles(g, st), st); err != nil {
			t.Fatal(err)
		}
		if !st.behind {
			break
		}
		if pass > 100 {
			t.Fatal("the collector is still behind after 100 passes")
		}
	}
	peak := stop()
	// Each block is 16 plans of 300 KB scripts and one of 1.5 MB, and as
	// many statement lines, which the instance's flags do not log.
	block := int64(len(g.block))
	want := 4 * (g.size / block * 16)
	// and in each file's last part block, the plans it ends: the last
	// record is cut by the file's end, and waits for the rest.
	recs, _ := splitCSVRecords(g.block[:g.size%block])
	for _, r := range recs {
		if strings.Contains(r[csvMessage], "plan:\nQuery Text") {
			want += 4
		}
	}
	if lines.Load() != want {
		t.Errorf("%d lines handed on, want %d", lines.Load(), want)
	}
	t.Logf("%d lines, %d MB of text; live heap peak %d MB", lines.Load(), text.Load()>>20, peak>>20)
	if peak > 512<<20 {
		t.Errorf("the collector's live heap reached %d MB over a 4 GiB burst: want under 512 MB", peak>>20)
	}
}

// TestLongRecordsShortFieldsAreTheirOwn2875: a long record's short fields
// (a Cloud Logging entry's labels, a latency key's database and user) are
// not cuts of the record, which would keep all of it alive with them.
func TestLongRecordsShortFieldsAreTheirOwn2875(t *testing.T) {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	rec, ok := parseRecord(csvRecord(at, 4242, 7, textExplainPlan(300<<10)))
	if !ok {
		t.Fatal("not parsed")
	}
	// The record's string is its fields one after the other.
	msg := rec[csvMessage]
	start := uintptr(unsafe.Pointer(unsafe.StringData(msg)))
	end := start + uintptr(len(msg))
	for _, f := range rec[:csvMessage] {
		start -= uintptr(len(f))
	}
	for _, f := range rec[csvMessage+1:] {
		end += uintptr(len(f))
	}
	for i, f := range rec {
		if i == csvMessage || f == "" {
			continue
		}
		if p := uintptr(unsafe.Pointer(unsafe.StringData(f))); p >= start && p < end {
			t.Errorf("column %s (%q) is a cut of the record's string", csvNames[i], f)
		}
	}
	if rec[csvPID] != "4242" || rec[csvLine] != "7" {
		t.Errorf("process %q, line %q", rec[csvPID], rec[csvLine])
	}
	// A short record keeps its two allocations.
	short := csvRecord(at, 1, 1, "connection authorized: user=app")
	if n := testing.AllocsPerRun(100, func() { parseRecord(short) }); n > 2 {
		t.Errorf("a short record: %v allocations, want 2", n)
	}
}
