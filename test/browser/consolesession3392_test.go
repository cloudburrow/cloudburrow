//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// The console is served only to a browser signed in to the instance
// (#3392). Each test's Chrome is signed in before its first page, with the
// session a one-time link minted through the admin API sets, as `cloudburrow
// console` does; the suite's own HTTP calls to the console carry the same
// session (http.DefaultTransport adds it, and signs in again if the instance
// restarted). TestConsoleSignInInChrome3392 drives the sign-in itself.

const consoleSignInHeader = "X-CloudBurrow-Signin"

// consoleSessions is the suite's console session, or nil when the suite
// names no console.
var consoleSessions *consoleSessionTransport

func TestMain(m *testing.M) {
	if addr := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(os.Getenv(envConsole)), "http://"), "/"); addr != "" {
		consoleSessions = &consoleSessionTransport{base: http.DefaultTransport, console: addr}
		http.DefaultTransport = consoleSessions
	}
	os.Exit(m.Run())
}

type consoleSessionTransport struct {
	base    http.RoundTripper
	console string
	// token, when set, is the admin token to mint with instead of
	// CLOUDBURROW_TEST_ADMIN_TOKEN: every `up` makes a new one, so a test
	// that restarts the instance (a BYOC move) reads it again.
	token func() string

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
	tok := strings.TrimSpace(os.Getenv(envAdminToken))
	if c.token != nil {
		tok = c.token()
	}
	link, err := mintConsoleSignIn(c.base, tok)
	if err != nil {
		return nil, fmt.Errorf("sign in to the console (#3392): %w", err)
	}
	noFollow := &http.Client{Transport: c.base, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(link)
	if err != nil {
		return nil, fmt.Errorf("sign in to the console (#3392): %w", err)
	}
	resp.Body.Close()
	for _, k := range resp.Cookies() {
		if strings.HasPrefix(k.Name, "CLOUDBURROW_SID") && k.Value != "" {
			c.cookie = &http.Cookie{Name: k.Name, Value: k.Value}
			return c.cookie, nil
		}
	}
	return nil, fmt.Errorf("sign in to the console (#3392): the link answered %d and set no session", resp.StatusCode)
}

// mintConsoleSignIn asks POST /admin/console/signin, with the admin token,
// for a one-time console sign-in link.
func mintConsoleSignIn(rt http.RoundTripper, token string) (string, error) {
	control := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(os.Getenv(envControl)), "http://"), "/")
	if control == "" || token == "" {
		return "", fmt.Errorf("%s and %s are needed to mint a sign-in link", envControl, envAdminToken)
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

// consoleSignInLink mints a one-time console sign-in link for a test.
func consoleSignInLink(t *testing.T) string {
	t.Helper()
	code, body := adminDo(t, http.MethodPost, "/admin/console/signin", "")
	var link struct {
		URL string `json:"url"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &link) != nil || link.URL == "" {
		t.Fatalf("POST /admin/console/signin = %d: %s", code, body)
	}
	return link.URL
}

// signInConsole gives p's Chrome the suite's console session (renewed when
// renew is set, after the instance restarted), when p is on the instance's
// console rather than one the test serves itself.
// useAdminTokenFrom makes the suite's console sign-ins mint with the admin
// token tok answers, read afresh each time (the instance's admin-token file,
// for a test that restarts the instance), until the test ends.
func useAdminTokenFrom(t *testing.T, tok func() string) {
	if consoleSessions == nil {
		return
	}
	consoleSessions.mu.Lock()
	consoleSessions.token = tok
	consoleSessions.mu.Unlock()
	t.Cleanup(func() {
		consoleSessions.mu.Lock()
		consoleSessions.token = nil
		consoleSessions.mu.Unlock()
	})
}

func (p *tab) signInConsole(renew bool) {
	p.t.Helper()
	if consoleSessions == nil || p.origin != "http://"+consoleSessions.console {
		return
	}
	c, err := consoleSessions.session(renew)
	if err != nil {
		p.t.Fatal(err)
	}
	p.run(cmd(network.SetCookie, network.SetCookieParams{Name: c.Name, Value: c.Value, URL: p.origin, Path: "/",
		HTTPOnly: new(true), SameSite: network.CookieSameSiteLax}))
}

// TestConsoleSignInInChrome3392 (#3392): the console opened in a Chrome not
// signed in to the instance is the sign-in page, naming `cloudburrow
// console`, with nothing to submit, and its API answers that Chrome 401;
// once the browser is signed in from another tab (the link `cloudburrow
// console` opens), the page continues by itself to the console, whose own
// calls then succeed, and the link is gone from the address bar.
func TestConsoleSignInInChrome3392(t *testing.T) {
	p := openSignedOut(t)
	p.navigate("/storage/browser")
	p.waitFor(`document.querySelector("#console-signin") !== null`)
	var signInPage bool
	p.eval(`document.querySelector("form") === null && document.querySelector("script") === null && document.querySelector("#console-signin-command").textContent.startsWith("cloudburrow console")`, &signInPage)
	if !signInPage {
		t.Fatal("the signed-out console is not the sign-in page naming `cloudburrow console`, or offers something to submit")
	}
	// What that Chrome's page could call, a process without the session
	// cannot either.
	bare := &http.Client{Transport: &http.Transport{}}
	resp, err := bare.Get(p.origin + "/api/services")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(consoleSignInHeader) != "required" {
		t.Fatalf("/api/services without the session = %d", resp.StatusCode)
	}

	// Signed in from another tab, as `cloudburrow console` opens the link.
	ctx, cancel := chromedp.NewContext(p.ctx)
	var landed string
	if err := chromedp.Do(ctx, chromedp.Navigate(consoleSignInLink(t)), evaluateInto(`location.href`, &landed)); err != nil {
		cancel()
		t.Fatalf("open the sign-in link: %v", err)
	}
	cancel()
	if strings.Contains(landed, "cloudburrow_signin") {
		t.Errorf("the sign-in link stayed in the address bar: %s", landed)
	}

	// The first tab continues by itself, to the real console.
	p.waitFor(`document.querySelector("#console-signin") === null && document.querySelector("main") !== null`)
	var status float64
	p.eval(`fetch("/api/services").then(r => r.status)`, &status, awaitPromise)
	if status != http.StatusOK {
		t.Fatalf("the signed-in page's /api/services = %v", status)
	}
}
