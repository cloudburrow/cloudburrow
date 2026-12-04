package bigqueryfront

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// panicAnswer is the pinned emulator's answer once its engine's memory has
// passed 2 GiB, as scripts/bigquery-engine-soak.sh measured it (#989).
const panicAnswer = "failed to get projects: googlesqlite: panic runtime error: slice bounds out of range [-2146998320:]\n" +
	"goroutine 5915 [running]:\nruntime/debug.Stack()\n"

// TestEngineGuard (#989): the emulator's answer that its engine has failed
// for good is answered 501 with what happened, and every request after it
// 503 with Retry-After (#1091), which the emulator is not sent; the
// liveness path fails until the emulator has restarted (the watch saw its
// process end and a new one up), and then the guard passes requests on
// again. Other answers, errors included, pass
// through as they were.
func TestEngineGuard(t *testing.T) {
	var broken atomic.Bool
	var sent atomic.Int32
	emu := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		switch {
		case broken.Load():
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, panicAnswer)
		case r.URL.Path == "/bad":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":404,"message":"Not found: Table p:ds.t"}}`)
		case r.URL.Path == "/other-panic":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "googlesqlite: panic runtime error: invalid memory address or nil pointer dereference")
		default:
			_, _ = io.WriteString(w, `{"kind":"bigquery#datasetList"}`)
		}
	})
	proc := newWatchedEmulator(t)
	var ended atomic.Int32
	proc.watch.onRestart(func() { ended.Add(1) })
	g := Guard(emu, proc.watch, t.Logf)
	proc.run()
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}

	if w := get(EngineLivenessPath); w.Code != 200 {
		t.Fatalf("liveness before: %d", w.Code)
	}
	for path, want := range map[string]int{"/ok": 200, "/bad": 404, "/other-panic": 500} {
		w := get(path)
		if w.Code != want || strings.Contains(w.Body.String(), "SQL engine") {
			t.Errorf("%s: %d %s, want %d as the emulator answered", path, w.Code, w.Body, want)
		}
	}
	if w := get("/bad"); !strings.Contains(w.Body.String(), "Not found: Table p:ds.t") {
		t.Errorf("an error passed through as %s", w.Body)
	}

	broken.Store(true)
	w := get("/bigquery/v2/projects/p/queries")
	if w.Code != 501 || !strings.Contains(w.Body.String(), "notImplemented") || !strings.Contains(w.Body.String(), "#989") ||
		strings.Contains(w.Body.String(), "goroutine") || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Errorf("the panic's answer: %d %v %s", w.Code, w.Header(), w.Body)
	}
	n := sent.Load()
	// Until the emulator is back: 503 with Retry-After, which clients
	// retry (#1091).
	if w := get("/bigquery/v2/projects/p/datasets"); w.Code != 503 || sent.Load() != n || w.Header().Get("Retry-After") != "1" ||
		!strings.Contains(w.Body.String(), "backendError") || !strings.Contains(w.Body.String(), "restarting") {
		t.Errorf("after the panic: %d %v %s, sent %d more", w.Code, w.Header(), w.Body, sent.Load()-n)
	}
	if w := get(EngineLivenessPath); w.Code != 503 {
		t.Errorf("liveness after the panic: %d", w.Code)
	}

	// The emulator restarts: its process ends, then a new one listens.
	proc.stop()
	for deadline := time.Now().Add(5 * time.Second); ended.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the watch did not see the emulator's process end")
		}
	}
	if w := get(EngineLivenessPath); w.Code != 503 {
		t.Errorf("liveness while the emulator is down: %d", w.Code)
	}
	broken.Store(false)
	proc.start()
	deadline := time.Now().Add(5 * time.Second)
	for get(EngineLivenessPath).Code != 200 {
		if time.Now().After(deadline) {
			t.Fatal("liveness still failing after the emulator restarted")
		}
		time.Sleep(time.Millisecond)
	}
	if w := get("/ok"); w.Code != 200 {
		t.Errorf("after the restart: %d %s", w.Code, w.Body)
	}
}

// TestEngineGuardWithoutWatch: a guard that cannot watch the emulator
// restart stays failed, rather than send requests to an engine that
// cannot run them.
func TestEngineGuardWithoutWatch(t *testing.T) {
	emu := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, panicAnswer)
	})
	g := Guard(emu, nil, nil)
	for range 2 {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest("POST", "/bigquery/v2/projects/p/queries", nil))
		if w.Code != 501 {
			t.Errorf("%d %s", w.Code, w.Body)
		}
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest("GET", EngineLivenessPath, nil))
	if w.Code != 503 {
		t.Errorf("liveness: %d", w.Code)
	}
}

// watchedEmulator is the emulator's port under the front's watch
// (restart.go): stop ends its process, which closes the connection the
// watch holds, and start has a new process listen, on a new port: a port
// freed by a stop can be taken on a shared host before it is listened on
// again (TestEmulatorWatchNotBeforeFirstUp), so the watch dials whichever
// process is current, and is refused while none is.
type watchedEmulator struct {
	t         *testing.T
	watch     *emulatorWatch
	proc      atomic.Pointer[fakeProcess]
	connected chan struct{}
}

func newWatchedEmulator(t *testing.T) *watchedEmulator {
	e := &watchedEmulator{t: t, watch: newEmulatorWatch("unused:0", t.Logf), connected: make(chan struct{}, 1)}
	e.watch.poll = time.Millisecond
	e.watch.dial = func() (net.Conn, error) {
		p := e.proc.Load()
		if p == nil {
			return nil, errors.New("connection refused")
		}
		c, err := net.DialTimeout("tcp", p.l.Addr().String(), time.Second)
		if err == nil {
			select {
			case e.connected <- struct{}{}:
			default:
			}
		}
		return c, err
	}
	return e
}

// run starts the process and the watch, and returns once the watch has
// seen the emulator up: a process that ends before then has not
// restarted (TestEmulatorWatchNotBeforeFirstUp).
func (e *watchedEmulator) run() {
	e.start()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.watch.run(ctx); close(done) }()
	e.t.Cleanup(func() {
		cancel()
		<-done
		if p := e.proc.Swap(nil); p != nil {
			p.stop()
		}
	})
	select {
	case <-e.connected:
	case <-time.After(5 * time.Second):
		e.t.Fatal("the watch never reached the emulator")
	}
}

func (e *watchedEmulator) start() { e.proc.Store(startProcess(e.t, "127.0.0.1:0")) }

func (e *watchedEmulator) stop() {
	if p := e.proc.Swap(nil); p != nil {
		p.stop()
	}
}

// TestEngineLivenessPathIsTheManifests: the emulator's liveness probe gets
// the path the front serves.
func TestEngineLivenessPathIsTheManifests(t *testing.T) {
	if components.BigQueryEngineLivenessPath != EngineLivenessPath {
		t.Errorf("the manifest probes %s, the front serves %s", components.BigQueryEngineLivenessPath, EngineLivenessPath)
	}
}

// TestEngineGuardPassesLargeErrors: an error answer too long to be the
// panic's is let through whole.
func TestEngineGuardPassesLargeErrors(t *testing.T) {
	big := strings.Repeat("x", maxSniff+10)
	emu := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, big[:100])
		_, _ = io.WriteString(w, big[100:])
	})
	w := httptest.NewRecorder()
	Guard(emu, nil, nil).ServeHTTP(w, httptest.NewRequest("GET", "/x", nil))
	if w.Code != 400 || w.Body.String() != big {
		t.Errorf("%d, %d bytes", w.Code, w.Body.Len())
	}
}

// TestRestartEmulatorPath (#1091): a POST of RestartEmulatorPath does what
// the engine's failure does: the liveness path fails and requests are
// answered 503 with Retry-After until the emulator has restarted; then
// they pass again. It can be asked for again at once.
//
// Each restart here is as quick as a restart can be: the old process
// ends and the new one listens at once. The guard used to poll the port
// to see it close, and missed a quick restart (main CI run 47303490173,
// "restart 3: liveness still failing after the emulator restarted"); it
// now hears of it from the watch, which holds a connection to the
// emulator.
func TestRestartEmulatorPath(t *testing.T) {
	emu := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"kind":"bigquery#datasetList"}`)
	})
	proc := newWatchedEmulator(t)
	g := Guard(emu, proc.watch, t.Logf)
	proc.run()
	do := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	if w := do("GET", RestartEmulatorPath); w.Code != 405 {
		t.Errorf("GET: %d", w.Code)
	}
	for i := range 8 {
		if w := do("POST", RestartEmulatorPath); w.Code != 202 {
			t.Fatalf("restart %d: %d %s", i, w.Code, w.Body)
		}
		if w := do("GET", EngineLivenessPath); w.Code != 503 {
			t.Errorf("restart %d: liveness %d", i, w.Code)
		}
		if w := do("GET", "/bigquery/v2/projects/p/datasets"); w.Code != 503 || w.Header().Get("Retry-After") == "" {
			t.Errorf("restart %d: a request meanwhile: %d %v", i, w.Code, w.Header())
		}
		proc.stop()
		proc.start()
		deadline := time.Now().Add(5 * time.Second)
		for do("GET", EngineLivenessPath).Code != 200 {
			if time.Now().After(deadline) {
				t.Fatalf("restart %d: liveness still failing after the emulator restarted", i)
			}
			time.Sleep(time.Millisecond)
		}
		if w := do("GET", "/bigquery/v2/projects/p/datasets"); w.Code != 200 {
			t.Errorf("restart %d: after it: %d", i, w.Code)
		}
	}
}

// TestProxyAnswersARefusedPort503 (#1091): while the emulator's port
// refuses connections (it is restarting) the front answers 503 with
// Retry-After, which clients retry, rather than 502.
func TestProxyAnswersARefusedPort503(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens there now
	w := httptest.NewRecorder()
	Proxy(addr, t.Logf).ServeHTTP(w, httptest.NewRequest("GET", "/bigquery/v2/projects/p/datasets", nil))
	if w.Code != 503 || w.Header().Get("Retry-After") != "1" || !strings.Contains(w.Body.String(), `"reason":"backendError"`) ||
		!strings.Contains(w.Body.String(), "UNAVAILABLE") {
		t.Errorf("%d %v %s", w.Code, w.Header(), w.Body)
	}
}
