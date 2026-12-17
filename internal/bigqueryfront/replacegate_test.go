package bigqueryfront

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingEmulator is a scriptEmulator safe for concurrent requests that
// holds a query containing block until release is closed, after noting it
// in entered; a held CREATE OR REPLACE TABLE makes the table again, as
// the engine's statement does.
type blockingEmulator struct {
	mu      sync.Mutex
	emu     *scriptEmulator
	block   string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingEmulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	setBody(r, body)
	if b.block != "" && strings.Contains(string(body), b.block) {
		b.once.Do(func() { close(b.entered) })
		<-b.release
		if strings.Contains(string(body), "CREATE OR REPLACE TABLE") {
			b.mu.Lock()
			b.emu.tables[tablesBase+"t"] = `{"type":"TABLE"}`
			b.mu.Unlock()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.emu.ServeHTTP(w, r)
}

func (b *blockingEmulator) logged() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.emu.log...)
}

// serveAsync serves one request through h in a goroutine and sends its
// status on the channel it returns.
func serveAsync(h http.Handler, method, path, body string) <-chan int {
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		done <- w.Code
	}()
	return done
}

// TestReplaceIsNotSeenHalfDone (#3122): while the front carries out a
// lone CREATE OR REPLACE TABLE of an existing table (deleting it, then
// sending the statement), a tables.get or a query of the table waits for
// the new table instead of finding none, and a request already at the
// engine when the replacement begins is answered before the old table is
// deleted: each sees the old table or the new one, as in BigQuery.
func TestReplaceIsNotSeenHalfDone(t *testing.T) {
	// A read that comes while the table is being made waits for it.
	emu := &blockingEmulator{emu: &scriptEmulator{tables: map[string]string{tablesBase + "t": `{"type":"TABLE"}`}},
		block: "CREATE OR REPLACE TABLE ds.t AS SELECT * FROM `" + resultsDataset + ".", entered: make(chan struct{}), release: make(chan struct{})}
	h := Wrap(emu)
	replaced := serveAsync(h, "POST", base+"/queries", queryBody("/queries", "CREATE OR REPLACE TABLE ds.t AS SELECT 2 AS a"))
	select {
	case <-emu.entered:
	case <-time.After(30 * time.Second):
		t.Fatalf("the replacement's statement never reached the engine: %q", emu.logged())
	}
	if log := strings.Join(emu.logged(), "\n"); !strings.Contains(log, "DELETE "+tablesBase+"t") {
		t.Fatalf("the old table was not deleted before the statement: %q", log)
	}
	read := serveAsync(h, "GET", tablesBase+"t", "")
	select {
	case code := <-read:
		t.Fatalf("tables.get between the deletion and the new table was answered %d, not held until the table is there", code)
	case <-time.After(300 * time.Millisecond):
	}
	close(emu.release)
	if code := <-replaced; code != http.StatusOK {
		t.Errorf("the replacement: %d", code)
	}
	if code := <-read; code != http.StatusOK {
		t.Errorf("tables.get after the replacement: %d, want 200", code)
	}

	// A request at the engine when the replacement begins is answered
	// before the table is deleted.
	emu = &blockingEmulator{emu: &scriptEmulator{tables: map[string]string{tablesBase + "t": `{"type":"TABLE"}`}},
		block: "inflight", entered: make(chan struct{}), release: make(chan struct{})}
	h = Wrap(emu)
	inflight := serveAsync(h, "POST", base+"/queries", queryBody("/queries", "SELECT 'inflight' AS a"))
	select {
	case <-emu.entered:
	case <-time.After(30 * time.Second):
		t.Fatalf("the query never reached the engine: %q", emu.logged())
	}
	replaced = serveAsync(h, "POST", base+"/queries", queryBody("/queries", "CREATE OR REPLACE TABLE ds.t AS SELECT 2 AS a"))
	time.Sleep(300 * time.Millisecond)
	for _, l := range emu.logged() {
		if strings.HasPrefix(l, "DELETE "+tablesBase+"t") {
			t.Fatalf("the table was deleted while a query was at the engine: %q", emu.logged())
		}
	}
	close(emu.release)
	if code := <-inflight; code != http.StatusOK {
		t.Errorf("the query: %d", code)
	}
	if code := <-replaced; code != http.StatusOK {
		t.Errorf("the replacement: %d", code)
	}
	if log := strings.Join(emu.logged(), "\n"); !strings.Contains(log, "DELETE "+tablesBase+"t") {
		t.Errorf("the replacement did not go on after the query: %q", log)
	}
}

// TestReplaceGateBounds (#3122): the gate only delays: a request waits at
// most replaceReaderWait for a replacement, a replacement at most
// replaceDrainWait for the requests in flight, and a replacement's own
// requests pass while it holds the gate.
func TestReplaceGateBounds(t *testing.T) {
	defer func(r, d time.Duration) { replaceReaderWait, replaceDrainWait = r, d }(replaceReaderWait, replaceDrainWait)
	replaceReaderWait, replaceDrainWait = 100*time.Millisecond, 100*time.Millisecond
	g := &replaceGate{}
	r := httptest.NewRequest("GET", "/", nil)

	done := g.pass(r.Context()) // a request in flight that never ends in time
	start := time.Now()
	held, release := g.hold(r)
	if d := time.Since(start); d < replaceDrainWait || d > 10*time.Second {
		t.Errorf("hold waited %v for the request in flight, want about %v", d, replaceDrainWait)
	}
	own := time.Now()
	g.pass(held.Context())()
	if d := time.Since(own); d > 50*time.Millisecond {
		t.Errorf("the replacement's own request waited %v", d)
	}
	other := time.Now()
	g.pass(r.Context())()
	if d := time.Since(other); d < replaceReaderWait || d > 10*time.Second {
		t.Errorf("another request waited %v for the replacement, want about %v", d, replaceReaderWait)
	}
	release()
	done()
	after := time.Now()
	g.pass(r.Context())()
	if d := time.Since(after); d > 50*time.Millisecond {
		t.Errorf("a request after the replacement waited %v", d)
	}
	var nilGate *replaceGate
	nilGate.pass(r.Context())()
	_, rel := nilGate.hold(r)
	rel()
}
