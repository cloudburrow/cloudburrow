package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/admin"
	"github.com/cloudburrow/cloudburrow/internal/authplatform"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
)

// TestOAuthSignInLinkNeedsTheAdminToken (#3399): the control port's POST
// /admin/oauth/signin mints a sign-in link only for a caller holding the
// instance's admin token; the link, opened once on the metadata server's
// authorization endpoint, signs that browser in, and a second open does not.
func TestOAuthSignInLinkNeedsTheAdminToken(t *testing.T) {
	control := lifecycle.NewControlServer(0, nil)
	api := mountAdmin(control, admin.NewRecorder(10, nil), config.Default(), adminDeps{}, "t0k")
	e := &authplatform.Endpoints{Instance: "demo", User: "dev@example.com"}
	meta := httptest.NewServer(e)
	defer meta.Close()
	metaAddr := strings.TrimPrefix(meta.URL, "http://")
	mountOAuthSignIn(control, api, e, func() string { return metaAddr })
	if err := control.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = control.Stop(context.Background()) })
	post := func(auth string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://"+control.Addr()+oauthSignInPath, nil)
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
			t.Errorf("POST %s with %q = %d %v", oauthSignInPath, auth, code, out)
		}
	}
	code, out := post("Bearer t0k")
	link, _ := out["url"].(string)
	u, err := url.Parse(link)
	if code != http.StatusOK || err != nil || u.Host != metaAddr || u.Path != authplatform.AuthorizePath || u.Query().Get(authplatform.SignInParam) == "" {
		t.Fatalf("POST with the token = %d %v", code, out)
	}
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == authplatform.SessionCookie("demo") {
			cookie = c
		}
	}
	if resp.StatusCode != http.StatusOK || cookie == nil || !cookie.HttpOnly {
		t.Fatalf("opening the link = %d, cookie %v", resp.StatusCode, cookie)
	}
	resp, err = noFollow.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || len(resp.Cookies()) != 0 {
		t.Errorf("opening the link again = %d, cookies %v", resp.StatusCode, resp.Cookies())
	}
}
