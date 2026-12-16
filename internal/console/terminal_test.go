package console

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// fakeTerminal is a Terminal whose shell echoes what is typed, so the
// bridge can be tested without a cluster.
type fakeTerminal struct {
	prepareErr error
	// reports, when set, are what Prepare reports in place of its one line.
	reports []TerminalProgress
	mu      sync.Mutex
	opened  []*fakeShell
}

func (f *fakeTerminal) Prepare(_ context.Context, progress func(TerminalProgress)) error {
	if f.reports == nil {
		progress(TerminalProgress{Message: "Creating the terminal pod"})
	}
	for _, r := range f.reports {
		progress(r)
	}
	return f.prepareErr
}

func (f *fakeTerminal) Open(project string, cols, rows uint16) (TerminalSession, error) {
	r, w := io.Pipe()
	sh := &fakeShell{project: project, cols: cols, rows: rows, out: r, in: w}
	f.mu.Lock()
	f.opened = append(f.opened, sh)
	f.mu.Unlock()
	go func() { _, _ = io.WriteString(w, "cloudburrow ("+project+")$ ") }()
	return sh, nil
}

func (f *fakeTerminal) shells() []*fakeShell {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fakeShell(nil), f.opened...)
}

type fakeShell struct {
	mu         sync.Mutex
	project    string
	cols, rows uint16
	projects   []string
	out        *io.PipeReader
	in         *io.PipeWriter
	closed     bool
}

func (s *fakeShell) Read(b []byte) (int, error) { return s.out.Read(b) }

// Write echoes each line back as the shell's output; "exit" ends the shell.
func (s *fakeShell) Write(b []byte) (int, error) {
	if strings.TrimSpace(string(b)) == "exit" {
		_ = s.in.Close()
		return len(b), nil
	}
	go func() { _, _ = io.WriteString(s.in, "echo:"+string(b)) }()
	return len(b), nil
}

func (s *fakeShell) Resize(cols, rows uint16) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cols, s.rows = cols, rows
	return nil
}

func (s *fakeShell) SetProject(_ context.Context, project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.projects = append(s.projects, project)
	return nil
}

func (s *fakeShell) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.in.Close()
	return nil
}

func (s *fakeShell) size() (uint16, uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cols, s.rows
}

func serveTerminal(t *testing.T, term Terminal) *httptest.Server {
	t.Helper()
	s := New("127.0.0.1:0", nil)
	if term != nil {
		s.SetTerminal(term)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		srv.Close()
		_ = s.Stop(context.Background())
	})
	return srv
}

// dial opens the terminal socket as the console's own page would.
func dial(t *testing.T, srv *httptest.Server, query string) *websocket.Conn {
	t.Helper()
	cfg, err := websocket.NewConfig("ws"+strings.TrimPrefix(srv.URL, "http")+"/api/terminal/socket?"+query, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := websocket.DialConfig(cfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	_ = ws.SetDeadline(time.Now().Add(10 * time.Second))
	return ws
}

// next reads frames until one satisfies want, returning the text or bytes
// read on the way.
func next(t *testing.T, ws *websocket.Conn, want func(f frame) bool) frame {
	t.Helper()
	for {
		var f frame
		if err := frameCodec.Receive(ws, &f); err != nil {
			t.Fatalf("receive: %v", err)
		}
		if want(f) {
			return f
		}
	}
}

func control(typ string) func(frame) bool {
	return func(f frame) bool {
		var m terminalMessage
		return f.text && json.Unmarshal(f.data, &m) == nil && m.Type == typ
	}
}

func output(s string) func(frame) bool {
	return func(f frame) bool { return !f.text && strings.Contains(string(f.data), s) }
}

func message(t *testing.T, f frame) terminalMessage {
	t.Helper()
	var m terminalMessage
	if err := json.Unmarshal(f.data, &m); err != nil {
		t.Fatalf("control frame %q: %v", f.data, err)
	}
	return m
}

func upgrade(t *testing.T, srv *httptest.Server, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/terminal/socket", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	for k, v := range headers {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		// The body is the connection now; there is nothing to read to EOF.
		return resp.StatusCode, ""
	}
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The terminal is a shell, so its upgrade is refused to anything but the
// console's own page: a foreign Origin, a missing one, a page on another
// port of this machine, a cross-site fetch, and a rebound Host (#676).
func TestTerminalUpgradeIsRefusedToAnyOtherOriginOrHost(t *testing.T) {
	t.Parallel()
	term := &fakeTerminal{}
	srv := serveTerminal(t, term)
	host := strings.TrimPrefix(srv.URL, "http://")
	for _, c := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"a foreign origin", map[string]string{"Origin": "http://evil.example"}, http.StatusForbidden},
		{"no origin", map[string]string{}, http.StatusForbidden},
		{"another port on loopback", map[string]string{"Origin": "http://127.0.0.1:1"}, http.StatusForbidden},
		{"https spelling of the origin", map[string]string{"Origin": "https://" + host}, http.StatusForbidden},
		{"a null origin", map[string]string{"Origin": "null"}, http.StatusForbidden},
		{"a cross-site fetch", map[string]string{"Origin": srv.URL, "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"a rebound host with a matching origin", map[string]string{
			"Host": "attacker.example:9090", "Origin": "http://attacker.example:9090", "Sec-Fetch-Site": "same-origin"},
			http.StatusMisdirectedRequest},
	} {
		code, body := upgrade(t, srv, c.headers)
		if code != c.want {
			t.Errorf("%s: %d %.200q, want %d", c.name, code, body, c.want)
		}
	}
	if n := len(term.shells()); n != 0 {
		t.Errorf("a refused upgrade opened %d shells", n)
	}
	// The same request from the console's own origin is upgraded.
	if code, _ := upgrade(t, srv, map[string]string{"Origin": srv.URL}); code != http.StatusSwitchingProtocols {
		t.Errorf("the console's own origin = %d, want 101", code)
	}
}

// A connection from off this machine is refused even with the right Origin
// and Host, which --allow-remote would otherwise let through.
func TestTerminalIsRefusedToARemotePeer(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/api/terminal/socket", nil)
	r.Header.Set("Origin", "http://127.0.0.1:9090")
	r.RemoteAddr = "192.168.1.20:51000"
	if why := terminalRefusal(r); !strings.Contains(why, "only to this machine") {
		t.Errorf("a LAN peer: %q, want a refusal", why)
	}
	r.RemoteAddr = "127.0.0.1:51000"
	if why := terminalRefusal(r); why != "" {
		t.Errorf("a loopback peer was refused: %q", why)
	}
}

// A first start's pull reaches the drawer as numbers it can draw a progress
// bar from, one status message per report (#1838): the step, the bytes as
// the node reports them, and the elapsed time in seconds.
func TestTerminalStatusCarriesThePullsProgress(t *testing.T) {
	t.Parallel()
	term := &fakeTerminal{reports: []TerminalProgress{
		{Message: "Creating the terminal pod"},
		{Message: "pulling", Step: "pull", Fetched: 800e6, Total: 1033e6, Elapsed: 20 * time.Second},
		{Message: "unpacking", Step: "unpack", Fetched: 1033e6, Total: 1033e6, Elapsed: 90 * time.Second},
	}}
	srv := serveTerminal(t, term)
	ws := dial(t, srv, "")
	var got []terminalMessage
	for range term.reports {
		got = append(got, message(t, next(t, ws, control("status"))))
	}
	want := []terminalMessage{
		{Type: "status", Message: "Creating the terminal pod"},
		{Type: "status", Message: "pulling", Step: "pull", Fetched: 800e6, Total: 1033e6, Elapsed: 20},
		{Type: "status", Message: "unpacking", Step: "unpack", Fetched: 1033e6, Total: 1033e6, Elapsed: 90},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("status messages = %+v\nwant %+v", got, want)
	}
	if m := message(t, next(t, ws, control("session"))); m.ID == "" {
		t.Errorf("session = %+v; want the shell attached once the pod is ready", m)
	}
}

// Keystrokes reach the shell, its output reaches the browser, and the
// drawer's size and the toolbar's project reach the shell.
func TestTerminalBridgesKeystrokesOutputSizeAndProject(t *testing.T) {
	t.Parallel()
	term := &fakeTerminal{}
	srv := serveTerminal(t, term)
	ws := dial(t, srv, "project=proj-one&cols=132&rows=41")

	if m := message(t, next(t, ws, control("status"))); m.Message != "Creating the terminal pod" {
		t.Errorf("status = %q", m.Message)
	}
	sess := message(t, next(t, ws, control("session")))
	if sess.ID == "" || sess.Project != "proj-one" || sess.Resumed {
		t.Errorf("session = %+v; want a new session in proj-one", sess)
	}
	next(t, ws, output("cloudburrow (proj-one)$ "))
	shells := term.shells()
	if len(shells) != 1 {
		t.Fatalf("opened %d shells, want 1", len(shells))
	}
	if c, r := shells[0].size(); c != 132 || r != 41 {
		t.Errorf("opened at %dx%d, want 132x41", c, r)
	}

	if err := frameCodec.Send(ws, []byte("gcloud storage ls\n")); err != nil {
		t.Fatal(err)
	}
	next(t, ws, output("echo:gcloud storage ls"))

	if err := sendControl(ws, terminalMessage{Type: "resize", Cols: 90, Rows: 20}); err != nil {
		t.Fatal(err)
	}
	if err := sendControl(ws, terminalMessage{Type: "project", Project: "proj-two"}); err != nil {
		t.Fatal(err)
	}
	if m := message(t, next(t, ws, control("project"))); m.Project != "proj-two" || !strings.Contains(m.Message, "switched to proj-two") {
		t.Errorf("project reply = %+v", m)
	}
	if c, r := shells[0].size(); c != 90 || r != 20 {
		t.Errorf("resized to %dx%d, want 90x20", c, r)
	}
	shells[0].mu.Lock()
	projects := shells[0].projects
	shells[0].mu.Unlock()
	if len(projects) != 1 || projects[0] != "proj-two" {
		t.Errorf("the shell was switched to %v, want [proj-two]", projects)
	}
}

// Closing the drawer or reloading detaches rather than ends: reattaching by
// id returns to the same shell, with its recent output replayed.
func TestTerminalReattachKeepsTheSession(t *testing.T) {
	t.Parallel()
	term := &fakeTerminal{}
	srv := serveTerminal(t, term)
	ws := dial(t, srv, "project=proj-one")
	id := message(t, next(t, ws, control("session"))).ID
	if err := frameCodec.Send(ws, []byte("touch kept\n")); err != nil {
		t.Fatal(err)
	}
	next(t, ws, output("echo:touch kept"))
	_ = ws.Close()

	again := dial(t, srv, "project=proj-one&session="+id)
	m := message(t, next(t, again, control("session")))
	if m.ID != id || !m.Resumed {
		t.Errorf("reattach = %+v; want session %s resumed", m, id)
	}
	next(t, again, output("echo:touch kept"))
	if n := len(term.shells()); n != 1 {
		t.Errorf("reattaching opened %d shells, want the one", n)
	}
}

// A shell that ends says so, and its id no longer attaches.
func TestTerminalShellExitIsReported(t *testing.T) {
	t.Parallel()
	term := &fakeTerminal{}
	srv := serveTerminal(t, term)
	ws := dial(t, srv, "")
	id := message(t, next(t, ws, control("session"))).ID
	if err := frameCodec.Send(ws, []byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	if m := message(t, next(t, ws, control("exit"))); m.Message != "the shell has ended" {
		t.Errorf("exit = %q", m.Message)
	}
	again := dial(t, srv, "session="+id)
	if m := message(t, next(t, again, control("session"))); m.ID == id {
		t.Error("an ended session was reattached")
	}
}

// When there is no terminal, or its pod cannot start, the drawer is told
// why instead of being left with a blank terminal.
func TestTerminalUnavailableSaysWhy(t *testing.T) {
	t.Parallel()
	none := serveTerminal(t, nil)
	if m := message(t, next(t, dial(t, none, ""), control("unavailable"))); m.Message != noTerminal {
		t.Errorf("no terminal: %q", m.Message)
	}
	code, body := get(t, none, "/api/terminal", nil)
	if code != http.StatusOK || !strings.Contains(body, `"available":false`) || !strings.Contains(body, "no cluster terminal") {
		t.Errorf("GET /api/terminal = %d %s", code, body)
	}

	broken := serveTerminal(t, &fakeTerminal{prepareErr: errors.New("the terminal pod cannot start (ImagePullBackOff)")})
	m := message(t, next(t, dial(t, broken, ""), control("unavailable")))
	if !strings.Contains(m.Message, "ImagePullBackOff") {
		t.Errorf("a pod that cannot start: %q", m.Message)
	}
	if code, body := get(t, broken, "/api/terminal", nil); !strings.Contains(body, `"available":true`) {
		t.Errorf("GET /api/terminal with a terminal = %d %s", code, body)
	}
}

func (s *fakeShell) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// firstOutput reads up to the first frame of terminal bytes, which on an
// attach is the replay.
func firstOutput(t *testing.T, ws *websocket.Conn) string {
	t.Helper()
	return string(next(t, ws, func(f frame) bool { return !f.text }).data)
}

// The drawer's tabs are separate sessions (#834): input to one tab's shell
// never reaches another's, and each reattach replays only its own shell's
// output.
func TestTerminalTabsAreIndependentSessionsWithTheirOwnReplay(t *testing.T) {
	t.Parallel()
	term := &fakeTerminal{}
	srv := serveTerminal(t, term)
	a := dial(t, srv, "project=proj-one")
	idA := message(t, next(t, a, control("session"))).ID
	b := dial(t, srv, "project=proj-one")
	idB := message(t, next(t, b, control("session"))).ID
	if idA == "" || idA == idB {
		t.Fatalf("two tabs got sessions %q and %q; want two ids", idA, idB)
	}
	if n := len(term.shells()); n != 2 {
		t.Fatalf("two tabs opened %d shells, want 2", n)
	}

	if err := frameCodec.Send(a, []byte("only-in-a\n")); err != nil {
		t.Fatal(err)
	}
	next(t, a, output("echo:only-in-a"))
	if err := frameCodec.Send(b, []byte("only-in-b\n")); err != nil {
		t.Fatal(err)
	}
	// Everything tab b is sent, up to its own echo, is read: a's input,
	// echoed first, would be in it had it reached b's shell.
	next(t, b, func(f frame) bool {
		if strings.Contains(string(f.data), "only-in-a") {
			t.Errorf("tab b received tab a's output: %q", f.data)
		}
		return !f.text && strings.Contains(string(f.data), "echo:only-in-b")
	})

	_ = a.Close()
	_ = b.Close()
	for _, c := range []struct{ id, own, other string }{
		{idA, "echo:only-in-a", "only-in-b"},
		{idB, "echo:only-in-b", "only-in-a"},
	} {
		ws := dial(t, srv, "session="+c.id)
		if m := message(t, next(t, ws, control("session"))); m.ID != c.id || !m.Resumed {
			t.Errorf("reattach %s = %+v", c.id, m)
		}
		replay := firstOutput(t, ws)
		if !strings.Contains(replay, c.own) || strings.Contains(replay, c.other) {
			t.Errorf("session %s replayed %q; want its own output only", c.id, replay)
		}
		_ = ws.Close()
	}

	// An id that names no running shell opens a new one; it never attaches
	// to another tab's.
	guess := dial(t, srv, "session=00000000000000000000000000000000")
	if m := message(t, next(t, guess, control("session"))); m.ID == idA || m.ID == idB || m.Resumed {
		t.Errorf("an unknown id attached to %+v", m)
	}
}

// Closing a tab ends its shell at once, and only its shell.
func TestTerminalClosingATabEndsOnlyItsShell(t *testing.T) {
	t.Parallel()
	term := &fakeTerminal{}
	srv := serveTerminal(t, term)
	a := dial(t, srv, "")
	idA := message(t, next(t, a, control("session"))).ID
	b := dial(t, srv, "")
	message(t, next(t, b, control("session")))
	shells := term.shells()

	if err := sendControl(a, terminalMessage{Type: "close"}); err != nil {
		t.Fatal(err)
	}
	if m := message(t, next(t, a, control("exit"))); m.Message != "the tab was closed" {
		t.Errorf("exit = %q", m.Message)
	}
	if !shells[0].isClosed() {
		t.Error("the closed tab's shell is still running")
	}
	if shells[1].isClosed() {
		t.Error("closing one tab ended the other's shell")
	}
	if err := frameCodec.Send(b, []byte("still here\n")); err != nil {
		t.Fatal(err)
	}
	next(t, b, output("echo:still here"))
	again := dial(t, srv, "session="+idA)
	if m := message(t, next(t, again, control("session"))); m.ID == idA {
		t.Error("a closed tab's session was reattached")
	}
}

// A console keeps at most terminalMaxSessions shells; one more tab is told
// so, and closing a tab makes room.
func TestTerminalTabCapIsEnforced(t *testing.T) {
	t.Parallel()
	term := &fakeTerminal{}
	srv := serveTerminal(t, term)
	var tabs []*websocket.Conn
	for i := 0; i < terminalMaxSessions; i++ {
		ws := dial(t, srv, "")
		message(t, next(t, ws, control("session")))
		tabs = append(tabs, ws)
	}
	over := dial(t, srv, "")
	if m := message(t, next(t, over, control("unavailable"))); m.Message != terminalCapMessage {
		t.Errorf("tab %d: %q, want the cap's message", terminalMaxSessions+1, m.Message)
	}
	if n := len(term.shells()); n != terminalMaxSessions {
		t.Errorf("opened %d shells, want %d", n, terminalMaxSessions)
	}
	// A detached tab still counts: it is kept for its idle timeout.
	_ = tabs[0].Close()
	if m := message(t, next(t, dial(t, srv, ""), control("unavailable"))); m.Message != terminalCapMessage {
		t.Errorf("with a detached tab: %q, want the cap's message", m.Message)
	}
	if err := sendControl(tabs[1], terminalMessage{Type: "close"}); err != nil {
		t.Fatal(err)
	}
	next(t, tabs[1], control("exit"))
	if m := message(t, next(t, dial(t, srv, ""), control("session"))); m.ID == "" {
		t.Errorf("after closing a tab: %+v, want a new session", m)
	}
	code, body := get(t, srv, "/api/terminal", nil)
	if code != http.StatusOK || !strings.Contains(body, `"maxSessions":8`) {
		t.Errorf("GET /api/terminal = %d %s; want the cap", code, body)
	}
}

// A shell prints its prompt as soon as it opens, which can reach the backlog
// before the tab that opened it attaches. That tab still has a new shell, so
// it is not told Resumed; it gets the prompt, and only a later attach by id
// is a resume (#3010). The prompt is made to land first here, which the
// bridge only sometimes does.
func TestTerminalFirstAttachIsNotResumedWhenOutputCameFirst(t *testing.T) {
	t.Parallel()
	shell, err := (&fakeTerminal{}).Open("proj-one", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	ts := &terminalSessions{byID: map[string]*terminalSession{}}
	sess := ts.add(shell, "proj-one")
	t.Cleanup(func() { sess.end("the test ended") })
	deadline := time.Now().Add(10 * time.Second)
	for {
		sess.mu.Lock()
		n := len(sess.backlog)
		sess.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the prompt never reached the backlog")
		}
		time.Sleep(time.Millisecond)
	}

	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		if !sess.attach(ws) {
			return
		}
		defer sess.detach(ws)
		var f frame
		for frameCodec.Receive(ws, &f) == nil {
		}
	}))
	t.Cleanup(srv.Close)
	open := func() *websocket.Conn {
		ws, err := websocket.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), "", srv.URL)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = ws.Close() })
		_ = ws.SetDeadline(time.Now().Add(10 * time.Second))
		return ws
	}

	first := open()
	if m := message(t, next(t, first, control("session"))); m.ID != sess.id || m.Resumed {
		t.Errorf("first attach = %+v; want session %s, not resumed", m, sess.id)
	}
	next(t, first, output("cloudburrow (proj-one)$ "))

	again := open()
	if m := message(t, next(t, again, control("session"))); m.ID != sess.id || !m.Resumed {
		t.Errorf("second attach = %+v; want session %s resumed", m, sess.id)
	}
	next(t, again, output("cloudburrow (proj-one)$ "))
}
