package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/admin"
	"github.com/cloudburrow/cloudburrow/internal/authplatform"
	"github.com/cloudburrow/cloudburrow/internal/browsersession"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
)

// TestConsoleSignInLinkNeedsTheAdminToken (#3392): the console, given the
// instance's browser session as `up` gives it, refuses its API to a caller
// without the session; the control port's POST /admin/console/signin mints
// a sign-in link only for a caller holding the admin token; the link signs a
// browser in once, after which the browser reaches the API. The session is
// the one the OAuth consent screen accepts (#3399), so the same browser is
// signed in there too, and up prints a working link.
func TestConsoleSignInLinkNeedsTheAdminToken(t *testing.T) {
	sessions := browsersession.New("demo")
	srv := console.New("127.0.0.1:0", nil)
	srv.SetSignIn(sessions)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	control := lifecycle.NewControlServer(0, nil)
	api := mountAdmin(control, admin.NewRecorder(10, nil), config.Default(), adminDeps{}, "t0k")
	mountConsoleSignIn(control, api, func() *console.Server { return srv })
	if err := control.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = control.Stop(context.Background()) })

	// Tokenless, the console's API is refused, and no cookie is offered.
	resp, err := http.Get(srv.URL() + "/api/services")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || len(resp.Cookies()) != 0 {
		t.Fatalf("tokenless /api/services = %d, cookies %v", resp.StatusCode, resp.Cookies())
	}

	post := func(auth string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://"+control.Addr()+consoleSignInPath, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	for _, auth := range []string{"", "Bearer wrong"} {
		if code, out := post(auth); code != http.StatusUnauthorized || out["url"] != nil {
			t.Errorf("POST %s with %q = %d %v", consoleSignInPath, auth, code, out)
		}
	}
	code, out := post("Bearer t0k")
	link, _ := out["url"].(string)
	u, err := url.Parse(link)
	if code != http.StatusOK || err != nil || "http://"+u.Host != srv.URL() || u.Query().Get(browsersession.Param) == "" {
		t.Fatalf("POST with the token = %d %v", code, out)
	}

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	resp, err = browser.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || bytes.Contains(b, []byte(`id="console-signin"`)) || resp.Request.URL.RawQuery != "" {
		t.Fatalf("opening the link = %d at %s", resp.StatusCode, resp.Request.URL)
	}
	resp, err = browser.Get(srv.URL() + "/api/services")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("signed-in /api/services = %d", resp.StatusCode)
	}
	// The link works once.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if resp, err = noFollow.Get(link); err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || len(resp.Cookies()) != 0 {
			t.Errorf("opening the link again = %d, cookies %v", resp.StatusCode, resp.Cookies())
		}
	}

	// One sign-in: the consent screen accepts the console's session.
	e := &authplatform.Endpoints{Instance: "demo", Sessions: sessions}
	var sid string
	for _, c := range jar.Cookies(u) {
		if c.Name == authplatform.SessionCookie("demo") {
			sid = c.Value
		}
	}
	if sid == "" || e.Sessions.Session(func() *http.Request {
		r, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/o/oauth2/v2/auth", nil)
		r.AddCookie(&http.Cookie{Name: authplatform.SessionCookie("demo"), Value: sid})
		return r
	}()) != sid {
		t.Error("the consent screen's sessions do not include the console's")
	}

	// up prints a link that works, and the command for later.
	var buf bytes.Buffer
	printConsoleSignIn(&buf, srv, "demo")
	line := buf.String()
	i := strings.Index(line, srv.URL())
	if i < 0 || !strings.Contains(line, "cloudburrow console --name demo") {
		t.Fatalf("up's sign-in lines: %q", line)
	}
	printed := strings.Fields(line[i:])[0]
	jar2, _ := cookiejar.New(nil)
	resp, err = (&http.Client{Jar: jar2}).Get(printed)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(jar2.Cookies(u)) != 1 {
		t.Errorf("up's printed link set no session (%d)", resp.StatusCode)
	}
}
