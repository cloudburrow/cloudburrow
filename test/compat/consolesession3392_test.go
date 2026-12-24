//go:build compat

package compat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The console is served only to a browser signed in to the instance
// (#3392): every /api/ call needs the instance's browser session, which a
// one-time link minted through the admin API sets. The suite signs in once,
// as `cloudburrow console` does, and its calls to the console carry the
// session: http.DefaultTransport adds it to every request for the
// console's address (and signs in again if the instance restarted). A test
// that checks a refusal uses a transport of its own.

// consoleSignInHeader marks the console's "not signed in" 401.
const consoleSignInHeader = "X-CloudBurrow-Signin"

// useConsoleSession wraps http.DefaultTransport so requests to the console
// carry the session, when the harness names a console.
func useConsoleSession() {
	raw := os.Getenv(EnvConsole)
	if raw == "" {
		return
	}
	addr := stripScheme(strings.TrimSpace(raw))
	consoleSessions = &consoleSessionTransport{base: http.DefaultTransport, console: addr}
	http.DefaultTransport = consoleSessions
}

// consoleSessions is the suite's console session, or nil when the harness
// names no console.
var consoleSessions *consoleSessionTransport

type consoleSessionTransport struct {
	base    http.RoundTripper
	console string

	mu     sync.Mutex
	cookie *http.Cookie
}

func (c *consoleSessionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != c.console || hasSessionCookie(req) {
		return c.base.RoundTrip(req)
	}
	cookie, err := c.session(false)
	if err != nil {
		return nil, err
	}
	resp, err := c.base.RoundTrip(withCookie(req, cookie))
	if err != nil || resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(consoleSignInHeader) == "" {
		return resp, err
	}
	// The instance restarted (sessions end with up): sign in again, once,
	// when the request can be sent again.
	if req.Body != nil && req.GetBody == nil {
		return resp, nil
	}
	resp.Body.Close()
	if cookie, err = c.session(true); err != nil {
		return nil, err
	}
	r := withCookie(req, cookie)
	if req.GetBody != nil {
		if r.Body, err = req.GetBody(); err != nil {
			return nil, err
		}
	}
	return c.base.RoundTrip(r)
}

func hasSessionCookie(req *http.Request) bool {
	for _, k := range req.Cookies() {
		if strings.HasPrefix(k.Name, "CLOUDBURROW_SID") {
			return true
		}
	}
	return false
}

func withCookie(req *http.Request, cookie *http.Cookie) *http.Request {
	r := req.Clone(req.Context())
	r.AddCookie(cookie)
	return r
}

// session is the suite's console session, signing in when it has none or
// renew is set.
func (c *consoleSessionTransport) session(renew bool) (*http.Cookie, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cookie != nil && !renew {
		return c.cookie, nil
	}
	link, err := mintConsoleSignIn(c.base)
	if err != nil {
		return nil, fmt.Errorf("sign in to the console (#3392): %w", err)
	}
	cookie, err := redeemConsoleSignIn(c.base, link)
	if err != nil {
		return nil, fmt.Errorf("sign in to the console (#3392): %w", err)
	}
	c.cookie = cookie
	return cookie, nil
}

// consoleSessionCookie is the suite's console session cookie, for a
// connection http.DefaultTransport does not carry, such as the terminal's
// WebSocket (#3392).
func consoleSessionCookie(t *testing.T) *http.Cookie {
	t.Helper()
	c := consoleSessions
	if c == nil {
		t.Fatalf("%s is not set: the console session is unknown", EnvConsole)
	}
	cookie, err := c.session(false)
	if err != nil {
		t.Fatal(err)
	}
	return cookie
}

// mintConsoleSignIn asks POST /admin/console/signin, with the admin token,
// for a one-time console sign-in link.
func mintConsoleSignIn(rt http.RoundTripper) (string, error) {
	rawControl := os.Getenv(EnvControl)
	if rawControl == "" {
		return "", fmt.Errorf("%s is not set: no sign-in link can be minted", EnvControl)
	}
	control := stripScheme(strings.TrimSpace(rawControl))
	// The instance's file first, when the suite knows its directory: every
	// `up` makes a new admin token, so after a restart the variable is stale.
	token := ""
	if os.Getenv(EnvCLI) != "" {
		if dir := instanceDirOf(cliArgs()); dir != "" {
			if b, err := os.ReadFile(filepath.Join(dir, "admin-token")); err == nil {
				token = strings.TrimSpace(string(b))
			}
		}
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv(EnvAdminToken))
	}
	if control == "" || token == "" {
		return "", fmt.Errorf("%s and %s are needed to mint a sign-in link", EnvControl, EnvAdminToken)
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+control+"/admin/console/signin", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Transport: rt}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		URL string `json:"url"`
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &out) != nil || out.URL == "" {
		return "", fmt.Errorf("POST /admin/console/signin = %d", resp.StatusCode)
	}
	return out.URL, nil
}

// redeemConsoleSignIn opens link, as a browser does, and is the session
// cookie it sets.
func redeemConsoleSignIn(rt http.RoundTripper, link string) (*http.Cookie, error) {
	noFollow := &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(link)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	for _, k := range resp.Cookies() {
		if strings.HasPrefix(k.Name, "CLOUDBURROW_SID") && k.Value != "" {
			return &http.Cookie{Name: k.Name, Value: k.Value}, nil
		}
	}
	return nil, fmt.Errorf("the sign-in link answered %d and set no session", resp.StatusCode)
}

// instanceDirOf is the state directory --name and --state-dir in flags name,
// or "".
func instanceDirOf(flags []string) string {
	name, dir := "", ""
	for i := 0; i+1 < len(flags); i++ {
		switch flags[i] {
		case "--name":
			name = flags[i+1]
		case "--state-dir":
			dir = flags[i+1]
		}
	}
	if name == "" || dir == "" {
		return ""
	}
	return filepath.Join(dir, name)
}

// consoleCredentialRoutes are the console's routes that answer credential
// material (#3392): the reveal of a secret's payload, the create-key and
// auth-string pages (IAM service account key create, API key string, the
// Memorystore page's Redis AUTH string, HMAC key create, Firestore user
// password create and reset), the connect page and the terminal.
var consoleCredentialRoutes = []struct{ method, path, body string }{
	{"POST", "/api/reveal/secretmanager?project=%s", `{"name":"projects/%s/secrets/s3392/versions/latest"}`},
	{"POST", "/api/actions/iam-service-accounts?project=%s", `{"action":"create-key","names":["sa3392@%s.iam.gserviceaccount.com"]}`},
	{"POST", "/api/studio/serviceusage?project=%s&call=key-string", `{"id":"k3392"}`},
	{"GET", "/api/detail/memorystore?project=%s&name=projects/%[1]s/locations/us-central1/instances/r3392", ""},
	{"POST", "/api/resources/storage-settings?project=%s", `{"serviceAccountEmail":"sa3392@%s.iam.gserviceaccount.com"}`},
	{"POST", "/api/actions/firestore-databases?project=%s", `{"action":"createcreds","names":["(default)"],"values":{"name":"u3392"}}`},
	{"POST", "/api/actions/firestore-databases?project=%s", `{"action":"resetpassword","names":["(default)"],"values":{"name":"u3392"}}`},
	{"GET", "/api/connect", ""},
	{"GET", "/api/terminal/socket", ""},
	{"GET", "/api/services", ""},
}

// TestConsoleCredentialEndpointsNeedTheSession3392 (#3392): a process
// without the browser session (curl, a script: no cookie, no Origin, no
// fetch metadata) is refused every console route that answers credential
// material, 401 with the sign-in header, and gets the sign-in page for a
// page of the console; a guessed sign-in link sets no session, and the
// admin route that mints one refuses a caller without the admin token.
// With the session (the suite's transport) the console answers.
func TestConsoleCredentialEndpointsNeedTheSession3392(t *testing.T) {
	h := New(t)
	addr := consoleAddr(t, h)
	control := stripScheme(h.Endpoint(EnvControl))
	project := h.Project()
	bare := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(c *http.Client, method, u, body string) (*http.Response, string) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = bytes.NewReader([]byte(body))
		}
		req, err := http.NewRequestWithContext(h.Context(), method, u, rd)
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, u, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	fill := func(s string) string {
		if !strings.Contains(s, "%") {
			return s
		}
		return fmt.Sprintf(s, project)
	}
	for _, r := range consoleCredentialRoutes {
		resp, body := do(bare, r.method, "http://"+addr+fill(r.path), fill(r.body))
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(consoleSignInHeader) != "required" || !strings.Contains(body, "cloudburrow console") {
			t.Errorf("tokenless %s %s = %d %s", r.method, r.path, resp.StatusCode, body)
		}
	}
	if resp, body := do(bare, http.MethodGet, "http://"+addr+"/security/secret-manager", ""); resp.StatusCode != http.StatusOK || !strings.Contains(body, `id="console-signin"`) {
		t.Errorf("a console page without the session = %d, not the sign-in page", resp.StatusCode)
	}
	if resp, _ := do(bare, http.MethodGet, "http://"+addr+"/?cloudburrow_signin=guessed", ""); resp.StatusCode != http.StatusBadRequest || len(resp.Cookies()) != 0 {
		t.Errorf("a guessed sign-in link = %d, cookies %v", resp.StatusCode, resp.Cookies())
	}
	for _, auth := range []string{"", "Bearer wrong"} {
		req, _ := http.NewRequestWithContext(h.Context(), http.MethodPost, "http://"+control+"/admin/console/signin", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := bare.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || strings.Contains(string(b), "cloudburrow_signin") {
			t.Errorf("POST /admin/console/signin with %q = %d", auth, resp.StatusCode)
		}
	}
	// With the session, the console answers.
	if code, body := consoleDo(t, addr, http.MethodGet, "/api/services", ""); code != http.StatusOK {
		t.Errorf("/api/services with the session = %d: %s", code, body)
	}
}
