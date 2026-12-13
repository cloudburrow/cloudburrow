package alloydb

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// synthLog is a server's csvlog of any size without holding it: each file
// is block repeated (block is whole records, so every repeat starts one),
// and a read copies its bytes as pgx's would.
type synthLog struct {
	block []byte
	size  int64
	names []string
}

func (g *synthLog) list(context.Context) ([]logEntry, error) {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var out []logEntry
	for i, n := range g.names {
		out = append(out, logEntry{name: n, size: g.size, modified: at.Add(time.Duration(i) * time.Minute)})
	}
	return out, nil
}

func (g *synthLog) started(context.Context) (time.Time, error) { return time.Time{}, nil }

func (g *synthLog) read(_ context.Context, _ string, offset, n int64) ([]byte, error) {
	if offset >= g.size {
		return nil, nil
	}
	n = min(n, g.size-offset)
	out := make([]byte, 0, n)
	for int64(len(out)) < n {
		at := (offset + int64(len(out))) % int64(len(g.block))
		out = append(out, g.block[at:min(int64(len(g.block)), at+n-int64(len(out)))]...)
	}
	return out, nil
}

func (g *synthLog) free(context.Context, string, int64) error { return nil }
func (g *synthLog) truncate(context.Context, string) error    { return nil }

// textExplainPlan is the user's auto_explain line (auto_explain.log_format
// text, log_verbose on, as TestAlloyDBExtensions2311's flags set) for one
// statement of an extension script of about size bytes: the whole script
// is its Query Text.
func textExplainPlan(size int) string {
	stmt := "INSERT INTO spatial_ref_sys (srid, auth_name, srtext) VALUES (2000, 'EPSG', 'PROJCS[\"Anguilla 1957\"]');\n"
	script := strings.Repeat(stmt, size/len(stmt)+1)
	return "duration: 0.050 ms  plan:\nQuery Text: " + script +
		"Insert on public.spatial_ref_sys  (cost=0.00..0.01 rows=0 width=0) (actual time=0.040..0.041 rows=0 loops=1)\n" +
		"  ->  Result  (cost=0.00..0.01 rows=1 width=1072) (actual time=0.001..0.001 rows=1 loops=1)\n" +
		"        Output: 2000, 'EPSG'::character varying(256), 'PROJCS[\"Anguilla 1957\"]'::character varying(2048)"
}

// throughputBlock is a block of csvlog records of one kind of burst.
func throughputBlock(kind string) []byte {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var b bytes.Buffer
	switch kind {
	case "plans":
		// An extension script's flood: plans whose Query Text is a
		// 300 KB script, one of a 1.5 MB script, and short lines between.
		for i := 0; i < 16; i++ {
			size := 300 << 10
			if i == 7 {
				size = 1500 << 10
			}
			b.Write(csvRecord(at, 100+i, 2*i+1, textExplainPlan(size)))
			b.Write(csvRecord(at, 100+i, 2*i+2, "duration: 0.012 ms  statement: SELECT 1"))
		}
	case "lines":
		// Short lines only: a statement flood's per-entry cost.
		for i := 0; i < 4096; i++ {
			b.Write(csvRecord(at, 100+i%50, i+1, fmt.Sprintf("duration: 0.0%02d ms  statement: SELECT * FROM orders WHERE id = %d", i%90, i)))
		}
	}
	return b.Bytes()
}

// readSynthLog has a fresh collector read all of g, as many passes as it
// takes, handing each line to sink; it returns the lines read.
func readSynthLog(tb testing.TB, g *synthLog, sink func([]LogLine)) int {
	s, err := NewServer("", "", Options{Engine: &fakeEngine{running: map[string]ServerSpec{}}})
	if err != nil {
		tb.Fatal(err)
	}
	n := 0
	s.SetLogSink(func(ls []LogLine) {
		n += len(ls)
		if sink != nil {
			sink(ls)
		}
	})
	st := testState(defaultInsights())
	st.explain = insightsExplain
	st.primed = true
	for {
		if err := s.readLogFrom(context.Background(), g, st); err != nil {
			tb.Fatal(err)
		}
		if !st.behind {
			return n
		}
	}
}

// BenchmarkTelemetryLogRead2810 is the collector's throughput on a
// multi-GB burst (#2810): bytes of csvlog read, parsed and handed to the
// log sink a second. A user's auto_explain logging every statement writes
// 2 to 4 GB a minute, about 70 MB/s at most, which the collector must keep
// up with. The source costs nothing but the copy pgx makes, so this is the
// collector's own cost. Run with -benchtime=1x for the 2 GB pass.
func BenchmarkTelemetryLogRead2810(b *testing.B) {
	for _, kind := range []string{"plans", "lines"} {
		b.Run(kind, func(b *testing.B) {
			r, d := telemetryReadMax, telemetryLogDiskMax
			telemetryLogDiskMax = 1 << 40 // the source's bytes are never on disk
			b.Cleanup(func() { telemetryReadMax, telemetryLogDiskMax = r, d })
			block := throughputBlock(kind)
			// Two files of 1 GiB: the burst's two minutes.
			g := &synthLog{block: block, size: 1 << 30, names: []string{"postgresql-26.csv", "postgresql-27.csv"}}
			b.SetBytes(2 * g.size)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				readSynthLog(b, g, nil)
			}
		})
	}
}

// durationPattern is the pattern parseDuration writes out by hand.
var durationPattern = regexp.MustCompile(`(?s)^duration: ([0-9.]+) ms  (statement|execute [^:]*|bind [^:]*|parse [^:]*|plan|insights plan):\s?(.*)$`)

// TestParseDurationMatchesThePattern2810: parseDuration returns what the
// pattern it replaced matched, groups and all, for the server's duration
// lines and for near misses, and for random messages made of their parts.
func TestParseDurationMatchesThePattern2810(t *testing.T) {
	msgs := []string{
		"duration: 0.050 ms  plan:\nQuery Text: SELECT 1\nResult",
		"duration: 12.5 ms  insights plan:\n{\"Plan\": {}}",
		"duration: 1.000 ms  statement: SELECT 1",
		"duration: 1.000 ms  statement:SELECT 1",
		"duration: 1.000 ms  statement:\tSELECT 1",
		"duration: 1.000 ms  statement:\n\nSELECT 1",
		"duration: 1.000 ms  statement:",
		"duration: 0.2 ms  execute <unnamed>: SELECT $1",
		"duration: 0.2 ms  execute S_1/C_2: SELECT $1",
		"duration: 0.2 ms  bind <unnamed>: SELECT $1",
		"duration: 0.2 ms  parse s1: SELECT $1",
		"duration: 0.2 ms  execute no colon",
		"duration: 0.2 ms  execute\nmulti\nline: x",
		"duration: 0.2 ms  executes: x",
		"duration: ms  statement: x",
		"duration: 1 ms statement: x",
		"duration: 1 ms  statements: x",
		"duration: 1 ms  plan",
		"duration: 1 ms  insights plan",
		"duration: 1.2.3 ms  plan: x",
		"duration: 1 ms  plan:\v x",
		"Duration: 1 ms  plan: x",
		" duration: 1 ms  plan: x",
		"connection authorized: user=app",
		"",
	}
	parts := []string{"duration: ", "1", ".", "0", " ms  ", " ", "statement", "plan", "insights plan", "execute ", "bind ", "parse ",
		":", "\n", "\t", "x", "é", "<unnamed>"}
	rnd := rand.New(rand.NewPCG(2810, 1))
	for i := 0; i < 20000; i++ {
		var b strings.Builder
		if rnd.IntN(4) > 0 {
			b.WriteString("duration: ")
		}
		for j := rnd.IntN(8); j >= 0; j-- {
			b.WriteString(parts[rnd.IntN(len(parts))])
		}
		msgs = append(msgs, b.String())
	}
	for _, msg := range msgs {
		ms, kind, body, ok := parseDuration(msg)
		m := durationPattern.FindStringSubmatch(msg)
		if ok != (m != nil) || ok && (ms != m[1] || kind != m[2] || body != m[3]) {
			t.Fatalf("%q: parseDuration %q %q %q %v, the pattern %q", msg, ms, kind, body, ok, m)
		}
	}
}

// TestParseRecordMatchesEncodingCSV2810: parseRecord reads what
// encoding/csv's Reader (LazyQuotes, any number of fields) reads as the
// first record of the same bytes, for csvlog records and for random
// bytes of commas, quotes and newlines.
func TestParseRecordMatchesEncodingCSV2810(t *testing.T) {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	inputs := [][]byte{
		csvRecord(at, 1, 1, "connection authorized: user=app"),
		csvRecord(at, 1, 2, textExplainPlan(2000)),
		csvRecord(at, 1, 3, "a \"quoted\" word,\nand lines\n\n"),
		[]byte("\n\n"), []byte("\n"), []byte("a,b,c\n"), []byte("\"a\"\"b\",c\n"), []byte("\"abc\n"), []byte("a\"b,\"c\"d\"\n"),
		[]byte("\"\"\n"), []byte(",,\n"), []byte("\n\na,b\n"), []byte("\"a\nb\"\n"), []byte("\"x\"\n"),
	}
	parts := []string{",", "\"", "\n", "a", "bc", "é", "\"\"", "\",", ",\""}
	rnd := rand.New(rand.NewPCG(2810, 2))
	for i := 0; i < 200000; i++ {
		var b []byte
		for j := rnd.IntN(12); j >= 0; j-- {
			b = append(b, parts[rnd.IntN(len(parts))]...)
		}
		inputs = append(inputs, append(b, '\n'))
	}
	for _, in := range inputs {
		r := csv.NewReader(bytes.NewReader(in))
		r.FieldsPerRecord, r.LazyQuotes = -1, true
		want, err := r.Read()
		got, ok := parseRecord(in)
		if ok != (err == nil) || ok && !slices.Equal(got, want) {
			t.Fatalf("%q: parseRecord %q %v, encoding/csv %q %v", in, got, ok, want, err)
		}
	}
}

// TestTelemetryLogStreamsInOrder2810: a pass hands the lines to the sink
// as it reads them, not all at its end, and still in the order the server
// wrote them, file by file, oldest first, though it reads the newest file
// first in each round.
func TestTelemetryLogStreamsInOrder2810(t *testing.T) {
	scaleLogBounds(t, 64<<20, 64<<10, 1<<20, 1<<30)
	s, st, _ := burstServer(t)
	var batches [][]LogLine
	// The sink runs beside the pass (its own goroutine): reads is atomic.
	var reads atomic.Int64
	log := newMemLog()
	log.slow = func(context.Context, string, int64) { reads.Add(1) }
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var want []string
	for f, name := range []string{"postgresql-26.csv", "postgresql-27.csv"} {
		for i := 0; i < 2000; i++ {
			msg := fmt.Sprintf("file %d line %d %s", f, i, strings.Repeat("x", 100))
			want = append(want, msg)
			log.write(name, at.Add(time.Duration(f)*time.Minute), csvRecord(at, 100, i+1, msg))
		}
	}
	readsAtFirst := int64(-1)
	s.SetLogSink(func(ls []LogLine) {
		if readsAtFirst < 0 {
			readsAtFirst = reads.Load()
		}
		batches = append(batches, ls)
	})
	if err := s.readLogFrom(context.Background(), log, st); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range batches {
		for _, l := range b {
			got = append(got, l.Fields["message"])
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("shipped %d lines, want %d in the server's order", len(got), len(want))
	}
	if len(batches) < 2 || readsAtFirst >= reads.Load() {
		t.Errorf("the lines went to the sink in %d batches, the first after %d of %d reads: want them as they are read", len(batches), readsAtFirst, reads.Load())
	}
}
