package run

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/registry"
)

// TestPackageFormatsNeedACredential (#3413): Artifact Registry's package
// formats take an instance-issued credential as Bearer, or as Basic with
// oauth2accesstoken (or a helper's username) and the token, or _json_key
// and a key the instance holds; a request with none is served only a read
// of a repository allUsers may read, else Google's 401 with a Basic
// challenge pip, Maven and the others act on. Writes always need one.
func TestPackageFormatsNeedACredential(t *testing.T) {
	const repo = "projects/p/locations/us/repositories/r"
	public := false
	UseAnonymousHolds(func(_ context.Context, service, permission, resource string) bool {
		return public && service == arService && permission == registry.PermissionDownload && resource == repo
	})
	defer UseAnonymousHolds(nil)
	prev := registryAuth.Load()
	UseRegistryAuth(&registry.Auth{Login: func(user, password string) (string, error) {
		if registry.IsAccessTokenUser(user) {
			return "", registry.ErrUnauthenticated
		}
		if key, ok := registry.KeyCredential(user, password); ok && string(key) == `{"held":true}` {
			return "minted", nil
		}
		return "", registry.ErrUnauthenticated
	}})
	defer UseRegistryAuth(prev)

	check := func(method, auth, query string) (bool, *httptest.ResponseRecorder) {
		r := httptest.NewRequest(method, "/us-python.pkg.dev/p/r/simple/"+query, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		return packageAllowed(w, r, repo), w
	}
	basic := func(u, p string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(u+":"+p)) }

	for _, tc := range []struct {
		name, method, auth, query string
		want                      bool
	}{
		{"bearer", http.MethodGet, apiauthtest.Bearer(), "", true},
		{"access_token parameter", http.MethodGet, "", "?access_token=" + apiauthtest.Token(), true},
		{"oauth2accesstoken", http.MethodGet, basic("oauth2accesstoken", apiauthtest.Token()), "", true},
		{"a helper's username", http.MethodPost, basic("_dcgcloud_token", apiauthtest.Token()), "", true},
		{"_json_key", http.MethodPost, basic("_json_key", `{"held":true}`), "", true},
		{"_json_key_base64", http.MethodGet, basic("_json_key_base64", base64.StdEncoding.EncodeToString([]byte(`{"held":true}`))), "", true},
		{"a key not held", http.MethodGet, basic("_json_key", `{"held":false}`), "", false},
		{"a token not issued", http.MethodGet, basic("oauth2accesstoken", "not-issued"), "", false},
		{"a bearer not issued", http.MethodGet, "Bearer not-issued", "", false},
		{"none", http.MethodGet, "", "", false},
		{"none, a write", http.MethodPost, "", "", false},
	} {
		got, w := check(tc.method, tc.auth, tc.query)
		if got != tc.want {
			t.Errorf("%s: allowed = %v (%d); want %v", tc.name, got, w.Code, tc.want)
		}
		if !got {
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s: refused with %d; want 401", tc.name, w.Code)
			}
			if ch := w.Header().Values("WWW-Authenticate"); len(ch) == 0 || !strings.HasPrefix(ch[0], "Basic ") {
				t.Errorf("%s: challenge %q; want Basic first", tc.name, ch)
			}
			wantMsg := "missing required authentication credential"
			if tc.auth != "" || tc.query != "" {
				wantMsg = "invalid authentication credentials"
			}
			if !strings.Contains(w.Body.String(), wantMsg) {
				t.Errorf("%s: body %s; want %q", tc.name, w.Body, wantMsg)
			}
		}
	}

	// A public repository: allUsers reads, never writes, and a
	// credential that is not issued is still refused.
	public = true
	if ok, w := check(http.MethodGet, "", ""); !ok {
		t.Errorf("an anonymous read of a public repository = %d; want served", w.Code)
	}
	if ok, w := check(http.MethodHead, "", ""); !ok {
		t.Errorf("an anonymous HEAD of a public repository = %d; want served", w.Code)
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if ok, w := check(m, "", ""); ok || w.Code != http.StatusUnauthorized {
			t.Errorf("an anonymous %s to a public repository = %v %d; want 401", m, ok, w.Code)
		}
	}
	if ok, _ := check(http.MethodGet, "Bearer not-issued", ""); ok {
		t.Error("a credential not issued read a public repository")
	}
	// A repository the instance does not hold is never public.
	r := httptest.NewRequest(http.MethodGet, "/us-python.pkg.dev/p/nope/simple/", nil)
	if packageAllowed(httptest.NewRecorder(), r, "") {
		t.Error("an anonymous read of a repository not held was allowed")
	}
}

// TestSourceManagerGitNeedsACredential (#3413): a Secure Source Manager
// git request takes an issued credential (Bearer through git's
// http.extraHeader, Basic with the token as the password, or a Developer
// Connect link token); with none, a fetch of a repository allUsers may
// fetch is served, and nothing else.
func TestSourceManagerGitNeedsACredential(t *testing.T) {
	const repo = "projects/p/locations/us-central1/repositories/r"
	public := false
	UseAnonymousHolds(func(_ context.Context, service, permission, resource string) bool {
		return public && service == ssmService && permission == ssmFetchPermission && resource == repo
	})
	defer UseAnonymousHolds(nil)
	dcTokens.mu.Lock()
	dcTokens.m[dcTokenPrefix+"test3413"] = dcToken{repo: repo, account: "a@example.com"}
	dcTokens.mu.Unlock()
	defer func() {
		dcTokens.mu.Lock()
		delete(dcTokens.m, dcTokenPrefix+"test3413")
		dcTokens.mu.Unlock()
	}()
	base := ssmGitPrefix + "p/us-central1/r.git"
	check := func(method, path, auth string) (bool, int, []string) {
		r := httptest.NewRequest(method, path, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		ok := gitAllowed(w, r, repo)
		return ok, w.Code, w.Header().Values("WWW-Authenticate")
	}
	refs := base + "/info/refs?service=git-upload-pack"
	pushRefs := base + "/info/refs?service=git-receive-pack"
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2accesstoken:"+apiauthtest.Token()))
	for _, auth := range []string{apiauthtest.Bearer(), basic, "Bearer " + dcTokenPrefix + "test3413"} {
		if ok, code, _ := check(http.MethodGet, refs, auth); !ok {
			t.Errorf("a fetch with %.20q… = %d; want served", auth, code)
		}
	}
	for _, path := range []string{refs, pushRefs} {
		ok, code, ch := check(http.MethodGet, path, "")
		if ok || code != http.StatusUnauthorized || len(ch) == 0 || !strings.HasPrefix(ch[0], `Basic realm="Secure Source Manager"`) {
			t.Errorf("tokenless %s = %v %d %q; want 401 with a Basic challenge", path, ok, code, ch)
		}
	}
	if ok, code, _ := check(http.MethodGet, refs, "Bearer "+dcTokenPrefix+"unknown"); ok || code != http.StatusUnauthorized {
		t.Errorf("an unknown link token = %v %d; want 401", ok, code)
	}
	public = true
	if ok, code, _ := check(http.MethodGet, refs, ""); !ok {
		t.Errorf("an anonymous fetch of a public repository = %d; want served", code)
	}
	if ok, code, _ := check(http.MethodPost, base+"/git-upload-pack", ""); !ok {
		t.Errorf("an anonymous upload-pack of a public repository = %d; want served", code)
	}
	for _, r := range []struct{ method, path string }{{http.MethodGet, pushRefs}, {http.MethodPost, base + "/git-receive-pack"}} {
		if ok, code, _ := check(r.method, r.path, ""); ok || code != http.StatusUnauthorized {
			t.Errorf("an anonymous push (%s %s) to a public repository = %v %d; want 401", r.method, r.path, ok, code)
		}
	}
}

// TestPushEndpointsTakeThePushToken (#3413): the push endpoints Cloud
// Build's and Eventarc's subscriptions deliver to are open only to a push
// carrying the OIDC token the instance signed for that endpoint; any
// other request needs an issued credential, as every call.
func TestPushEndpointsTakeThePushToken(t *testing.T) {
	UsePushTokenVerifier(func(tok string) (string, bool) {
		switch tok {
		case "good-cb":
			return "http://cloudburrow-host:9000" + cloudBuildPushPrefix + "projects/p/locations/global/triggers/t", true
		case "good-ea":
			return "http://cloudburrow-host:9000" + eventarcPushPrefix + "projects/p/locations/us-central1/triggers/x", true
		}
		return "", false
	})
	defer UsePushTokenVerifier(nil)
	cb := cloudBuildPushPrefix + "projects/p/locations/global/triggers/t"
	ea := eventarcPushPrefix + "projects/p/locations/us-central1/triggers/x"
	push := func(method, path, auth string) *http.Request {
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		return r
	}
	for _, tc := range []struct {
		method, path, auth string
		open               bool
	}{
		{http.MethodPost, cb, "Bearer good-cb", true},
		{http.MethodPost, ea, "Bearer good-ea", true},
		{http.MethodPost, cb, "", false},
		{http.MethodPost, ea, "", false},
		{http.MethodPost, cb, "Bearer good-ea", false},            // another endpoint's audience
		{http.MethodPost, ea + "-other", "Bearer good-ea", false}, // another trigger
		{http.MethodPost, cb, "Bearer not-signed", false},         // not the instance's
		{http.MethodGet, cb, "Bearer good-cb", false},             // not a push
		{http.MethodPost, cb, "Basic " + base64.StdEncoding.EncodeToString([]byte("a:good-cb")), false},
	} {
		if got := OpenPath(push(tc.method, tc.path, tc.auth)); got != tc.open {
			t.Errorf("OpenPath(%s %s, %q) = %v; want %v", tc.method, tc.path, tc.auth, got, tc.open)
		}
	}
	// Through the check: a push with no token is Google's 401, one with
	// an issued access token is served.
	served := 0
	h := apiauth.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served++ }), apiauth.Options{Open: OpenPath})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, push(http.MethodPost, cb, ""))
	if w.Code != http.StatusUnauthorized || served != 0 {
		t.Errorf("a tokenless push = %d, served %d; want 401", w.Code, served)
	}
	h.ServeHTTP(httptest.NewRecorder(), push(http.MethodPost, cb, apiauthtest.Bearer()))
	h.ServeHTTP(httptest.NewRecorder(), push(http.MethodPost, ea, "Bearer good-ea"))
	if served != 2 {
		t.Errorf("pushes with an issued credential and with the push token served %d; want 2", served)
	}
	// Without a verifier no push token is taken.
	UsePushTokenVerifier(nil)
	if OpenPath(push(http.MethodPost, cb, "Bearer good-cb")) {
		t.Error("a push token was taken without a verifier")
	}
}

// TestOpenPathFormatsNeedTheStore (#3413): a package format request is
// left to its handler only where the handler serves it, with the
// registry's store; without one the generic check answers it.
func TestOpenPathFormatsNeedTheStore(t *testing.T) {
	if RegistryStore() != nil {
		t.Skip("a store is set")
	}
	r := httptest.NewRequest(http.MethodGet, "/us-python.pkg.dev/p/r/simple/", nil)
	if OpenPath(r) {
		t.Error("a format request was open without the registry's store")
	}
	if !OpenPath(httptest.NewRequest(http.MethodGet, ssmGitPrefix+"p/l/r.git/info/refs", nil)) {
		t.Error("a git request is not left to its handler, which checks its credential")
	}
}
