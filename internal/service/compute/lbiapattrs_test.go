package compute

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/wif"
	"github.com/cloudburrow/cloudburrow/internal/wif/samltest"
)

// fakeWorkforce is fakeSignIn with settings, a workforce pool "staff-pool"
// whose one SAML provider trusts idp, and principals allowed by allow.
type fakeWorkforce struct {
	fakeSignIn
	settings map[string]any
	idp      *samltest.IdP
	recorded map[string][]string
	revoked  bool
}

func (f *fakeWorkforce) Settings(string) map[string]any { return f.settings }
func (f *fakeWorkforce) WorkforceProvider(pool string) (wif.Provider, bool) {
	if pool != "staff-pool" {
		return wif.Provider{}, false
	}
	return wif.Provider{Pool: pool, ID: "saml-idp", Workforce: true, Kind: wif.KindSAML, SAMLMetadata: f.idp.Metadata(), SessionTTL: time.Hour,
		Mapping: map[string]string{"google.subject": "assertion.subject", "google.email": "assertion.attributes['mail'][0]", "google.groups": "assertion.attributes['groups']"}}, true
}
func (f *fakeWorkforce) RecordWorkforcePrincipal(p string, sets []string) error {
	f.recorded[p] = sets
	return nil
}
func (f *fakeWorkforce) WorkforceSessionLive(string, time.Time) bool { return !f.revoked }
func (f *fakeWorkforce) WorkforceCallbackURL(pool, prov string) string {
	return "http://compute.test" + IAPWorkforceCallbackPrefix + pool + "/providers/" + prov
}

// iapVerify checks an ES256 JWT against the server's IAP key set and is
// its claims.
func iapVerify(t *testing.T, s *Server, tok string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", IAPKeysPath, nil))
	var set struct {
		Keys []struct{ Kid, X, Y string } `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &set); err != nil || len(set.Keys) != 1 {
		t.Fatalf("keys: %s", rec.Body)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	var hdr map[string]any
	_ = json.Unmarshal(hb, &hdr)
	if hdr["alg"] != "ES256" || hdr["kid"] != set.Keys[0].Kid {
		t.Fatalf("header: %v", hdr)
	}
	x, _ := base64.RawURLEncoding.DecodeString(set.Keys[0].X)
	y, _ := base64.RawURLEncoding.DecodeString(set.Keys[0].Y)
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("the signature does not verify")
	}
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var cl map[string]any
	_ = json.Unmarshal(cb, &cl)
	return cl
}

// TestIAPAttributePropagationFromAWorkforceSignIn (#2298): a resource
// with Workforce Identity Federation sends a browser to the SAML IdP with
// an AuthnRequest; the IdP's response at the sign-in callback gives a
// session; and with attribute propagation enabled, the backend receives
// the SAML and IAP attributes the expression selects as
// x-goog-iap-attr-* headers (escaped, comma-joined, strict without the
// prefix), in the signed header's additional_claims and in the RCToken;
// the signed header carries the workforce claims; over 5,000 bytes is 401.
func TestIAPAttributePropagationFromAWorkforceSignIn(t *testing.T) {
	idp, err := samltest.NewIdP("https://idp.example.test/saml")
	if err != nil {
		t.Fatal(err)
	}
	expr := `attributes.saml_attributes.filter(attribute, attribute.name in ["dept", "odd,name"]).append(attributes.iap_attributes.selectByName("user_email").emitAs("SM_USER").strict()).append(attributes.saml_attributes.selectByName("groups").emitAs("team"))`
	gate := &fakeWorkforce{idp: idp, recorded: map[string][]string{}, settings: map[string]any{
		"accessSettings": map[string]any{"identitySources": []any{"WORKFORCE_IDENTITY_FEDERATION"},
			"workforceIdentitySettings": map[string]any{"workforcePools": []any{"locations/global/workforcePools/staff-pool"}, "oauth2": map[string]any{"clientId": "wf-client"}}},
		"applicationSettings": map[string]any{"csmSettings": map[string]any{"rctokenAud": "mesh-aud"},
			"attributePropagationSettings": map[string]any{"enable": true, "expression": expr, "outputCredentials": []any{"HEADER", "JWT", "RCTOKEN"}}},
	}}
	principal := "principal://iam.googleapis.com/locations/global/workforcePools/staff-pool/subject/erin"
	gate.allow = map[string]bool{principal: true}
	var seen atomic.Value
	s, _, base := originFixture(t, Options{IAP: gate}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		_, _ = io.WriteString(w, "ok")
	}))
	lbCall(t, s, "PATCH", "global/backendServices/app", obj{"iap": obj{"enabled": true}})
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(u string, hdr ...string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", u, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	if r := get(base+"/x", "X-Requested-With", "XMLHttpRequest"); r.StatusCode != 401 {
		t.Fatalf("XHR: %d", r.StatusCode)
	}
	signIn := func(attrs map[string][]string) *httptest.ResponseRecorder {
		t.Helper()
		r := get(base + "/x?y=1")
		loc, _ := url.Parse(r.Header.Get("Location"))
		if r.StatusCode != 302 || loc.Host != "idp.example.test" || loc.Path != "/sso" || loc.Query().Get("SAMLRequest") == "" {
			t.Fatalf("to the IdP: %d %s", r.StatusCode, loc)
		}
		acs := gate.WorkforceCallbackURL("staff-pool", "saml-idp")
		resp, err := idp.Response(samltest.Options{Audience: "https://iam.googleapis.com/locations/global/workforcePools/staff-pool/providers/saml-idp",
			Recipient: acs, NameID: "erin", SignAssertion: true, Attributes: attrs})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", strings.TrimPrefix(acs, "http://compute.test"),
			strings.NewReader(url.Values{"SAMLResponse": {resp}, "RelayState": {loc.Query().Get("RelayState")}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		s.ServeHTTP(rec, req)
		return rec
	}
	// Non-low-ASCII SAML data fails the sign-in.
	if rec := signIn(map[string][]string{"mail": {"erin@example.test"}, "dept": {"café"}}); rec.Code != 401 {
		t.Fatalf("a non-ASCII attribute: %d %s", rec.Code, rec.Body)
	}
	rec := signIn(map[string][]string{"mail": {"erin@example.test"}, "dept": {"eng&ops", "r,d"}, "odd,name": {"v"}, "groups": {"staff", "admins"}, "secret": {"no"}})
	back := rec.Header().Get("Location")
	if rec.Code != 302 || !strings.HasPrefix(back, base+iapAuthPath) {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
	if r := get(back); r.StatusCode != 302 || r.Header.Get("Location") != "/x?y=1" {
		t.Fatalf("authenticate: %d %q", r.StatusCode, r.Header.Get("Location"))
	}
	if gate.recorded[principal] == nil {
		t.Fatalf("principal sets not recorded: %v", gate.recorded)
	}
	r := get(base+"/x?y=1", "X-Goog-Iap-Attr-Dept", "forged")
	if b, _ := io.ReadAll(r.Body); r.StatusCode != 200 || string(b) != "ok" {
		t.Fatalf("signed in: %d %s", r.StatusCode, b)
	}
	h := seen.Load().(http.Header)
	if got := h.Get("X-Goog-Iap-Attr-Dept"); got != "eng%26ops,r%2Cd" {
		t.Errorf("x-goog-iap-attr-dept = %q", got)
	}
	if got := h.Get("X-Goog-Iap-Attr-Odd%2Cname"); got != "v" {
		t.Errorf("x-goog-iap-attr-odd%%2Cname = %q (%v)", got, h)
	}
	if got := h.Get("SM_USER"); got != "erin%40example.test" {
		t.Errorf("SM_USER = %q", got)
	}
	if got := h.Get("X-Goog-Iap-Attr-Team"); got != "staff,admins" {
		t.Errorf("x-goog-iap-attr-team = %q", got)
	}
	if h.Get("X-Goog-Iap-Attr-Secret") != "" || h.Get("X-Goog-Iap-Attr-Sm_user") != "" {
		t.Errorf("unselected or strict attributes with the prefix: %v", h)
	}
	cl := iapVerify(t, s, h.Get("X-Goog-Iap-Jwt-Assertion"))
	want := map[string]any{"dept": []any{"eng&ops", "r,d"}, "odd,name": []any{"v"}, "SM_USER": []any{"erin@example.test"}, "team": []any{"staff", "admins"}}
	ac, _ := cl["additional_claims"].(map[string]any)
	for k, v := range want {
		if b1, _ := json.Marshal(ac[k]); string(b1) != mustJSON(v) {
			t.Errorf("additional_claims[%s] = %v, want %v", k, ac[k], v)
		}
	}
	wi, _ := cl["workforce_identity"].(map[string]any)
	if cl["identity_source"] != "WORKFORCE_IDENTITY" || !strings.HasPrefix(cl["sub"].(string), "sts.google.com:") || cl["email"] != "erin@example.test" ||
		wi["iam_principal"] != principal || wi["workforce_pool_name"] != "locations/global/workforcePools/staff-pool" || cl["iss"] != iapIssuer {
		t.Errorf("claims: %v", cl)
	}
	rc, ok := strings.CutPrefix(h.Get("Ingress-Authorization"), "Istio ")
	if !ok {
		t.Fatalf("no RCToken: %v", h)
	}
	rcl := iapVerify(t, s, rc)
	if rcl["aud"] != "mesh-aud" || rcl["additional_claims"] == nil {
		t.Errorf("RCToken claims: %v", rcl)
	}
	// IDENTITY names the workforce identity.
	r = get(base + "/?gcp-iap-mode=IDENTITY")
	var id map[string]string
	_ = json.NewDecoder(r.Body).Decode(&id)
	if id["email"] != "sts.google.com:erin@example.test" {
		t.Errorf("IDENTITY: %v", id)
	}
	// HEADER only: no additional_claims in the JWT, the RCToken without them.
	gate.settings["applicationSettings"].(map[string]any)["attributePropagationSettings"].(map[string]any)["outputCredentials"] = []any{"HEADER"}
	get(base + "/x")
	h = seen.Load().(http.Header)
	if cl := iapVerify(t, s, h.Get("X-Goog-Iap-Jwt-Assertion")); cl["additional_claims"] != nil || h.Get("X-Goog-Iap-Attr-Dept") == "" {
		t.Errorf("HEADER only: %v %v", cl, h)
	}
	// Over 5,000 bytes encoded: 401.
	gate.settings["applicationSettings"].(map[string]any)["attributePropagationSettings"].(map[string]any)["expression"] =
		`attributes.saml_attributes.filter(a, true).append(attributes.saml_attributes.selectByName("big"))`
	get(base + "/x?gcp-iap-mode=CLEAR_LOGIN_COOKIE")
	rec = signIn(map[string][]string{"mail": {"erin@example.test"}, "big": {strings.Repeat("%", 900)}})
	get(rec.Header().Get("Location"))
	if r := get(base + "/x"); r.StatusCode != 401 {
		t.Errorf("over 5000 bytes: %d", r.StatusCode)
	} else if b, _ := io.ReadAll(r.Body); !strings.Contains(string(b), "at most 5000 are sent") {
		t.Errorf("over 5000 bytes: %s", b)
	}
	// A revoked session signs in again.
	gate.revoked = true
	if r := get(base + "/x"); r.StatusCode != 302 {
		t.Errorf("revoked: %d", r.StatusCode)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
