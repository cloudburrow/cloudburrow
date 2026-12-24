package console

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/browsersession"
)

// consoleCredentialRoutes are the console's routes that answer credential
// material (#3392): the reveal of a secret's payload, the create-key and
// auth-string pages (IAM service account key create, API key string, Redis
// AUTH string on the Memorystore page, HMAC key create, Firestore user
// password create and reset), the connect page, and the terminal. The
// sign-in is checked ahead of routing, so the list is what a caller would
// try, not what the check knows.
var consoleCredentialRoutes = []struct{ method, path, body string }{
	{"POST", "/api/reveal/secretmanager?project=p", `{"name":"projects/p/secrets/s/versions/latest"}`},
	{"POST", "/api/actions/iam-service-accounts?project=p", `{"action":"create-key","names":["sa@p.iam.gserviceaccount.com"]}`},
	{"POST", "/api/studio/serviceusage?project=p&call=key-string", `{"id":"k"}`},
	{"GET", "/api/detail/memorystore?project=p&name=projects/p/locations/us-central1/instances/r", ""},
	{"POST", "/api/resources/storage-settings?project=p", `{"serviceAccountEmail":"sa@p.iam.gserviceaccount.com"}`},
	{"POST", "/api/actions/firestore-databases?project=p", `{"action":"createcreds","names":["(default)"],"values":{"name":"u"}}`},
	{"POST", "/api/actions/firestore-databases?project=p", `{"action":"resetpassword","names":["(default)"],"values":{"name":"u"}}`},
	{"GET", "/api/connect", ""},
	{"GET", "/api/terminal/socket", ""},
	{"GET", "/api/resources/secretmanager?project=p", ""},
	{"GET", "/api/services", ""},
}

// TestConsoleNeedsTheBrowserSignIn (#3392): with the instance's browser
// sign-in, a caller without the session (curl, a script) is refused every
// /api/ route, the credential routes included, with 401 and the sign-in
// header, and gets the sign-in page, naming the command, for any page; only
// static assets are served. A one-time link signs a browser in once and is
// stripped from the address; the session then reaches the API; a forged
// session does not; a cross-site request is still refused with the session.
func TestConsoleNeedsTheBrowserSignIn(t *testing.T) {
	s := New("127.0.0.1:0", nil)
	st := browsersession.New("demo")
	s.SetSignIn(st)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	bare := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	send := func(c *http.Client, method, path, body string, h map[string]string) (*http.Response, string) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rd)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	for _, r := range consoleCredentialRoutes {
		resp, body := send(bare, r.method, r.path, r.body, nil)
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(SignInHeader) != "required" ||
			!strings.Contains(body, "cloudburrow console --name demo") {
			t.Errorf("tokenless %s %s = %d %q %s", r.method, r.path, resp.StatusCode, resp.Header.Get(SignInHeader), body)
		}
	}
	for _, p := range []string{"/", "/security/secret-manager", "/storage/browser"} {
		resp, body := send(bare, "GET", p, "", nil)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, `id="console-signin"`) ||
			!strings.Contains(body, "cloudburrow console --name demo") || strings.Contains(body, "<script") || strings.Contains(body, "<form") {
			t.Errorf("signed-out page %s = %d %s", p, resp.StatusCode, body)
		}
	}
	if resp, body := send(bare, "GET", "/console.js", "", nil); resp.StatusCode != http.StatusOK || strings.Contains(body, `id="console-signin"`) {
		t.Errorf("a static asset without the session = %d", resp.StatusCode)
	}
	if resp, _ := send(bare, "GET", "/api/services", "", map[string]string{"Cookie": st.Cookie() + "=forged"}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a forged session = %d", resp.StatusCode)
	}
	if resp, body := send(bare, "GET", "/?"+browsersession.Param+"=guessed", "", nil); resp.StatusCode != http.StatusBadRequest ||
		!strings.Contains(body, "expired or was already used") || len(resp.Cookies()) != 0 {
		t.Errorf("a guessed sign-in code = %d %v", resp.StatusCode, resp.Cookies())
	}

	// The link: once, setting the session and leaving the code behind.
	code := st.Mint()
	resp, _ := send(bare, "GET", "/storage/browser?project=p&"+browsersession.Param+"="+code, "", nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/storage/browser?project=p" {
		t.Fatalf("sign-in link = %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	var sid string
	for _, c := range resp.Cookies() {
		if c.Name == st.Cookie() {
			if !c.HttpOnly || c.Path != "/" || c.SameSite != http.SameSiteLaxMode {
				t.Errorf("session cookie %+v", c)
			}
			sid = c.Value
		}
	}
	if sid == "" {
		t.Fatal("the sign-in link set no session")
	}
	if again, _ := send(bare, "GET", "/?"+browsersession.Param+"="+code, "", nil); again.StatusCode != http.StatusBadRequest {
		t.Errorf("a sign-in link opened twice = %d", again.StatusCode)
	}

	// A browser (a cookie jar) signed in by the link reaches the page and the API.
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	if r, body := send(browser, "GET", "/?"+browsersession.Param+"="+st.Mint(), "", nil); r.StatusCode != http.StatusOK || strings.Contains(body, `id="console-signin"`) {
		t.Fatalf("signed-in shell = %d", r.StatusCode)
	}
	if r, body := send(browser, "GET", "/api/services", "", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("signed-in /api/services = %d %s", r.StatusCode, body)
	}
	u, _ := url.Parse(srv.URL)
	if len(jar.Cookies(u)) != 1 {
		t.Fatalf("jar %v", jar.Cookies(u))
	}
	// The session does not lift the cross-site refusal.
	if r, _ := send(browser, "POST", "/api/reveal/secretmanager?project=p", `{}`, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}); r.StatusCode != http.StatusForbidden {
		t.Errorf("a cross-site call with the session = %d", r.StatusCode)
	}
}

// TestConsoleWithoutSignInIsUnchanged: a console not given a sign-in (tests
// that drive the handler, a console without an instance) asks nothing.
func TestConsoleWithoutSignInIsUnchanged(t *testing.T) {
	srv := httptest.NewServer(New("127.0.0.1:0", nil).Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/services")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/services = %d", resp.StatusCode)
	}
	if (&Server{}).SignInURL() != "" {
		t.Error("a console with no sign-in minted a link")
	}
}
