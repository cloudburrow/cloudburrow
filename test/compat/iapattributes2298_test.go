//go:build compat

package compat

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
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
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/cloudburrow/cloudburrow/internal/wif/samltest"
)

// iapVerifyJWT checks an ES256 JWT against IAP's key set on the Compute
// Engine port (/cloudburrow/iap/public_key-jwk, as Google's is at
// https://www.gstatic.com/iap/verify/public_key-jwk) and is its claims.
func iapVerifyJWT(t *testing.T, computeAddr, tok string) map[string]any {
	t.Helper()
	resp, err := instanceHTTP.Get("http://" + computeAddr + "/cloudburrow/iap/public_key-jwk")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var set struct {
		Keys []struct{ Alg, Crv, Kid, X, Y string } `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil || len(set.Keys) == 0 {
		t.Fatalf("IAP's keys: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	var hdr struct{ Alg, Kid string }
	_ = json.Unmarshal(hb, &hdr)
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	verified := false
	for _, k := range set.Keys {
		if k.Kid != hdr.Kid || k.Alg != "ES256" || hdr.Alg != "ES256" || len(sig) != 64 {
			continue
		}
		x, _ := base64.RawURLEncoding.DecodeString(k.X)
		y, _ := base64.RawURLEncoding.DecodeString(k.Y)
		pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
		verified = ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	}
	if !verified {
		t.Fatalf("the JWT (kid %s) does not verify against IAP's keys", hdr.Kid)
	}
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var cl map[string]any
	_ = json.Unmarshal(cb, &cl)
	if cl["iss"] != "https://cloud.google.com/iap" {
		t.Errorf("iss = %v", cl["iss"])
	}
	if exp, _ := cl["exp"].(float64); int64(exp) < time.Now().Unix() {
		t.Errorf("expired: %v", cl)
	}
	return cl
}

// covers: google.cloud.iap.v1.IdentityAwareProxyAdminService/UpdateIapSettings, google.cloud.iap.v1.IdentityAwareProxyAdminService/ValidateIapAttributeExpression, google.cloud.iap.v1.IdentityAwareProxyAdminService/SetIamPolicy, iam.locations.workforcePools.create, iam.locations.workforcePools.providers.create
//
// TestIAPAttributePropagationThroughTheGoClient (#2298), the official
// iap/apiv1 REST client and iap/docs/saml-attribute-propagation: a
// backend service behind IAP whose settings (UpdateIapSettings) sign
// users in with Workforce Identity Federation (a workforce pool whose
// SAML provider trusts a throwaway IdP this test makes), propagate
// attributes in HEADER, JWT and RCTOKEN (csmSettings.rctokenAud), and
// grant IAP-secured Web App User to the pool's subject. Through the load
// balancer's local port: a service account's ID token reaches the origin
// with attributes.iap_attributes' user_email; a browser is sent to the
// IdP with a SAML AuthnRequest whose AssertionConsumerServiceURL is the
// provider's sign-in callback on this machine; the IdP's signed response
// there signs it in; and the origin receives the selected SAML
// attributes as x-goog-iap-attr-* headers (escaped, comma-joined; strict
// SM_USER without the prefix; forged ones replaced), in the
// x-goog-iap-jwt-assertion's additional_claims with the workforce claims,
// and in the RCToken (Ingress-Authorization: Istio), both verified
// against IAP's keys. Expressions over the limits are refused by
// ValidateIapAttributeExpression and UpdateIapSettings.
func TestIAPAttributePropagationThroughTheGoClient(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvMetadata)
	h.Endpoint(EnvResourceManager)
	var seen atomic.Value
	l := newLB2160(t, h, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		_, _ = io.WriteString(w, "ok")
	}))
	ctx, project, n := l.ctx, l.project, l.n
	account, _ := instanceAccount(t)

	// The workforce pool and its SAML provider.
	idp, err := samltest.NewIdP("https://idp.example.test/saml/metadata")
	if err != nil {
		t.Fatal(err)
	}
	pool := wfPoolID(h, "iapattr-")
	pools := iamREST(t, h).Locations.WorkforcePools
	if _, err := pools.Create("locations/global", &iamv1.WorkforcePool{Parent: localOrgRoles, SessionDuration: "3600s"}).
		WorkforcePoolId(pool).Context(ctx).Do(); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	poolName := "locations/global/workforcePools/" + pool
	t.Cleanup(func() { _, _ = pools.Delete(poolName).Context(context.Background()).Do() })
	if _, err := pools.Providers.Create(poolName, &iamv1.WorkforcePoolProvider{
		Saml: &iamv1.GoogleIamAdminV1WorkforcePoolProviderSaml{IdpMetadataXml: idp.Metadata()},
		AttributeMapping: map[string]string{"google.subject": "assertion.subject", "google.email": "assertion.attributes['mail'][0]",
			"google.groups": "assertion.attributes['groups']"},
	}).WorkforcePoolProviderId("saml-idp").Context(ctx).Do(); err != nil {
		t.Fatalf("create SAML provider: %v", err)
	}
	provName := poolName + "/providers/saml-idp"
	principal := "principal://iam.googleapis.com/" + poolName + "/subject/erin@example.test"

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
		Bindings: []*iampb.Binding{{Role: "roles/iap.httpsResourceAccessor", Members: []string{"serviceAccount:" + account, principal}}}}}); err != nil {
		t.Fatalf("SetIamPolicy: %v", err)
	}

	// The documented limits, through the client.
	long := `attributes.saml_attributes.filter(attribute, attribute.name in ["` + strings.Repeat("a", 1000) + `"])`
	if _, err := admin.ValidateIapAttributeExpression(ctx, &iappb.ValidateIapAttributeExpressionRequest{Name: res, Expression: long}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("an expression of over 1000 characters: %v", err)
	}
	if _, err := admin.ValidateIapAttributeExpression(ctx, &iappb.ValidateIapAttributeExpressionRequest{Name: res,
		Expression: `attributes.saml_attributes.noSuchFunction()`}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("an unknown function: %v", err)
	}
	expr := `attributes.saml_attributes.filter(attribute, attribute.name in ["dept", "groups"]).append(attributes.iap_attributes.selectByName("user_email").emitAs("SM_USER").strict())`
	if _, err := admin.ValidateIapAttributeExpression(ctx, &iappb.ValidateIapAttributeExpressionRequest{Name: res, Expression: expr}); err != nil {
		t.Fatalf("ValidateIapAttributeExpression: %v", err)
	}
	settings := func(sources []iappb.AccessSettings_IdentitySource) {
		t.Helper()
		st := &iappb.IapSettings{Name: res,
			AccessSettings: &iappb.AccessSettings{IdentitySources: sources},
			ApplicationSettings: &iappb.ApplicationSettings{
				CsmSettings: &iappb.CsmSettings{RctokenAud: wrapperspb.String("mesh-" + n("aud"))},
				AttributePropagationSettings: &iappb.AttributePropagationSettings{Enable: proto.Bool(true), Expression: proto.String(expr),
					OutputCredentials: []iappb.AttributePropagationSettings_OutputCredentials{iappb.AttributePropagationSettings_HEADER,
						iappb.AttributePropagationSettings_JWT, iappb.AttributePropagationSettings_RCTOKEN}}}}
		if len(sources) > 0 {
			st.AccessSettings.WorkforceIdentitySettings = &iappb.WorkforceIdentitySettings{WorkforcePools: []string{poolName},
				Oauth2: &iappb.OAuth2{ClientId: client, ClientSecret: "compat-secret"}}
		}
		if _, err := admin.UpdateIapSettings(ctx, &iappb.UpdateIapSettingsRequest{IapSettings: st}); err != nil {
			t.Fatalf("UpdateIapSettings: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = admin.UpdateIapSettings(context.Background(), &iappb.UpdateIapSettingsRequest{IapSettings: &iappb.IapSettings{Name: res}})
	})
	// Two workforce pools are refused (IAP takes one).
	if _, err := admin.UpdateIapSettings(ctx, &iappb.UpdateIapSettingsRequest{IapSettings: &iappb.IapSettings{Name: res, AccessSettings: &iappb.AccessSettings{
		IdentitySources:           []iappb.AccessSettings_IdentitySource{iappb.AccessSettings_WORKFORCE_IDENTITY_FEDERATION},
		WorkforceIdentitySettings: &iappb.WorkforceIdentitySettings{WorkforcePools: []string{poolName, poolName + "x"}}}}}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("two workforce pools: %v", err)
	}

	// A service account's ID token: attributes.iap_attributes only.
	settings(nil)
	tok := idTokenFor(t, h, account, client)
	if code, body, _ := l.get("/", map[string]string{"Authorization": "Bearer " + tok, "SM_USER": "forged"}); code != 200 || body != "ok" {
		t.Fatalf("with a token: %d %q", code, body)
	}
	got := seen.Load().(http.Header)
	if v := got.Get("SM_USER"); v != strings.ReplaceAll(account, "@", "%40") {
		t.Errorf("SM_USER = %q, want %s escaped", v, account)
	}
	cl := iapVerifyJWT(t, l.compute, got.Get("X-Goog-Iap-Jwt-Assertion"))
	if ac, _ := cl["additional_claims"].(map[string]any); ac == nil || mustCompatJSON(ac["SM_USER"]) != mustCompatJSON([]any{account}) {
		t.Errorf("additional_claims: %v", cl)
	}

	// The workforce browser sign-in.
	settings([]iappb.AccessSettings_IdentitySource{iappb.AccessSettings_WORKFORCE_IDENTITY_FEDERATION})
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(l.base + "/page")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != 302 || loc.Host != "idp.example.test" || loc.Query().Get("SAMLRequest") == "" || loc.Query().Get("RelayState") == "" {
		t.Fatalf("to the IdP: %d %s", resp.StatusCode, loc)
	}
	raw, _ := base64.StdEncoding.DecodeString(loc.Query().Get("SAMLRequest"))
	inflated, err := io.ReadAll(flate.NewReader(bytes.NewReader(raw)))
	if err != nil {
		t.Fatalf("the AuthnRequest: %v", err)
	}
	var authn struct {
		ACS    string `xml:"AssertionConsumerServiceURL,attr"`
		Issuer string `xml:"Issuer"`
	}
	if err := xml.Unmarshal(inflated, &authn); err != nil || authn.Issuer != "https://iam.googleapis.com/"+provName ||
		!strings.HasPrefix(authn.ACS, "http://"+l.compute+"/signin-callback/"+provName) {
		t.Fatalf("the AuthnRequest: %v %s", err, inflated)
	}
	samlResp, err := idp.Response(samltest.Options{Audience: "https://iam.googleapis.com/" + provName, Recipient: authn.ACS, NameID: "erin@example.test",
		SignAssertion: true, Attributes: map[string][]string{"mail": {"erin@example.test"}, "dept": {"eng&ops", "r,d"}, "groups": {"staff"}, "secret": {"x"}}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err = c.PostForm(authn.ACS, url.Values{"SAMLResponse": {samlResp}, "RelayState": {loc.Query().Get("RelayState")}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	back := resp.Header.Get("Location")
	if resp.StatusCode != 302 || !strings.HasPrefix(back, l.base+"/_gcp_gatekeeper/authenticate?") {
		t.Fatalf("the sign-in callback: %d %s", resp.StatusCode, b)
	}
	resp, err = c.Get(back)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/page" {
		t.Fatalf("authenticate: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, l.base+"/page", nil)
	req.Header.Set("X-Goog-Iap-Attr-Dept", "forged")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "ok" {
		t.Fatalf("signed in: %d %s", resp.StatusCode, b)
	}
	got = seen.Load().(http.Header)
	if v := got.Get("X-Goog-Iap-Attr-Dept"); v != "eng%26ops,r%2Cd" {
		t.Errorf("x-goog-iap-attr-dept = %q", v)
	}
	if v := got.Get("X-Goog-Iap-Attr-Groups"); v != "staff" {
		t.Errorf("x-goog-iap-attr-groups = %q", v)
	}
	if v := got.Get("SM_USER"); v != "erin%40example.test" {
		t.Errorf("SM_USER = %q", v)
	}
	if got.Get("X-Goog-Iap-Attr-Secret") != "" || got.Get("X-Goog-Iap-Attr-Mail") != "" {
		t.Errorf("unselected attributes reached the origin: %v", got)
	}
	cl = iapVerifyJWT(t, l.compute, got.Get("X-Goog-Iap-Jwt-Assertion"))
	ac, _ := cl["additional_claims"].(map[string]any)
	if mustCompatJSON(ac["dept"]) != mustCompatJSON([]any{"eng&ops", "r,d"}) || mustCompatJSON(ac["groups"]) != mustCompatJSON([]any{"staff"}) ||
		mustCompatJSON(ac["SM_USER"]) != mustCompatJSON([]any{"erin@example.test"}) {
		t.Errorf("additional_claims: %v", ac)
	}
	wi, _ := cl["workforce_identity"].(map[string]any)
	sub, _ := cl["sub"].(string)
	if cl["identity_source"] != "WORKFORCE_IDENTITY" || wi["iam_principal"] != principal || wi["workforce_pool_name"] != poolName ||
		!strings.HasPrefix(sub, "sts.google.com:") || cl["email"] != "erin@example.test" {
		t.Errorf("the workforce claims: %v", cl)
	}
	rc, ok := strings.CutPrefix(got.Get("Ingress-Authorization"), "Istio ")
	if !ok {
		t.Fatalf("no RCToken: %v", got)
	}
	rcl := iapVerifyJWT(t, l.compute, rc)
	if rcl["aud"] != "mesh-"+n("aud") || mustCompatJSON(rcl["additional_claims"]) != mustCompatJSON(ac) {
		t.Errorf("the RCToken's claims: %v", rcl)
	}
	op, err = l.bss.Patch(ctx, &computepb.PatchBackendServiceRequest{Project: project, BackendService: n("app"), BackendServiceResource: &computepb.BackendService{
		Iap: &computepb.BackendServiceIAP{Enabled: proto.Bool(false)}}})
	l.do("disabling IAP", op, err)
}

func mustCompatJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
