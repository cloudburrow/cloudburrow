//go:build compat

package compat

import (
	"context"
	"fmt"
	"html"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/iam/apiv1/iampb"
	iap "cloud.google.com/go/iap/apiv1"
	"cloud.google.com/go/iap/apiv1/iappb"
	iamv1 "google.golang.org/api/iam/v1"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/wif/oidctest"
)

// listenTestPort is a loopback listener on a port in 20000–31900, the
// range the tests' own servers use.
func listenTestPort(t *testing.T) net.Listener {
	t.Helper()
	for range 50 {
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 20000+rand.IntN(11900))); err == nil {
			return l
		}
	}
	t.Fatal("no free loopback port in 20000-31900")
	return nil
}

// covers: iam.locations.workforcePools.providers.create, iam.locations.workforcePools.providers.get, iam.locations.workforcePools.providers.patch, google.cloud.iap.v1.IdentityAwareProxyAdminService/UpdateIapSettings, google.cloud.iap.v1.IdentityAwareProxyAdminService/SetIamPolicy
//
// TestIAPWorkforceOIDCSignInThroughTheGoClient (#2301): IAP with
// Workforce Identity Federation whose pool's provider is OIDC
// (iap/docs/use-workforce-identity-federation, the IAM v1
// workforcePools.providers reference). A local OIDC IdP (oidctest, on a
// loopback port; nothing reaches a real IdP) is the provider's issuer;
// the provider, made with the official IAM client, has the code flow
// (clientSecret, MERGE_USER_INFO_OVER_ID_TOKEN_CLAIMS, an additional
// scope), an attribute mapping and condition, and extra attributes
// (AZURE_AD_GROUPS_MAIL with a filter) whose group is the one IAP's
// policy grants. Through the load balancer: the browser goes to the
// issuer's authorization endpoint with the provider's client and its
// sign-in callback; the code comes back there and is redeemed; the
// session is the workforce identity's, and the origin receives
// attributes.iap_attributes as headers and the JWT's additional_claims
// with the workforce claims, verified against IAP's keys. Patched to
// ID_TOKEN (the implicit flow), the IdP's form_post signs in too, and a
// user outside the granted group is refused.
func TestIAPWorkforceOIDCSignInThroughTheGoClient(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvMetadata)
	h.Endpoint(EnvResourceManager)
	var seen atomic.Value
	l := newLB2160(t, h, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		_, _ = io.WriteString(w, "ok")
	}))
	ctx, project, n := l.ctx, l.project, l.n

	idp, err := oidctest.New(listenTestPort(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idp.Close)
	idp.ClientID, idp.ClientSecret = n("oidc-client"), "web-secret-"+n("s")
	idp.GraphClientID, idp.GraphClientSecret = n("graph-client"), "graph-secret-"+n("s")
	idp.Claims = map[string]any{"sub": "frank", "oid": "oid-frank", "email": "frank@example.test", "dept": "eng", "groups": []string{"from-token"}}
	idp.UserInfo = map[string]any{"sub": "frank", "dept": "ops"}
	idp.Groups = []oidctest.Group{{ID: "g1", Mail: "sales-east@example.test"}, {ID: "g2", Mail: "eng@example.test"}}

	pool := wfPoolID(h, "iapoidc-")
	pools := iamREST(t, h).Locations.WorkforcePools
	if _, err := pools.Create("locations/global", &iamv1.WorkforcePool{Parent: localOrgRoles, SessionDuration: "3600s"}).
		WorkforcePoolId(pool).Context(ctx).Do(); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	poolName := "locations/global/workforcePools/" + pool
	t.Cleanup(func() { _, _ = pools.Delete(poolName).Context(context.Background()).Do() })
	if _, err := pools.Providers.Create(poolName, &iamv1.WorkforcePoolProvider{
		Oidc: &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidc{IssuerUri: idp.URL, ClientId: idp.ClientID,
			ClientSecret: &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidcClientSecret{Value: &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidcClientSecretValue{PlainText: idp.ClientSecret}},
			WebSsoConfig: &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidcWebSsoConfig{ResponseType: "CODE",
				AssertionClaimsBehavior: "MERGE_USER_INFO_OVER_ID_TOKEN_CLAIMS", AdditionalScopes: []string{"groups"}}},
		ExtraAttributesOauth2Client: &iamv1.GoogleIamAdminV1WorkforcePoolProviderExtraAttributesOAuth2Client{IssuerUri: idp.URL,
			ClientId:       idp.GraphClientID,
			ClientSecret:   &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidcClientSecret{Value: &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidcClientSecretValue{PlainText: idp.GraphClientSecret}},
			AttributesType: "AZURE_AD_GROUPS_MAIL", QueryParameters: &iamv1.GoogleIamAdminV1WorkforcePoolProviderExtraAttributesOAuth2ClientQueryParameters{Filter: `"mail:sales"`}},
		AttributeMapping: map[string]string{"google.subject": "assertion.sub", "google.email": "assertion.email",
			"google.groups": "assertion.groups", "attribute.dept": "assertion.dept"},
		AttributeCondition: `attribute.dept != "blocked"`,
	}).WorkforcePoolProviderId("oidc-idp").Context(ctx).Do(); err != nil {
		t.Fatalf("create OIDC provider: %v", err)
	}
	provName := poolName + "/providers/oidc-idp"
	got, err := pools.Providers.Get(provName).Context(ctx).Do()
	if err != nil {
		t.Fatal(err)
	}
	if s := got.Oidc.ClientSecret; s == nil || s.Value == nil || s.Value.PlainText != "" || s.Value.Thumbprint == "" {
		t.Errorf("the client secret is not input only: %+v", s)
	}
	if x := got.ExtraAttributesOauth2Client; x == nil || x.AttributesType != "AZURE_AD_GROUPS_MAIL" || x.ClientSecret.Value.PlainText != "" || x.QueryParameters.Filter != `"mail:sales"` {
		t.Errorf("extra attributes: %+v", x)
	}
	principal := "principal://iam.googleapis.com/" + poolName + "/subject/frank"
	group := "principalSet://iam.googleapis.com/" + poolName + "/group/sales-east@example.test"

	admin, err := iap.NewIdentityAwareProxyAdminRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	res := "projects/" + project + "/iap_web/compute/services/" + n("app")
	bs, _ := l.bss.Get(ctx, &computepb.GetBackendServiceRequest{Project: project, BackendService: n("app")})
	client := n("client") + ".apps.googleusercontent.com"
	op, err := l.bss.Patch(ctx, &computepb.PatchBackendServiceRequest{Project: project, BackendService: n("app"), BackendServiceResource: &computepb.BackendService{
		Fingerprint: bs.Fingerprint, Iap: &computepb.BackendServiceIAP{Enabled: proto.Bool(true), Oauth2ClientId: proto.String(client),
			Oauth2ClientSecret: proto.String("compat-secret")}}})
	l.do("enabling IAP", op, err)
	if _, err := admin.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: res, Policy: &iampb.Policy{
		Bindings: []*iampb.Binding{{Role: "roles/iap.httpsResourceAccessor", Members: []string{group}}}}}); err != nil {
		t.Fatalf("SetIamPolicy: %v", err)
	}
	expr := `attributes.iap_attributes.selectByName("user_email").emitAs("SM_USER").strict()`
	if _, err := admin.UpdateIapSettings(ctx, &iappb.UpdateIapSettingsRequest{IapSettings: &iappb.IapSettings{Name: res,
		AccessSettings: &iappb.AccessSettings{IdentitySources: []iappb.AccessSettings_IdentitySource{iappb.AccessSettings_WORKFORCE_IDENTITY_FEDERATION},
			WorkforceIdentitySettings: &iappb.WorkforceIdentitySettings{WorkforcePools: []string{poolName}, Oauth2: &iappb.OAuth2{ClientId: client, ClientSecret: "compat-secret"}}},
		ApplicationSettings: &iappb.ApplicationSettings{AttributePropagationSettings: &iappb.AttributePropagationSettings{Enable: proto.Bool(true),
			Expression: proto.String(expr), OutputCredentials: []iappb.AttributePropagationSettings_OutputCredentials{iappb.AttributePropagationSettings_HEADER,
				iappb.AttributePropagationSettings_JWT}}}}}); err != nil {
		t.Fatalf("UpdateIapSettings: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.UpdateIapSettings(context.Background(), &iappb.UpdateIapSettingsRequest{IapSettings: &iappb.IapSettings{Name: res}})
	})

	callback := "http://" + l.compute + "/signin-callback/" + provName
	var c *http.Client
	do := func(req *http.Request) *http.Response {
		t.Helper()
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	get := func(u string) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		return do(req)
	}
	// signIn takes a new browser from the app to the IdP and back, and is
	// the sign-in callback's response.
	signIn := func(wantType string) *http.Response {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		c = &http.Client{Jar: jar, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		r := get(l.base + "/page")
		loc, _ := url.Parse(r.Header.Get("Location"))
		if r.StatusCode != 302 || !strings.HasPrefix(loc.String(), idp.URL+"/authorize?") {
			t.Fatalf("to the IdP: %d %s", r.StatusCode, loc)
		}
		q := loc.Query()
		if q.Get("client_id") != idp.ClientID || q.Get("redirect_uri") != callback || q.Get("response_type") != wantType ||
			q.Get("scope") != "openid email groups" || q.Get("state") == "" || q.Get("nonce") == "" {
			t.Fatalf("the authorization request: %v", q)
		}
		r = get(loc.String())
		if wantType == "code" {
			back := r.Header.Get("Location")
			if r.StatusCode != 302 || !strings.HasPrefix(back, callback+"?") {
				t.Fatalf("the IdP's redirect: %d %s", r.StatusCode, back)
			}
			return get(back)
		}
		b, _ := io.ReadAll(r.Body)
		m := regexp.MustCompile(`action="([^"]+)".*name="id_token" value="([^"]+)".*name="state" value="([^"]+)"`).FindStringSubmatch(string(b))
		if m == nil || html.UnescapeString(m[1]) != callback {
			t.Fatalf("the IdP's form_post: %d %s", r.StatusCode, b)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, callback,
			strings.NewReader(url.Values{"id_token": {html.UnescapeString(m[2])}, "state": {html.UnescapeString(m[3])}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return do(req)
	}
	check := func(r *http.Response) {
		t.Helper()
		back := r.Header.Get("Location")
		if r.StatusCode != 302 || !strings.HasPrefix(back, l.base+"/_gcp_gatekeeper/authenticate?") {
			b, _ := io.ReadAll(r.Body)
			t.Fatalf("the sign-in callback: %d %s", r.StatusCode, b)
		}
		if r := get(back); r.StatusCode != 302 || r.Header.Get("Location") != "/page" {
			t.Fatalf("authenticate: %d %q", r.StatusCode, r.Header.Get("Location"))
		}
		r = get(l.base + "/page")
		if b, _ := io.ReadAll(r.Body); r.StatusCode != 200 || string(b) != "ok" {
			t.Fatalf("signed in: %d %s", r.StatusCode, b)
		}
		hdr := seen.Load().(http.Header)
		if v := hdr.Get("SM_USER"); v != "frank%40example.test" {
			t.Errorf("SM_USER = %q", v)
		}
		cl := iapVerifyJWT(t, l.compute, hdr.Get("X-Goog-Iap-Jwt-Assertion"))
		wi, _ := cl["workforce_identity"].(map[string]any)
		sub, _ := cl["sub"].(string)
		ac, _ := cl["additional_claims"].(map[string]any)
		if cl["identity_source"] != "WORKFORCE_IDENTITY" || wi["iam_principal"] != principal || wi["workforce_pool_name"] != poolName ||
			!strings.HasPrefix(sub, "sts.google.com:") || cl["email"] != "frank@example.test" || mustCompatJSON(ac["SM_USER"]) != `["frank@example.test"]` {
			t.Errorf("the workforce claims: %v", cl)
		}
	}

	// The authorization code flow.
	check(signIn("code"))
	if len(idp.TokenRequests) < 2 || idp.TokenRequests[0] != "authorization_code" {
		t.Errorf("the IdP's token requests: %v", idp.TokenRequests)
	}
	if g := idp.Graph[len(idp.Graph)-1]; g.Get("$search") != `"mail:sales"` {
		t.Errorf("the Graph query: %v", g)
	}

	// The implicit flow, patched with the IAM client.
	if _, err := pools.Providers.Patch(provName, &iamv1.WorkforcePoolProvider{Oidc: &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidc{
		WebSsoConfig: &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidcWebSsoConfig{ResponseType: "ID_TOKEN", AssertionClaimsBehavior: "ONLY_ID_TOKEN_CLAIMS",
			AdditionalScopes: []string{"groups"}}}}).UpdateMask("oidc.webSsoConfig").Context(ctx).Do(); err != nil {
		t.Fatalf("patch to ID_TOKEN: %v", err)
	}
	check(signIn("id_token"))

	// Outside the granted group (the filter finds no sales group): 403.
	idp.Groups = []oidctest.Group{{ID: "g2", Mail: "eng@example.test"}}
	r := signIn("id_token")
	if r.StatusCode == 302 {
		get(r.Header.Get("Location"))
		r = get(l.base + "/page")
	}
	if r.StatusCode != http.StatusForbidden {
		t.Errorf("outside the group: %d", r.StatusCode)
	}
	// The attribute condition refuses at the callback.
	idp.Groups = []oidctest.Group{{ID: "g1", Mail: "sales-east@example.test"}}
	idp.Claims["dept"] = "blocked"
	if r := signIn("id_token"); r.StatusCode != http.StatusForbidden {
		t.Errorf("the attribute condition: %d", r.StatusCode)
	}
	op, err = l.bss.Patch(ctx, &computepb.PatchBackendServiceRequest{Project: project, BackendService: n("app"), BackendServiceResource: &computepb.BackendService{
		Iap: &computepb.BackendServiceIAP{Enabled: proto.Bool(false)}}})
	l.do("disabling IAP", op, err)
}
