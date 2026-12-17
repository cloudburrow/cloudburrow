package bigqueryfront

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// gapHold is an emulator for the tests of #3130: it sends each request on
// to next, but holds the first that match accepts until release is
// closed, after closing entered, and logs each request as "METHOD path"
// or "SQL statement", in the order they reach it.
type gapHold struct {
	next    http.Handler
	match   func(method, path, body string) bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu     sync.Mutex
	log    []string
	heldAt int // the held request's index in log
}

func newGapHold(next http.Handler, match func(method, path, body string) bool) *gapHold {
	return &gapHold{next: next, match: match, entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *gapHold) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	setBody(r, body)
	line := r.Method + " " + r.URL.Path
	if strings.HasSuffix(r.URL.Path, "/queries") {
		var q queryOptions
		if json.Unmarshal(body, &q) == nil {
			line = "SQL " + q.Query
		}
	}
	g.mu.Lock()
	g.log = append(g.log, line)
	at := len(g.log) - 1
	g.mu.Unlock()
	if g.match(r.Method, r.URL.Path, string(body)) {
		first := false
		g.once.Do(func() {
			first = true
			g.mu.Lock()
			g.heldAt = at
			g.mu.Unlock()
			close(g.entered)
		})
		if first {
			<-g.release
		}
	}
	setBody(r, body)
	g.next.ServeHTTP(w, r)
}

func (g *gapHold) logged() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.log...)
}

// sentBefore reports whether a line with the prefix want reached the
// engine before the held request.
func (g *gapHold) sentBefore(want string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, l := range g.log[:g.heldAt] {
		if strings.HasPrefix(l, want) {
			return true
		}
	}
	return false
}

// creates matches the tables.insert of the table id.
func creates(id string) func(method, path, body string) bool {
	return func(method, path, body string) bool {
		return method == http.MethodPost && strings.HasSuffix(path, "/tables") && strings.Contains(body, `"tableId":"`+id+`"`)
	}
}

// runs matches a jobs.query whose statement has the prefix sql.
func runs(sql string) func(method, path, body string) bool {
	return func(method, path, body string) bool {
		return strings.HasSuffix(path, "/queries") && strings.Contains(body, `"query":`+quoteJSON(sql))
	}
}

// quoteJSON is s as a JSON string, without its closing quote: a prefix of
// a statement as a request's body has it.
func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return strings.TrimSuffix(string(b), `"`)
}

// checkSeenWhole (#3130) runs op, a request through h that makes a table
// again, until the engine holds g's request (one after the table was
// deleted or emptied: before, the first line g must have logged before
// it), and then reads read through h: the read must wait until op is
// done, and then be answered want, as in BigQuery, where a reader sees
// the old table or the new one and never one half made.
func checkSeenWhole(t *testing.T, name string, h http.Handler, g *gapHold, op func() <-chan int, before, read string, want int) {
	t.Helper()
	done := op()
	select {
	case <-g.entered:
	case code := <-done:
		t.Fatalf("%s: answered %d before the engine had the step held: %q", name, code, g.logged())
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: the held step never reached the engine: %q", name, g.logged())
	}
	if !g.sentBefore(before) {
		t.Fatalf("%s: %q did not reach the engine before the held step: %q", name, before, g.logged())
	}
	got := serveAsync(h, http.MethodGet, read, "")
	select {
	case code := <-got:
		close(g.release)
		<-done
		t.Fatalf("%s: a read of %s while the table was made again was answered %d, not held until it was whole", name, read, code)
	case <-time.After(300 * time.Millisecond):
	}
	close(g.release)
	if code := <-done; code != http.StatusOK {
		t.Errorf("%s: the request: %d", name, code)
	}
	if code := <-got; code != want {
		t.Errorf("%s: the read of %s after: %d, want %d", name, read, code, want)
	}
}

// uploadAsync is upload in a goroutine.
func uploadAsync(t *testing.T, h http.Handler, job, data string) func() <-chan int {
	return func() <-chan int {
		done := make(chan int, 1)
		go func() { done <- upload(t, h, job, data).Code }()
		return done
	}
}

func asyncRequest(h http.Handler, method, path, body string) func() <-chan int {
	return func() <-chan int { return serveAsync(h, method, path, body) }
}

// TestParquetLoadIsNotSeenHalfDone (#3130): a Parquet load the front
// carries out that makes the table again (WRITE_TRUNCATE with the file's
// schema, ALLOW_FIELD_ADDITION) or empties it first (WRITE_TRUNCATE_DATA)
// is not seen missing or empty by a concurrent read.
func TestParquetLoadIsNotSeenHalfDone(t *testing.T) {
	for _, c := range []struct {
		name, file, extra string
		match             func(method, path, body string) bool
		before            string
	}{
		{"WRITE_TRUNCATE with the file's schema", "ab_required.parquet", `,"writeDisposition":"WRITE_TRUNCATE"`,
			creates("t"), "DELETE " + tablesBase + "t"},
		{"ALLOW_FIELD_ADDITION", "abc.parquet", `,"schemaUpdateOptions":["ALLOW_FIELD_ADDITION"]`,
			creates("t"), "DELETE " + tablesBase + "t"},
		{"WRITE_TRUNCATE_DATA", "upper.parquet", `,"writeDisposition":"WRITE_TRUNCATE_DATA"`,
			runs("INSERT INTO `ds.t`"), "SQL DELETE FROM `ds.t` WHERE TRUE"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGapHold(&tablesEmulator{tables: abcTable("")}, c.match)
			h := Wrap(g)
			checkSeenWhole(t, c.name, h, g, uploadAsync(t, h, parquetJobBody("t", c.extra), string(fixture(t, c.file))),
				c.before, tablesBase+"t", http.StatusOK)
		})
	}
}

// TestAlterTableIsNotSeenHalfDone (#3130): an ALTER TABLE the front
// carries out by making the table again (DROP COLUMN) is not seen
// missing, and one that renames it is not seen under its new name before
// it holds its rows.
func TestAlterTableIsNotSeenHalfDone(t *testing.T) {
	t.Run("DROP COLUMN", func(t *testing.T) {
		g := newGapHold(&tablesEmulator{tables: abcTable("")}, creates("t"))
		h := Wrap(g)
		checkSeenWhole(t, "DROP COLUMN", h, g, asyncRequest(h, "POST", base+"/queries", queryBody("/queries", "ALTER TABLE ds.t DROP COLUMN b")),
			"DELETE "+tablesBase+"t", tablesBase+"t", http.StatusOK)
	})
	t.Run("RENAME TO", func(t *testing.T) {
		g := newGapHold(&tablesEmulator{tables: abcTable("")}, runs("INSERT INTO `ds.u`"))
		h := Wrap(g)
		checkSeenWhole(t, "RENAME TO", h, g, asyncRequest(h, "POST", base+"/queries", queryBody("/queries", "ALTER TABLE ds.t RENAME TO u")),
			"POST "+base+"/datasets/ds/tables", tablesBase+"u", http.StatusOK)
	})
}

// TestAddColumnsIsNotSeenHalfDone (#3130): tables.patch that adds a
// column, which the front carries out by making the table again, is not
// seen missing.
func TestAddColumnsIsNotSeenHalfDone(t *testing.T) {
	g := newGapHold(&tablesEmulator{tables: abcTable("")}, creates("t"))
	h := Wrap(g)
	patch := `{"schema":{"fields":[{"name":"a","type":"INTEGER"},{"name":"b","type":"STRING"},{"name":"c","type":"BOOLEAN"}]}}`
	checkSeenWhole(t, "tables.patch", h, g, asyncRequest(h, "PATCH", tablesBase+"t", patch),
		"DELETE "+tablesBase+"t", tablesBase+"t", http.StatusOK)
}

// TestQueryWriteIsNotSeenHalfDone (#3130): a query job's WRITE_TRUNCATE
// with the result's columns, which the front carries out by making the
// table again, and WRITE_TRUNCATE_DATA with ALLOW_FIELD_ADDITION, which
// makes it again with the new columns and then writes its rows, are not
// seen missing or empty by a concurrent read.
func TestQueryWriteIsNotSeenHalfDone(t *testing.T) {
	const same = `[{"name":"a","type":"INTEGER"},{"name":"b","type":"STRING"}]`
	for _, c := range []struct {
		name, write, table, result, opts string
		match                            func(method, path, body string) bool
		before                           string
	}{
		{"WRITE_TRUNCATE, other columns", "WRITE_TRUNCATE", same, `[{"name":"z","type":"FLOAT"}]`, "",
			creates("t"), "DELETE " + tablesBase + "t"},
		{"WRITE_TRUNCATE_DATA, ALLOW_FIELD_ADDITION", "WRITE_TRUNCATE_DATA", `[{"name":"a","type":"INTEGER"}]`, same,
			`,"schemaUpdateOptions":["ALLOW_FIELD_ADDITION"]`, runs("DELETE FROM `ds.t`"), "POST " + base + "/datasets/ds/tables"},
	} {
		t.Run(c.name, func(t *testing.T) {
			emu := &writeEmulator{result: c.result, tables: map[string]*writeTable{"t": {schema: json.RawMessage(`{"fields":` + c.table + `}`),
				rows: []string{"old"}, description: "kept"}}}
			g := newGapHold(emu, c.match)
			h := Wrap(g)
			job := `{"jobReference":{"projectId":"p","jobId":"j1"},"configuration":{"query":{"query":"SELECT 1 AS a",` +
				`"useLegacySql":false,"destinationTable":{"projectId":"p","datasetId":"ds","tableId":"t"},"writeDisposition":"` +
				c.write + `"` + c.opts + `}}}`
			checkSeenWhole(t, c.name, h, g, asyncRequest(h, "POST", base+"/jobs", job), c.before, tablesBase+"t", http.StatusOK)
		})
	}
}

// TestMaterializedViewReplaceIsNotSeenHalfDone (#3130): CREATE OR REPLACE
// MATERIALIZED VIEW of one that exists, which the front carries out by
// deleting it and making it again, is not seen missing.
func TestMaterializedViewReplaceIsNotSeenHalfDone(t *testing.T) {
	tables := abcTable("")
	tables["mv"] = map[string]any{"type": "MATERIALIZED_VIEW", "tableReference": map[string]any{"projectId": "p", "datasetId": "ds", "tableId": "mv"}}
	g := newGapHold(&tablesEmulator{tables: tables}, creates("mv"))
	h := Wrap(g)
	checkSeenWhole(t, "CREATE OR REPLACE MATERIALIZED VIEW", h, g, asyncRequest(h, "POST", base+"/queries",
		queryBody("/queries", "CREATE OR REPLACE MATERIALIZED VIEW ds.mv AS SELECT a, COUNT(*) AS n FROM ds.t GROUP BY a")),
		"DELETE "+tablesBase+"mv", tablesBase+"mv", http.StatusOK)
}

// TestObjectTableReplaceIsNotSeenHalfDone (#3130): CREATE OR REPLACE
// EXTERNAL TABLE of an object table, which the front carries out by
// deleting the table, making it again and reading its objects into it, is
// not seen missing or empty.
func TestObjectTableReplaceIsNotSeenHalfDone(t *testing.T) {
	everyone := map[string]any{"bindings": []map[string]any{{"role": "roles/owner", "members": []string{"allUsers"}}}}
	rm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
			writeJSON(w, http.StatusOK, everyone)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	}))
	defer rm.Close()
	gcs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/iam"):
			writeJSON(w, http.StatusOK, everyone)
		case strings.HasSuffix(r.URL.Path, "/o"):
			writeJSON(w, http.StatusOK, map[string]any{"items": []map[string]any{{"bucket": "b", "name": "x.png", "generation": "1",
				"size": "3", "contentType": "image/png", "updated": "2026-12-01T00:00:00Z"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gcs.Close()

	tables := abcTable("")
	tables["ot"] = map[string]any{"type": "EXTERNAL", "tableReference": map[string]any{"projectId": "p", "datasetId": "ds", "tableId": "ot"}}
	g := newGapHold(&tablesEmulator{tables: tables}, runs("INSERT INTO `ds.ot`"))
	gate := &replaceGate{}
	storage := newStorageReader(gcs.URL)
	f := front{next: gate.engine(g), base: base, storage: storage, resourceManager: rm.URL,
		numbers: &projectNumbers{byID: map[string]int64{"p": 42}}, objects: &objectTables{storage: storage},
		connections: &bqConnections{conns: map[string]*bqConnection{connKey("42", "us", "c"): {Project: "42", Location: "us", ID: "c",
			Fields: map[string]json.RawMessage{"cloudResource": json.RawMessage(`{"serviceAccountId":"sa@example.com"}`)}}}},
		settings: &projectOptions{}, buffers: &streamBuffers{}, tables: &tableSettings{}}
	spec, ok := parseObjectTableDDL("CREATE OR REPLACE EXTERNAL TABLE `ds.ot` WITH CONNECTION `p.us.c` OPTIONS(" +
		"object_metadata = 'SIMPLE', uris = ['gs://b/*'])")
	if !ok {
		t.Fatal("the statement was not read as an object table's")
	}
	r := httptest.NewRequest("POST", base+"/queries", nil)
	r = r.WithContext(context.WithValue(r.Context(), replaceGateKey{}, gate))
	type made struct {
		op   string
		code int
		msg  string
	}
	result := make(chan made, 1)
	go func() {
		op, _, code, msg := f.createObjectTable(r, "ds", "ot", spec)
		result <- made{op, code, msg}
	}()
	done := make(chan int, 1)
	go func() {
		m := <-result
		if m.op != "REPLACE" || m.code != 0 {
			t.Errorf("CREATE OR REPLACE of the object table: %q %d %s", m.op, m.code, m.msg)
		}
		done <- http.StatusOK
	}()
	checkSeenWhole(t, "CREATE OR REPLACE EXTERNAL TABLE", gate.engine(g), g, func() <-chan int { return done },
		"DELETE "+tablesBase+"ot", tablesBase+"ot", http.StatusOK)
}

// TestAutodetectRemakeIsNotSeenHalfDone (#3130): the table a load with
// autodetect made, which the front makes again with its FLOAT columns
// FLOAT64 (floattype.go) or its columns renamed to the load's
// columnNameCharacterMap (charmap.go), is not seen missing once the
// engine has made it.
func TestAutodetectRemakeIsNotSeenHalfDone(t *testing.T) {
	for _, c := range []struct{ name, detected, format, extra string }{
		{"FLOAT made FLOAT64", `{"fields":[{"mode":"NULLABLE","name":"f","type":"FLOAT"},{"mode":"NULLABLE","name":"n","type":"STRING"}]}`,
			"AVRO", ""},
		{"columnNameCharacterMap V2", `{"fields":[{"name":"a b!","type":"INTEGER"},{"name":"c","type":"STRING"}]}`,
			"CSV", `,"columnNameCharacterMap":"V2"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newStateEmulator()
			e.datasets["ds"] = true
			e.datasets[resultsDataset] = true // scratch tables (scratch.go)
			e.detected, e.loaded = c.detected, 3
			g := newGapHold(e, creates("ad"))
			h := Wrap(g)
			job := `{"jobReference":{"projectId":"p","jobId":"l1"},"configuration":{"load":{"sourceFormat":"` + c.format +
				`","autodetect":true,"destinationTable":{"projectId":"p","datasetId":"ds","tableId":"ad"}` + c.extra + `}}}`
			checkSeenWhole(t, c.name, h, g, asyncRequest(h, "POST", base+"/jobs", job), "DELETE "+tablesBase+"ad", tablesBase+"ad",
				http.StatusOK)
		})
	}
}

// TestReplaceGateHoldIsReentrant (#3130): a request that holds the gate
// takes it again at once, and the inner release leaves the window to the
// outer one.
func TestReplaceGateHoldIsReentrant(t *testing.T) {
	defer func(r time.Duration) { replaceReaderWait = r }(replaceReaderWait)
	replaceReaderWait = 200 * time.Millisecond
	g := &replaceGate{}
	r := httptest.NewRequest("GET", "/", nil)
	held, release := g.hold(r)
	inner := make(chan *http.Request, 1)
	go func() {
		again, rel := g.hold(held)
		rel()
		inner <- again
	}()
	select {
	case again := <-inner:
		if again != held {
			t.Error("the inner hold changed the request")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request that holds the gate waited for itself")
	}
	start := time.Now()
	g.pass(r.Context())()
	if d := time.Since(start); d < replaceReaderWait {
		t.Errorf("another request passed %v after the inner release, while the outer hold still held the gate", d)
	}
	release()
}
