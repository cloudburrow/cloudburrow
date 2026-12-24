//go:build browser

package browser

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// oauthSignInLink mints a one-time link that signs a browser in to the
// instance's OAuth consent screen (#3399), as `cloudburrow signin` does,
// through the admin API with the instance's admin token.
func oauthSignInLink(t *testing.T) string {
	t.Helper()
	code, body := adminDo(t, http.MethodPost, "/admin/oauth/signin", "")
	var link struct {
		URL string `json:"url"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &link) != nil || link.URL == "" {
		t.Fatalf("POST /admin/oauth/signin = %d: %s", code, body)
	}
	return link.URL
}

// signInOAuthElsewhere opens a sign-in link in another tab of p's browser,
// as the developer does by running `cloudburrow signin`, while p stays
// where it is (on the sign-in page, which then continues by itself).
func (p *tab) signInOAuthElsewhere() {
	p.t.Helper()
	ctx, cancel := chromedp.NewContext(p.ctx)
	defer cancel()
	var signedIn bool
	if err := chromedp.Do(ctx, chromedp.Navigate(oauthSignInLink(p.t)),
		evaluateInto(`document.querySelector("#oauth-signed-in") !== null`, &signedIn)); err != nil || !signedIn {
		p.t.Fatalf("the sign-in link did not sign the browser in: %v", err)
	}
}

// TestOAuthConsentInChrome3399 (#3399): an installed app's sign-in
// (a Desktop client, a loopback redirect) opened in Chrome shows the
// sign-in page, with nothing to allow, until the browser is signed in from
// another tab; the page then continues to the consent screen by itself, and
// Chrome's own Allow (a click, with the Origin and fetch metadata Chrome
// sends) brings the browser back to the app's loopback port with a code and
// the state. The same page's form posted by a process without the session
// is refused.
func TestOAuthConsentInChrome3399(t *testing.T) {
	project := uniqueProject(t)
	studio := func(call, body string) map[string]any {
		t.Helper()
		code, out := consoleDo(t, http.MethodPost, "/api/studio/serviceusage?call="+call+"&project="+project, body)
		if code != http.StatusOK {
			t.Fatalf("%s = %d: %s", call, code, out)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(out), &m)
		return m
	}
	studio("oauth-app-set", `{"brand":{"appName":"Browser 3399 app","supportEmail":"dev@example.com","developerEmails":["dev@example.com"],"userType":"INTERNAL"}}`)
	created := studio("oauth-client-create", `{"client":{"name":"desktop 3399","type":"DESKTOP"}}`)
	id := created["client"].(map[string]any)["clientId"].(string)
	t.Cleanup(func() {
		consoleDo(t, http.MethodPost, "/api/studio/serviceusage?call=oauth-client-delete&project="+project, `{"id":"`+id+`"}`)
	})
	// The app's loopback port, as an installed app listens on one.
	got := make(chan url.Values, 1)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.URL.Query():
		default:
		}
		_, _ = io.WriteString(w, "The authentication flow has completed.")
	}))
	defer app.Close()
	link, err := url.Parse(oauthSignInLink(t)) // also tells where the endpoint is
	if err != nil {
		t.Fatal(err)
	}
	authURL := link.Scheme + "://" + link.Host + "/o/oauth2/v2/auth?" + url.Values{"client_id": {id}, "redirect_uri": {app.URL + "/"},
		"response_type": {"code"}, "scope": {"openid email"}, "state": {"chrome-3399"}}.Encode()

	// A Chrome not signed in: the harness signs every other test's Chrome
	// in to the console, whose session the consent screen accepts too
	// (#3392).
	p := openSignedOut(t)
	// The metadata server answers Chrome's own favicon request 403, as it
	// answers any path without Metadata-Flavor.
	p.expected = []string{"/favicon.ico"}
	p.run(chromedp.Navigate(authURL))
	p.waitFor(`document.querySelector("#oauth-signin") !== null`)
	var nothingToAllow bool
	p.eval(`document.querySelector("#oauth-allow") === null && document.querySelector("form") === null && document.body.innerText.includes("cloudburrow signin")`, &nothingToAllow)
	if !nothingToAllow {
		t.Fatal("the sign-in page offers something to submit")
	}
	p.signInOAuthElsewhere()
	p.waitFor(`document.querySelector("#oauth-allow") !== null`)
	var title string
	p.eval(`document.querySelector("#oauth-title").textContent`, &title)
	if !strings.Contains(title, "Browser 3399 app") {
		t.Errorf("the consent screen's title = %q", title)
	}
	var nonce string
	p.eval(`document.querySelector("input[name=nonce]").value`, &nonce)
	// A process holding the page's token but not the browser's session.
	resp, err := http.PostForm(link.Scheme+"://"+link.Host+"/o/oauth2/v2/auth", url.Values{"nonce": {nonce}, "decision": {"allow"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a process's Allow with the page's token = %d", resp.StatusCode)
	}
	p.run(chromedp.Click(chromedp.CSS("#oauth-allow")))
	select {
	case q := <-got:
		if q.Get("code") == "" || q.Get("state") != "chrome-3399" {
			t.Fatalf("the app's loopback port got %v", q)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Chrome's Allow never reached the app's loopback port")
	}
}
