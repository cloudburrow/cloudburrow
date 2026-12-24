package authplatform

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/browsersession"
)

// browserHeaders are what a browser sends when the consent screen's own
// form is submitted by a click: Origin naming the page, and fetch metadata.
var browserHeaders = map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin",
	"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Sec-Fetch-User": "?1"}

// signIn opens a fresh sign-in link in e and is the session cookie's value.
func signIn(t *testing.T, e *Endpoints) string {
	t.Helper()
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, e.SignInPath(), nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="oauth-signed-in"`) {
		t.Fatalf("sign-in link = %d %s", w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookie(e.Instance) {
			if !c.HttpOnly || c.Path != "/o/oauth2/" || c.SameSite != http.SameSiteLaxMode {
				t.Fatalf("session cookie %+v", c)
			}
			return c.Value
		}
	}
	t.Fatal("the sign-in link set no session cookie")
	return ""
}

// consentNonce GETs the consent screen for q as session sid ("" for none)
// and is its form's per-request token.
func consentNonce(t *testing.T, e *Endpoints, q url.Values, sid string) string {
	t.Helper()
	w := get(e, q, sid)
	body := w.Body.String()
	i := strings.Index(body, `name="nonce" value="`)
	if w.Code != 200 || i < 0 {
		t.Fatalf("consent page = %d %s", w.Code, body)
	}
	i += len(`name="nonce" value="`)
	return body[i : i+strings.Index(body[i:], `"`)]
}

func get(e *Endpoints, q url.Values, sid string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, AuthorizePath+"?"+q.Encode(), nil)
	if sid != "" {
		r.AddCookie(&http.Cookie{Name: SessionCookie(e.Instance), Value: sid})
	}
	e.ServeHTTP(w, r)
	return w
}

// submit POSTs the consent form's decision as session sid with headers.
func submit(e *Endpoints, nonce, decision, sid string, headers map[string]string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, AuthorizePath, strings.NewReader(url.Values{"nonce": {nonce}, "decision": {decision}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	if sid != "" {
		r.AddCookie(&http.Cookie{Name: SessionCookie(e.Instance), Value: sid})
	}
	e.ServeHTTP(w, r)
	return w
}

func with(h map[string]string, k, v string) map[string]string {
	out := map[string]string{}
	for a, b := range h {
		out[a] = b
	}
	if v == "" {
		delete(out, k)
	} else {
		out[k] = v
	}
	return out
}

// TestConsentNeedsTheSignedInUsersBrowser (#3399): Google shows its consent
// screen only to the browser signed in as the user, and only that browser's
// Allow issues a code. A caller that is not signed in gets the sign-in page
// (no form, no token); an Allow without the session, from another session,
// from another origin, or not as a browser's own form submission is refused
// with 403 and leaves the request pending; a sign-in link works once.
func TestConsentNeedsTheSignedInUsersBrowser(t *testing.T) {
	s := app(t)
	c, _, err := s.CreateClient("p", Client{Name: "cli", Type: TypeDesktop})
	if err != nil {
		t.Fatal(err)
	}
	var skew time.Duration // how far the sessions' clock is ahead
	e := &Endpoints{Store: s, User: "user@example.com", Instance: "demo",
		Sessions: browsersession.NewWithClock("demo", func() time.Time { return time.Now().Add(skew) })}
	q := url.Values{"client_id": {c.ClientID}, "redirect_uri": {"http://127.0.0.1:53111/"}, "response_type": {"code"}, "scope": {"email"}, "state": {"st"}}

	// Not signed in: the sign-in page, naming the command, with nothing to submit.
	w := get(e, q, "")
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `id="oauth-signin"`) || !strings.Contains(body, "cloudburrow signin --name demo") ||
		strings.Contains(body, "nonce") || strings.Contains(body, "<form") {
		t.Fatalf("signed-out authorize = %d %s", w.Code, body)
	}
	if w := get(e, q, "forged-session"); !strings.Contains(w.Body.String(), `id="oauth-signin"`) {
		t.Fatalf("a made-up session cookie got %s", w.Body.String())
	}

	// A sign-in link signs in once.
	path := e.SignInPath()
	w = httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("sign-in = %d", w.Code)
	}
	w = httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 {
		t.Fatalf("a used sign-in link = %d, cookies %v", w.Code, w.Result().Cookies())
	}
	w = httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AuthorizePath+"?"+SignInParam+"=guessed", nil))
	if w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 {
		t.Fatalf("a made-up sign-in code = %d", w.Code)
	}

	sid := signIn(t, e)
	other := signIn(t, e)
	nonce := consentNonce(t, e, q, sid)
	// Under no-referrer Chrome would post the form with Origin: null, which
	// is refused: the policy must keep Origin on same-origin requests.
	if rp := get(e, q, sid).Header().Get("Referrer-Policy"); rp != "same-origin" {
		t.Errorf("Referrer-Policy = %q", rp)
	}
	refused := []struct {
		name    string
		sid     string
		headers map[string]string
	}{
		{"no session (a process that scraped the page)", "", browserHeaders},
		{"a made-up session", "forged", browserHeaders},
		{"another signed-in session", other, browserHeaders},
		{"no Origin", sid, with(browserHeaders, "Origin", "")},
		{"another origin", sid, with(browserHeaders, "Origin", "http://evil.example")},
		{"a cross-site request", sid, with(browserHeaders, "Sec-Fetch-Site", "cross-site")},
		{"a fetch, not a navigation", sid, with(browserHeaders, "Sec-Fetch-Mode", "cors")},
		{"an iframe", sid, with(browserHeaders, "Sec-Fetch-Dest", "iframe")},
	}
	for _, tc := range refused {
		w := submit(e, nonce, "allow", tc.sid, tc.headers)
		if w.Code != http.StatusForbidden || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "access_denied") {
			t.Errorf("%s: Allow = %d %s", tc.name, w.Code, w.Header().Get("Location"))
		}
	}
	// None of those consumed the request: the user's own click still works.
	w = submit(e, nonce, "allow", sid, browserHeaders)
	loc, _ := url.Parse(w.Header().Get("Location"))
	if w.Code != http.StatusFound || loc.Query().Get("code") == "" || loc.Query().Get("state") != "st" {
		t.Fatalf("the user's Allow = %d %s", w.Code, w.Header().Get("Location"))
	}
	// A token is good once.
	if w := submit(e, nonce, "allow", sid, browserHeaders); w.Code != http.StatusBadRequest {
		t.Errorf("a used consent token = %d", w.Code)
	}
	// Cancel answers access_denied to the app.
	w = submit(e, consentNonce(t, e, q, sid), "deny", sid, browserHeaders)
	if loc, _ := url.Parse(w.Header().Get("Location")); w.Code != http.StatusFound || loc.Query().Get("error") != "access_denied" {
		t.Errorf("Cancel = %d %s", w.Code, w.Header().Get("Location"))
	}
	// A browser without fetch metadata (older ones) is still a browser: Origin decides.
	h := with(with(with(browserHeaders, "Sec-Fetch-Site", ""), "Sec-Fetch-Mode", ""), "Sec-Fetch-Dest", "")
	if w := submit(e, consentNonce(t, e, q, sid), "allow", sid, h); w.Code != http.StatusFound {
		t.Errorf("Allow without fetch metadata = %d", w.Code)
	}
	// An expired session is signed out.
	skew = SessionTTL + time.Second
	if w := get(e, q, sid); !strings.Contains(w.Body.String(), `id="oauth-signin"`) {
		t.Errorf("an expired session got the consent screen")
	}
	// Each instance has its own cookie: cookies are per host, not per port.
	if SessionCookie("demo") == SessionCookie("other") || SessionCookie("a;b=c") != "CLOUDBURROW_SID_abc" {
		t.Errorf("cookie names %q %q", SessionCookie("demo"), SessionCookie("a;b=c"))
	}
}
