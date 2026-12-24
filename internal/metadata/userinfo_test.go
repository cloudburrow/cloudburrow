package metadata

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestUserinfo (#2279): /v1/userinfo answers as Google's OpenID Connect
// userinfo endpoint does, without the Metadata-Flavor header: a token this
// instance minted, by the Authorization header or an access_token
// parameter, GET or POST, is its account's sub, email and email_verified;
// the instance's own token is the instance's account; a token without the
// email scope is sub alone; an unknown token, none, or "owner", which no
// API accepts since #3413, is 401 invalid_token.
func TestUserinfo(t *testing.T) {
	creds, err := LoadOrCreate(t.TempDir(), "p", "http://127.0.0.1/token")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewServer(creds, "p", "127.0.0.1", 0).Handler())
	defer srv.Close()
	other := "sa@p.iam.gserviceaccount.com"
	minted := creds.MintAccessTokenFor(other, time.Hour)
	noEmail := creds.MintAccessTokenScoped(other, []string{"https://www.googleapis.com/auth/cloud-platform"}, time.Hour)
	withEmail := creds.MintAccessTokenScoped(other, []string{"openid", "email"}, time.Hour)

	call := func(method, tok, form string) (int, http.Header, map[string]any) {
		t.Helper()
		var body io.Reader
		u := srv.URL + UserinfoPath + "?alt=json"
		if form != "" && method == http.MethodGet {
			u += "&" + form
		} else if form != "" {
			body = strings.NewReader(form)
		}
		req, _ := http.NewRequest(method, u, body)
		if form != "" && method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, resp.Header, m
	}
	digits := regexp.MustCompile(`^1[0-9]{20}$`)
	for _, c := range []struct {
		name, method, tok, form string
		email                   string // "" for none
	}{
		{"instance", http.MethodGet, creds.MintOwnerAccessToken(time.Hour), "", creds.Email},
		{"minted", http.MethodGet, minted, "", other},
		{"access_token parameter", http.MethodGet, "", "access_token=" + url.QueryEscape(minted), other},
		{"POST form", http.MethodPost, "", "access_token=" + url.QueryEscape(minted), other},
		{"email scope", http.MethodGet, withEmail, "", other},
		{"no email scope", http.MethodGet, noEmail, "", ""},
	} {
		code, h, m := call(c.method, c.tok, c.form)
		if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
			t.Errorf("%s: %d %s %v", c.name, code, h.Get("Content-Type"), m)
			continue
		}
		sub, _ := m["sub"].(string)
		if !digits.MatchString(sub) {
			t.Errorf("%s: sub %q is not a 21-digit unique ID", c.name, sub)
		}
		if c.email == "" {
			if len(m) != 1 {
				t.Errorf("%s: %v, want sub alone", c.name, m)
			}
			continue
		}
		if m["email"] != c.email || m["email_verified"] != true || len(m) != 3 {
			t.Errorf("%s: %v, want sub, email %s and email_verified", c.name, m, c.email)
		}
	}
	_, _, a := call(http.MethodGet, minted, "")
	_, _, b := call(http.MethodGet, withEmail, "")
	if a["sub"] != b["sub"] {
		t.Errorf("one account's sub differs between tokens: %v %v", a["sub"], b["sub"])
	}
	for _, tok := range []string{"", "cbl_notminted", "owner"} {
		code, h, m := call(http.MethodGet, tok, "")
		if code != http.StatusUnauthorized || m["error"] != "invalid_request" || m["error_description"] != "Invalid Credentials" ||
			!strings.Contains(h.Get("WWW-Authenticate"), `error="invalid_token"`) {
			t.Errorf("token %q: %d %v %q, want 401 invalid_request Invalid Credentials", tok, code, m, h.Get("WWW-Authenticate"))
		}
	}
	if code, _, _ := call(http.MethodDelete, minted, ""); code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE: %d, want 405", code)
	}
}
