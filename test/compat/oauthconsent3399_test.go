//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
)

// signInBrowser signs the cookie jar of a browser-like client in to the
// instance's OAuth consent screen (#3399), as `cloudburrow signin` does: a
// one-time link minted through the admin API with the instance's admin
// token, opened on the metadata server at meta (host:port). It returns the
// jar's client, which never follows a redirect.
func signInBrowser(t *testing.T, h *Harness, jar http.CookieJar, meta string) *http.Client {
	t.Helper()
	if jar == nil {
		jar, _ = cookiejar.New(nil)
	}
	code, body := adminDo(t, http.MethodPost, "http://"+h.Endpoint(EnvControl)+"/admin/oauth/signin", "", nil)
	var link struct {
		Path string `json:"path"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &link) != nil || link.Path == "" {
		t.Fatalf("POST /admin/oauth/signin = %d: %s", code, body)
	}
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get("http://" + stripScheme(meta) + link.Path)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), `id="oauth-signed-in"`) {
		t.Fatalf("the sign-in link = %d:\n%s", resp.StatusCode, page)
	}
	return c
}

// browserPostForm submits a consent screen's form as a browser does when
// the user clicks: Origin names the page, with fetch metadata.
func browserPostForm(c *http.Client, target string, form url.Values) (*http.Response, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", u.Scheme+"://"+u.Host)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-User", "?1")
	return c.Do(req)
}

// TestOAuthConsentRefusesAProcessWithoutTheUser (#3399): Google shows its
// consent screen to the user signed in to their browser, and only that
// browser's Allow issues a code. Here a process that only reaches the
// authorization endpoint gets the sign-in page, with no form and no token;
// an Allow it posts with a token scraped from a signed-in page but without
// the browser's session, or from another origin, is 403 access_denied and
// issues nothing; the signed-in browser's own Allow still issues the code.
func TestOAuthConsentRefusesAProcessWithoutTheUser(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvControl) // for signInBrowser
	addr := consoleAddr(t, h)
	meta := stripScheme(h.Endpoint(EnvMetadata))
	project := h.Project()
	studio := func(call, body string) map[string]any {
		t.Helper()
		code, out := consoleDo(t, addr, http.MethodPost, "/api/studio/serviceusage?call="+call+"&project="+project, body)
		if code != http.StatusOK {
			t.Fatalf("%s = %d: %s", call, code, out)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(out), &m)
		return m
	}
	studio("oauth-app-set", `{"brand":{"appName":"Compat app","supportEmail":"dev@example.com","developerEmails":["dev@example.com"],"userType":"INTERNAL"}}`)
	created := studio("oauth-client-create", `{"client":{"name":"compat desktop 3399","type":"DESKTOP"}}`)
	id := created["client"].(map[string]any)["clientId"].(string)
	t.Cleanup(func() {
		_, _ = consoleDo(t, addr, http.MethodPost, "/api/studio/serviceusage?call=oauth-client-delete&project="+project, fmt.Sprintf(`{"id":%q}`, id))
	})
	authURL := "http://" + meta + "/o/oauth2/v2/auth?" + url.Values{"client_id": {id}, "redirect_uri": {"http://127.0.0.1:47124/"},
		"response_type": {"code"}, "scope": {"openid email"}, "state": {"s3399"}}.Encode()
	get := func(c *http.Client) (int, string) {
		t.Helper()
		resp, err := c.Get(authURL)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	process := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if code, page := get(process); code != http.StatusOK || !strings.Contains(page, `id="oauth-signin"`) || strings.Contains(page, "nonce") {
		t.Fatalf("a process's authorize = %d:\n%s", code, page)
	}
	browser := signInBrowser(t, h, nil, meta)
	code, page := get(browser)
	i := strings.Index(page, `name="nonce" value="`)
	if code != http.StatusOK || i < 0 || !strings.Contains(page, "Compat app wants to access your account") {
		t.Fatalf("the signed-in browser's consent screen = %d:\n%s", code, page)
	}
	i += len(`name="nonce" value="`)
	nonce := page[i : i+strings.Index(page[i:], `"`)]
	allow := url.Values{"nonce": {nonce}, "decision": {"allow"}}
	target := "http://" + meta + "/o/oauth2/v2/auth"
	for name, post := range map[string]func() (*http.Response, error){
		"the scraped token without the session": func() (*http.Response, error) { return browserPostForm(process, target, allow) },
		"a plain form post with the session":    func() (*http.Response, error) { return browser.PostForm(target, allow) },
		"another origin with the session": func() (*http.Response, error) {
			req, _ := http.NewRequest(http.MethodPost, target, strings.NewReader(allow.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "http://attacker.example")
			return browser.Do(req)
		},
	} {
		resp, err := post()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		// Another origin is refused by every listener's cross-site guard
		// (internal/hostguard) before the endpoint sees it; the others by
		// the endpoint, as access_denied.
		if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Location") != "" ||
			!strings.Contains(string(b), "access_denied") && !strings.Contains(string(b), "cross-site") {
			t.Errorf("%s: Allow = %d %s", name, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	resp, err := browserPostForm(browser, target, allow)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc == nil || loc.Query().Get("code") == "" || loc.Query().Get("state") != "s3399" {
		t.Fatalf("the user's Allow = %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}
