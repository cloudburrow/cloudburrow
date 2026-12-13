package alloydb

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"
)

// burstStatement is TestAlloyDBLogBurst2810's query: a SELECT naming cols
// columns, each an expression of the series.
func burstStatement(mark string, cols int) string {
	var b strings.Builder
	b.WriteString("SELECT /* " + mark + " */ ")
	for i := 0; i < cols; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "g + %d AS burst_column_%d", i, i)
	}
	b.WriteString(" FROM generate_series(1, 1) g")
	return b.String()
}

// burstRecord is a csvlog record of the user's session (a client over
// TCP) with message and, in the query column, query.
func burstRecord(at time.Time, pid, line int, message, query string) []byte {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	rec := make([]string, csvColumns)
	rec[csvTime] = at.UTC().Format("2006-01-02 15:04:05.000") + " UTC"
	rec[csvUser], rec[csvDatabase], rec[csvPID] = "app", "shop", fmt.Sprint(pid)
	rec[csvFrom], rec[csvSession], rec[csvLine] = "10.0.0.7:51234", fmt.Sprintf("6750a1b2.%x", pid), fmt.Sprint(line)
	rec[csvTag], rec[csvSeverity], rec[csvState], rec[csvMessage] = "SELECT", "LOG", "00000", message
	rec[csvQuery] = query
	rec[csvApplication], rec[csvBackend], rec[csvQueryID] = "pgx", "client backend", "-6047181239462391201"
	_ = w.Write(rec)
	w.Flush()
	return b.Bytes()
}

// burstPlans are one burst execution's two plan lines, as a PostgreSQL 17
// server with the user's auto_explain (text, VERBOSE) and Query
// insights' alloydb_insights_explain (JSON) writes them for stmt.
func burstPlans(stmt string, cols int) (user, insights string) {
	var out strings.Builder
	outs := make([]string, cols)
	for i := range outs {
		fmt.Fprintf(&out, "(g + %d)", i)
		outs[i] = out.String()
		out.Reset()
	}
	user = "duration: 0.412 ms  plan:\nQuery Text: " + stmt + "\n" +
		fmt.Sprintf("Function Scan on pg_catalog.generate_series g  (cost=0.00..%d.01 rows=1 width=%d) (actual time=0.031..0.035 rows=1 loops=1)\n", cols/100, 4*cols) +
		"  Output: " + strings.Join(outs, ", ") + "\n  Function Call: generate_series(1, 1)"
	doc := map[string]any{
		"Query Text": stmt,
		"Plan": map[string]any{
			"Node Type": "Function Scan", "Parallel Aware": false, "Async Capable": false, "Function Name": "generate_series",
			"Schema": "pg_catalog", "Alias": "g", "Startup Cost": 0.00, "Total Cost": 15.01, "Plan Rows": 1, "Plan Width": 4 * cols,
			"Actual Startup Time": 0.031, "Actual Total Time": 0.035, "Actual Rows": 1, "Actual Loops": 1,
			"Output": outs, "Function Call": "generate_series(1, 1)",
			"Shared Hit Blocks": 0, "Shared Read Blocks": 0, "Shared Dirtied Blocks": 0, "Shared Written Blocks": 0,
		},
	}
	j, _ := json.MarshalIndent(doc, "", "  ")
	return user, "duration: 0.412 ms  insights plan:\n" + string(j)
}

// parseBlock is a block of csvlog records shaped like one kind of burst.
func parseBlock(kind string) []byte {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var b bytes.Buffer
	switch kind {
	case "burst":
		// TestAlloyDBLogBurst2810's executions: a 1,500-column SELECT's
		// user plan line (about 62 KB, the statement again in the query
		// column) and Query insights' JSON plan line.
		for i := 0; i < 64; i++ {
			stmt := burstStatement(fmt.Sprintf("burst2810-%d-%d", 1700000000+i, i), 1500)
			user, insights := burstPlans(stmt, 1500)
			b.Write(burstRecord(at.Add(time.Duration(i)*time.Millisecond), 4000+i%4, 3*i+1, user, stmt))
			b.Write(burstRecord(at.Add(time.Duration(i)*time.Millisecond), 4000+i%4, 3*i+2, insights, ""))
		}
	case "multiline":
		// Statements of many short lines, quotes doubled in them.
		for i := 0; i < 512; i++ {
			stmt := strings.Repeat(fmt.Sprintf("  UPDATE \"orders\" SET note = 'line %d \"x\"'\n", i), 40)
			b.Write(burstRecord(at, 4000+i%8, i+1, "duration: 0.250 ms  statement: "+stmt, ""))
		}
	case "capped":
		// Plans over the entry cap, 256 KiB: their rest is passed over.
		for i := 0; i < 8; i++ {
			stmt := burstStatement(fmt.Sprintf("capped-%d", i), 12000)
			user, _ := burstPlans(stmt, 12000)
			b.Write(burstRecord(at, 4000+i, 2*i+1, user, stmt))
			b.Write(burstRecord(at, 4000+i, 2*i+2, "duration: 0.012 ms  statement: SELECT 1", ""))
		}
	case "secrets":
		// Lines a redaction looks at: passwords and keys in statements
		// and errors.
		for i := 0; i < 2048; i++ {
			msg := fmt.Sprintf("duration: 0.100 ms  statement: ALTER ROLE app_%d PASSWORD 'hunter%d' -- api_key=AIza%032d token=%x", i, i, i, i*7919)
			if i%3 == 0 {
				msg = fmt.Sprintf(`password authentication failed for user "app_%d"`, i)
			}
			b.Write(burstRecord(at, 4000+i%8, i+1, msg, ""))
		}
	}
	return b.Bytes()
}

// parseBurst has a collector's state scan and observe every record of
// data, chunk bytes at a time, as readLogFrom's pass does; it returns the
// lines that ship.
func parseBurst(st *telemetryState, lf *logFile, data []byte, chunk int) int {
	n := 0
	for off := 0; off < len(data); off += chunk {
		b := data[off:min(off+chunk, len(data))]
		recs, used := lf.scan(b)
		lf.offset += int64(used)
		for _, rec := range recs {
			if _, ok := st.observeRecord(rec, "alloydbadmin"); ok {
				n++
			}
		}
		st.audits = nil
	}
	return n
}

// BenchmarkTelemetryLogParse2810 is a pass's parse alone (#2810, the r6
// burst's passes parsed at 68 to 95 MB/s): lf.scan and observeRecord on
// 64 MB chunks of burst-shaped csvlog, as readLogFrom times "parsing".
// Each kind is 256 MB of its block repeated.
func BenchmarkTelemetryLogParse2810(b *testing.B) {
	for _, kind := range []string{"burst", "multiline", "capped", "secrets", "plans", "lines"} {
		b.Run(kind, func(b *testing.B) {
			var block []byte
			switch kind {
			case "plans", "lines":
				block = throughputBlock(kind)
			default:
				block = parseBlock(kind)
			}
			data := bytes.Repeat(block, max(1, (256<<20)/len(block)))
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				st := testState(defaultInsights())
				st.explain = insightsExplain
				st.primed = true
				st.instance.Flags["alloydb.enable_auto_explain"] = "on"
				lf := &logFile{}
				if parseBurst(st, lf, data, 64<<20) == 0 && kind == "burst" {
					b.Fatal("no line shipped")
				}
			}
		})
	}
}

// scanByByte is logFile.scan as it was before #2810's parse profile: a
// loop over every byte of b, resync aside.
func scanByByte(lf *logFile, b []byte) [][]string {
	var out [][]string
	start := 0
	for i := 0; i < len(b); i++ {
		if !lf.skip && len(lf.partial)+i-start >= telemetryMaxRecord {
			head := append(lf.partial, b[start:i]...)
			if rec, ok := parseRecordHead(head, lf.quoted); ok {
				out = append(out, rec)
			}
			lf.partial, lf.skip = nil, true
		}
		switch b[i] {
		case '"':
			lf.quoted = !lf.quoted
		case '\n':
			if lf.quoted {
				continue
			}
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
	}
	if !lf.skip && start < len(b) {
		lf.partial = append(lf.partial, b[start:]...)
	}
	return out
}

// TestScanMatchesByteLoop2810: scan, which jumps from quote to newline
// with IndexByte and passes over a doubled quote in one step, returns
// the records the loop over every byte returned, and leaves the file in
// the same state, for random csvlog made of quotes, doubled quotes,
// newlines in and out of quotes, and long fields, cut into random
// chunks, with entry caps from a few bytes up.
func TestScanMatchesByteLoop2810(t *testing.T) {
	rec := telemetryMaxRecord
	t.Cleanup(func() { telemetryMaxRecord = rec })
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	pieces := []string{`"`, `""`, `"""`, "\n", ",", "a", "duration: 1 ms  plan:\n", strings.Repeat("x", 300), `x "q" y`, "\r\n", "é"}
	rnd := rand.New(rand.NewPCG(2810, 7))
	for round := 0; round < 3000; round++ {
		var data []byte
		for n := rnd.IntN(6); n >= 0; n-- {
			if rnd.IntN(3) == 0 {
				var m strings.Builder
				for k := rnd.IntN(10); k >= 0; k-- {
					m.WriteString(pieces[rnd.IntN(len(pieces))])
				}
				data = append(data, burstRecord(at, 4000, n, m.String(), "")...)
				continue
			}
			for k := rnd.IntN(12); k >= 0; k-- {
				data = append(data, pieces[rnd.IntN(len(pieces))]...)
			}
		}
		telemetryMaxRecord = []int{1, 2, 7, 64, 200, 400, 1 << 20}[rnd.IntN(7)]
		got, want := &logFile{}, &logFile{}
		for off := 0; off < len(data); {
			n := min(len(data)-off, 1+rnd.IntN(400))
			chunk := data[off : off+n]
			off += n
			g, used := got.scan(chunk)
			w := scanByByte(want, chunk)
			if used != n || !reflect.DeepEqual(g, w) || !bytes.Equal(got.partial, want.partial) || got.quoted != want.quoted || got.skip != want.skip {
				t.Fatalf("round %d (cap %d), chunk %q of %q:\nscan %q (%d used) partial %q quoted %v skip %v\nloop %q partial %q quoted %v skip %v",
					round, telemetryMaxRecord, chunk, data, g, used, got.partial, got.quoted, got.skip, w, want.partial, want.quoted, want.skip)
			}
		}
	}
}

// TestParseLogTimeMatchesTimeParse2810: parseLogTime reads what
// time.Parse reads, error or not, for log_times and near misses.
func TestParseLogTimeMatchesTimeParse2810(t *testing.T) {
	ins := []string{"2026-12-13 10:00:00.000 UTC", "2024-02-29 23:59:59.999 UTC", "2025-02-29 10:00:00.000 UTC", "2026-04-31 10:00:00.000 UTC",
		"2026-13-01 10:00:00.000 UTC", "2026-00-01 10:00:00.000 UTC", "2026-12-00 10:00:00.000 UTC", "2026-12-13 24:00:00.000 UTC",
		"2026-12-13 10:60:00.000 UTC", "2026-12-13 10:00:60.000 UTC", "2026-12-13 10:00:00.000 CET", "2026-12-13 10:00:00.000 GMT",
		"2026-12-13 10:00:00.00 UTC", "2026-12-13T10:00:00.000 UTC", "0000-01-01 00:00:00.000 UTC", "2026-1a-13 10:00:00.000 UTC",
		"2026-12-13 10:00:00.0-1 UTC", "", "2026-12-13 10:00:00.000 UTCX"}
	rnd := rand.New(rand.NewPCG(2810, 9))
	digits := "0123456789"
	for i := 0; i < 20000; i++ {
		b := []byte("2026-12-13 10:00:00.000 UTC")
		for k := rnd.IntN(4); k >= 0; k-- {
			p := rnd.IntN(23)
			if b[p] >= '0' && b[p] <= '9' {
				b[p] = digits[rnd.IntN(10)]
			}
		}
		ins = append(ins, string(b))
	}
	for _, s := range ins {
		got, gerr := parseLogTime(s)
		want, werr := time.Parse(logTimeLayout, s)
		if (gerr == nil) != (werr == nil) || gerr == nil && (!got.Equal(want) || got.UTC() != want.UTC()) {
			t.Fatalf("%q: parseLogTime %v %v, time.Parse %v %v", s, got, gerr, want, werr)
		}
	}
}

// TestLogLineText2810: a line's text is the record's head and message,
// then each extra field present on a line of its own.
func TestLogLineText2810(t *testing.T) {
	st := testState(defaultInsights())
	rec := make([]string, csvColumns)
	rec[csvTime], rec[csvPID], rec[csvLine], rec[csvDatabase], rec[csvUser] = "2026-12-13 10:00:00.000 UTC", "42", "7", "shop", "app"
	rec[csvSeverity], rec[csvMessage], rec[csvHint], rec[csvQuery] = "ERROR", "relation \"t\" does not exist", "", "SELECT * FROM t"
	rec[csvDetail], rec[csvContext] = "d", "c"
	want := "2026-12-13 10:00:00.000 UTC [42]: [7-1] db=shop,user=app ERROR:  relation \"t\" does not exist\nDETAIL:  d\nCONTEXT:  c\nSTATEMENT:  SELECT * FROM t"
	if l := st.logLine(rec, time.Time{}); l.Text != want {
		t.Fatalf("text %q, want %q", l.Text, want)
	}
}
