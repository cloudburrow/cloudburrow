package compute

import (
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/wif"
	"github.com/cloudburrow/cloudburrow/internal/wif/oidctest"
)

// fakeOIDCWorkforce is fakeWorkforce whose pool's one provider is OIDC.
type fakeOIDCWorkforce struct {
	fakeWorkforce
	prov wif.Provider
}

func (f *fakeOIDCWorkforce) WorkforceProvider(pool string) (wif.Provider, bool) {
	if pool != "staff-pool" {
		return wif.Provider{}, false
	}
	return f.prov, true
}

// TestIAPWorkforceOIDCSignIn (#2301): a workforce pool whose provider is
// OIDC signs a browser in with the code flow (the code redeemed with the
// client secret, UserInfo merged over the ID token's claims), and with the
// implicit flow (the ID token posted to the callback), its extra
// attributes' groups replacing the token's, the mapping's condition
// applied; the signed header carries the workforce claims, and attribute
// propagation passes attributes.iap_attributes.
func TestIAPWorkforceOIDCSignIn(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	idp, err := oidctest.New(l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idp.Close)
	idp.ClientID, idp.ClientSecret = "wf-oidc-client", "wf-oidc-secret"
	idp.GraphClientID, idp.GraphClientSecret = "graph-client", "graph-secret"
	idp.Claims = map[string]any{"sub": "erin", "oid": "oid-erin", "email": "erin@example.test", "groups": []string{"from-token"}, "dept": "eng"}
	idp.UserInfo = map[string]any{"sub": "erin", "dept": "ops"}
	idp.Groups = []oidctest.Group{{ID: "g1", Mail: "sales-east@example.test", DisplayName: "Sales East"}, {ID: "g2", DisplayName: "No mail"}}

	expr := `attributes.iap_attributes.selectByName("user_email").emitAs("SM_USER").strict()`
	gate := &fakeOIDCWorkforce{fakeWorkforce: fakeWorkforce{recorded: map[string][]string{}, settings: map[string]any{
		"accessSettings": map[string]any{"identitySources": []any{"WORKFORCE_IDENTITY_FEDERATION"},
			"workforceIdentitySettings": map[string]any{"workforcePools": []any{"locations/global/workforcePools/staff-pool"}, "oauth2": map[string]any{"clientId": "wf-client"}}},
		"applicationSettings": map[string]any{"attributePropagationSettings": map[string]any{"enable": true, "expression": expr, "outputCredentials": []any{"HEADER", "JWT"}}},
	}}}
	gate.prov = wif.Provider{Pool: "staff-pool", ID: "oidc-idp", Workforce: true, Kind: wif.KindOIDC, IssuerURI: idp.URL, ClientID: idp.ClientID,
		SessionTTL: time.Hour, WebSSO: wif.WebSSO{ResponseType: wif.ResponseTypeCode, ClaimsBehavior: wif.ClaimsMergeUserInfo, ClientSecret: idp.ClientSecret,
			AdditionalScopes: []string{"groups"}},
		Mapping: map[string]string{"google.subject": "assertion.sub", "google.email": "assertion.email", "google.groups": "assertion.groups",
			"attribute.dept": "assertion.dept"},
		Condition: `attribute.dept != "blocked"`}
	principal := "principal://iam.googleapis.com/locations/global/workforcePools/staff-pool/subject/erin"
	gate.allow = map[string]bool{principal: true}
	var seen atomic.Value
	s, _, base := originFixture(t, Options{IAP: gate}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		_, _ = io.WriteString(w, "ok")
	}))
	lbCall(t, s, "PATCH", "global/backendServices/app", obj{"iap": obj{"enabled": true}})
	acs := gate.WorkforceCallbackURL("staff-pool", "oidc-idp")
	var c *http.Client
	do := func(req *http.Request) *http.Response {
		t.Helper()
		// The callback is the Compute port's: serve it in process.
		if strings.HasPrefix(req.URL.String(), "http://compute.test") {
			rec := httptest.NewRecorder()
			r2 := httptest.NewRequest(req.Method, strings.TrimPrefix(req.URL.String(), "http://compute.test"), req.Body)
			r2.Header = req.Header
			s.ServeHTTP(rec, r2)
			return rec.Result()
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	get := func(u string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", u, nil)
		return do(req)
	}
	// signIn follows the browser from the app to the IdP and back to the
	// callback, and is the callback's response.
	signIn := func() *http.Response {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		c = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		r := get(base + "/x?y=1")
		loc, _ := url.Parse(r.Header.Get("Location"))
		if r.StatusCode != 302 || !strings.HasPrefix(loc.String(), idp.URL+"/authorize?") {
			t.Fatalf("to the IdP: %d %s", r.StatusCode, loc)
		}
		q := loc.Query()
		if q.Get("client_id") != idp.ClientID || q.Get("redirect_uri") != acs || q.Get("scope") != "openid email groups" || q.Get("nonce") == "" || q.Get("state") == "" {
			t.Fatalf("the authorization request: %v", q)
		}
		r = get(loc.String())
		if r.StatusCode == 302 {
			return get(r.Header.Get("Location"))
		}
		b, _ := io.ReadAll(r.Body)
		m := regexp.MustCompile(`name="id_token" value="([^"]+)".*name="state" value="([^"]+)"`).FindStringSubmatch(string(b))
		if m == nil {
			t.Fatalf("the IdP's form_post: %d %s", r.StatusCode, b)
		}
		req, _ := http.NewRequest("POST", acs, strings.NewReader(url.Values{"id_token": {html.UnescapeString(m[1])}, "state": {html.UnescapeString(m[2])}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return do(req)
	}
	finish := func(r *http.Response) http.Header {
		t.Helper()
		back := r.Header.Get("Location")
		if r.StatusCode != 302 || !strings.HasPrefix(back, base+iapAuthPath) {
			b, _ := io.ReadAll(r.Body)
			t.Fatalf("callback: %d %s", r.StatusCode, b)
		}
		if r := get(back); r.StatusCode != 302 || r.Header.Get("Location") != "/x?y=1" {
			t.Fatalf("authenticate: %d %q", r.StatusCode, r.Header.Get("Location"))
		}
		if r := get(base + "/x?y=1"); r.StatusCode != 200 {
			t.Fatalf("signed in: %d", r.StatusCode)
		}
		return seen.Load().(http.Header)
	}

	// The code flow, UserInfo merged (dept ops), the token's groups.
	h := finish(signIn())
	if got := idp.TokenRequests; len(got) != 1 || got[0] != "authorization_code" {
		t.Errorf("token requests: %v", got)
	}
	if got := gate.recorded[principal]; !strings.Contains(strings.Join(got, " "), "group/from-token") || !strings.Contains(strings.Join(got, " "), "attribute.dept/ops") {
		t.Errorf("principal sets: %v", got)
	}
	cl := iapVerify(t, s, h.Get("X-Goog-Iap-Jwt-Assertion"))
	wi, _ := cl["workforce_identity"].(map[string]any)
	if cl["identity_source"] != "WORKFORCE_IDENTITY" || !strings.HasPrefix(cl["sub"].(string), "sts.google.com:") || cl["email"] != "erin@example.test" ||
		wi["iam_principal"] != principal || wi["workforce_pool_name"] != "locations/global/workforcePools/staff-pool" {
		t.Errorf("claims: %v", cl)
	}
	if h.Get("SM_USER") != "erin%40example.test" {
		t.Errorf("SM_USER = %q", h.Get("SM_USER"))
	}

	// The implicit flow with extra attributes (mail, $search).
	gate.prov.WebSSO = wif.WebSSO{ResponseType: wif.ResponseTypeIDToken, ClaimsBehavior: wif.ClaimsOnlyIDToken, AdditionalScopes: []string{"groups"}}
	gate.prov.Extra = &wif.ExtraAttributes{IssuerURI: idp.URL, ClientID: idp.GraphClientID, ClientSecret: idp.GraphClientSecret,
		AttributesType: wif.AzureADGroupsMail, Filter: `"mail:sales"`}
	gate.recorded = map[string][]string{}
	finish(signIn())
	sets := strings.Join(gate.recorded[principal], " ")
	if !strings.Contains(sets, "group/sales-east@example.test") || strings.Contains(sets, "from-token") || !strings.Contains(sets, "attribute.dept/eng") {
		t.Errorf("extra attributes' sets: %s", sets)
	}
	if g := idp.Graph[len(idp.Graph)-1]; g.Get("$search") != `"mail:sales"` || g.Get("$top") != "999" {
		t.Errorf("Graph query: %v", g)
	}
	// More than 999 groups, and a refused condition, fail the sign-in.
	idp.Overflow = true
	if r := signIn(); r.StatusCode != 401 {
		t.Errorf("over 999 groups: %d", r.StatusCode)
	}
	idp.Overflow = false
	idp.Claims["dept"] = "blocked"
	if r := signIn(); r.StatusCode != 403 {
		t.Errorf("condition: %d", r.StatusCode)
	}
	idp.Claims["dept"] = "eng"
	// An unknown state is 400.
	req, _ := http.NewRequest("POST", acs, strings.NewReader(url.Values{"id_token": {idp.IDToken("x")}, "state": {"forged"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if r := do(req); r.StatusCode != 400 {
		t.Errorf("forged state: %d", r.StatusCode)
	}
}
