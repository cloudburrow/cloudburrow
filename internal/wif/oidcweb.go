package wif

// A workforce OIDC provider's web sign-in (#2301) and its extra
// attributes, as the IAM v1 locations.workforcePools.providers reference
// (oidc.webSsoConfig, extraAttributesOauth2Client), iam/docs/configuring-workforce-identity-federation
// and iam/docs/workforce-sign-in-microsoft-entra-id(-scalable-groups)
// describe them (read 2026-11-29):
//
//   - the browser is sent to the issuer's authorization_endpoint (from its
//     discovery document, issuerUri + /.well-known/openid-configuration)
//     with the provider's clientId, the provider's sign-in callback as
//     redirect_uri, the openid, profile and email scopes (those the IdP
//     supports) plus webSsoConfig.additionalScopes, a state and a nonce;
//   - responseType CODE is the authorization code flow: the callback
//     redeems the code at the token_endpoint with the client secret, and
//     with MERGE_USER_INFO_OVER_ID_TOKEN_CLAIMS the userinfo_endpoint's
//     claims are merged over the ID token's, preferring UserInfo's;
//     ID_TOKEN is the implicit flow (ONLY_ID_TOKEN_CLAIMS), the ID token
//     posted to the callback (response_mode form_post);
//   - the ID token is verified against oidc.jwksJson, else the discovery
//     document's jwks_uri: iss is issuerUri, aud includes clientId, the
//     nonce is the sign-in's;
//   - extraAttributesOauth2Client gets a token from its issuer's
//     token_endpoint with the client credentials grant and reads the user's
//     groups from the Microsoft Graph API (the discovery document's
//     msgraph_host, as Entra ID's has it): each group's mail, id or
//     displayName as attributesType says, queryParameters.filter as
//     $search; more than 999 groups fail the sign-in; the groups replace
//     the assertion's (assertion.groups, assertion.attributes.groups for
//     SAML).
//
// Every request goes to a loopback address only: CloudBurrow never
// reaches a remote identity provider (as the Security Token Service's
// key fetch, internal/metadata/sts.go).

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Web sign-in response types and claims behaviours.
const (
	ResponseTypeCode    = "CODE"
	ResponseTypeIDToken = "ID_TOKEN"
	ClaimsMergeUserInfo = "MERGE_USER_INFO_OVER_ID_TOKEN_CLAIMS"
	ClaimsOnlyIDToken   = "ONLY_ID_TOKEN_CLAIMS"
)

// Extra attributes' types (extraAttributesOauth2Client.attributesType).
const (
	AzureADGroupsMail        = "AZURE_AD_GROUPS_MAIL"
	AzureADGroupsID          = "AZURE_AD_GROUPS_ID"
	AzureADGroupsDisplayName = "AZURE_AD_GROUPS_DISPLAY_NAME"
)

// MaxExtraGroups is how many groups extra attributes may retrieve: "If
// the Microsoft Graph API returns more than 999 groups, sign-in fails."
const MaxExtraGroups = 999

// SAMLObjectIDAttribute is Entra ID's SAML claim of the user's object ID.
const SAMLObjectIDAttribute = "http://schemas.microsoft.com/identity/claims/objectidentifier"

// WebSSO is an OIDC provider's webSsoConfig and its client secret.
type WebSSO struct {
	ResponseType     string
	ClaimsBehavior   string
	AdditionalScopes []string
	ClientSecret     string
}

// ExtraAttributes is a provider's extraAttributesOauth2Client.
type ExtraAttributes struct {
	IssuerURI, ClientID, ClientSecret string
	AttributesType                    string
	Filter                            string
}

// Discovery is an OIDC issuer's discovery document.
type Discovery struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	UserinfoEndpoint      string   `json:"userinfo_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	ScopesSupported       []string `json:"scopes_supported"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
	MSGraphHost           string   `json:"msgraph_host"`
}

// IsLoopbackURL reports whether raw names a loopback host.
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
}

// loopbackDo sends req to a loopback address only, without following
// redirects, and reads at most 1 MiB of a 2xx response.
func loopbackDo(req *http.Request) ([]byte, error) {
	if !IsLoopbackURL(req.URL.String()) {
		return nil, fmt.Errorf("CloudBurrow reaches an identity provider only on a loopback address, not %s.", req.URL.Host)
	}
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("Unable to reach %s: %v", req.URL.Redacted(), err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return b, fmt.Errorf("%s %s: HTTP %d %s", req.Method, req.URL.Redacted(), resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return b, nil
}

func loopbackGet(ctx context.Context, raw string, header http.Header) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, fmt.Errorf("Invalid URL %q.", raw)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	return loopbackDo(req)
}

// Discover reads issuer's discovery document; its issuer must be issuer.
func Discover(ctx context.Context, issuer string) (Discovery, error) {
	var d Discovery
	b, err := loopbackGet(ctx, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, fmt.Errorf("The issuer's discovery document is not valid JSON: %v", err)
	}
	if strings.TrimSuffix(d.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
		return d, fmt.Errorf("The discovery document's issuer %q is not the provider's issuer %q.", d.Issuer, issuer)
	}
	return d, nil
}

// Keys is the provider's key set: jwksJSON when set, else the discovery
// document's jwks_uri.
func (d Discovery) Keys(ctx context.Context, jwksJSON string) (JWKS, error) {
	if jwksJSON != "" {
		return ParseJWKS([]byte(jwksJSON))
	}
	if d.JWKSURI == "" {
		return JWKS{}, errors.New("The issuer's discovery document has no jwks_uri.")
	}
	b, err := loopbackGet(ctx, d.JWKSURI, nil)
	if err != nil {
		return JWKS{}, err
	}
	return ParseJWKS(b)
}

// Scopes are what a web sign-in asks for: openid, profile and email (as
// far as the IdP lists them) and the provider's additional scopes.
func (d Discovery) Scopes(additional []string) string {
	out := []string{"openid"}
	for _, s := range []string{"profile", "email"} {
		ok := len(d.ScopesSupported) == 0
		for _, sup := range d.ScopesSupported {
			if sup == s {
				ok = true
			}
		}
		if ok {
			out = append(out, s)
		}
	}
	for _, s := range additional {
		dup := false
		for _, o := range out {
			dup = dup || o == s
		}
		if !dup {
			out = append(out, s)
		}
	}
	return strings.Join(out, " ")
}

// NewNonce is a random state or nonce value.
func NewNonce() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// AuthorizationURL is where the browser signs in.
func (d Discovery) AuthorizationURL(clientID, redirectURI string, sso WebSSO, state, nonce string) (string, error) {
	if d.AuthorizationEndpoint == "" {
		return "", errors.New("The issuer's discovery document has no authorization_endpoint.")
	}
	q := url.Values{"client_id": {clientID}, "redirect_uri": {redirectURI}, "scope": {d.Scopes(sso.AdditionalScopes)},
		"state": {state}, "nonce": {nonce}}
	if sso.ResponseType == ResponseTypeIDToken {
		q.Set("response_type", "id_token")
		q.Set("response_mode", "form_post")
	} else {
		q.Set("response_type", "code")
	}
	sep := "?"
	if strings.Contains(d.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	return d.AuthorizationEndpoint + sep + q.Encode(), nil
}

// tokenRequest posts form to the token endpoint with the client's
// credentials (client_secret_basic, or client_secret_post when that is
// all the IdP lists).
func (d Discovery) tokenRequest(ctx context.Context, clientID, secret string, form url.Values) (map[string]any, error) {
	if d.TokenEndpoint == "" {
		return nil, errors.New("The issuer's discovery document has no token_endpoint.")
	}
	post := len(d.TokenAuthMethods) > 0
	for _, m := range d.TokenAuthMethods {
		if m == "client_secret_basic" {
			post = false
		}
	}
	if post {
		form.Set("client_id", clientID)
		form.Set("client_secret", secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if !post {
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(secret))
	}
	b, err := loopbackDo(req)
	if err != nil {
		return nil, fmt.Errorf("The identity provider's token endpoint refused the request: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("The token endpoint's response is not JSON: %v", err)
	}
	return out, nil
}

// RedeemCode exchanges an authorization code for the ID token and access
// token.
func (d Discovery) RedeemCode(ctx context.Context, clientID, secret, code, redirectURI string) (idToken, accessToken string, err error) {
	out, err := d.tokenRequest(ctx, clientID, secret, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI}})
	if err != nil {
		return "", "", err
	}
	idToken, _ = out["id_token"].(string)
	accessToken, _ = out["access_token"].(string)
	if idToken == "" {
		return "", "", errors.New("The token endpoint's response has no id_token.")
	}
	return idToken, accessToken, nil
}

// UserInfo is the userinfo_endpoint's claims for accessToken.
func (d Discovery) UserInfo(ctx context.Context, accessToken string) (map[string]any, error) {
	if d.UserinfoEndpoint == "" {
		return nil, errors.New("The issuer's discovery document has no userinfo_endpoint.")
	}
	if accessToken == "" {
		return nil, errors.New("The token endpoint's response has no access_token for the UserInfo endpoint.")
	}
	b, err := loopbackGet(ctx, d.UserinfoEndpoint, http.Header{"Authorization": {"Bearer " + accessToken}, "Accept": {"application/json"}})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("The UserInfo response is not JSON (signed UserInfo responses are not supported): %v", err)
	}
	return out, nil
}

// VerifyIDToken checks a web sign-in's ID token: its signature, iss,
// aud (and azp when it has several audiences), times and nonce.
func VerifyIDToken(tok, issuer, clientID, nonce string, set JWKS, now time.Time) (Token, error) {
	t, err := Verify(tok, set)
	if err != nil {
		return t, err
	}
	if iss, _ := t.Claims["iss"].(string); iss != issuer {
		return t, fmt.Errorf("The issuer in ID Token %s does not match the expected issuer %s.", iss, issuer)
	}
	if err := t.CheckTimes(now); err != nil {
		return t, err
	}
	auds := t.Audiences()
	match := false
	for _, a := range auds {
		match = match || a == clientID
	}
	if !match {
		return t, fmt.Errorf("The audience in ID Token [%s] does not match the provider's client ID %s.", strings.Join(auds, ", "), clientID)
	}
	if azp, ok := t.Claims["azp"].(string); len(auds) > 1 && (!ok || azp != clientID) {
		return t, fmt.Errorf("The ID Token's azp %q is not the provider's client ID %s.", azp, clientID)
	}
	if n, _ := t.Claims["nonce"].(string); nonce != "" && n != nonce {
		return t, errors.New("The ID Token's nonce does not match the sign-in request.")
	}
	return t, nil
}

// MergeUserInfo merges UserInfo's claims over the ID token's, preferring
// UserInfo's; its sub must be the ID token's.
func MergeUserInfo(idClaims, userInfo map[string]any) (map[string]any, error) {
	if sub, _ := userInfo["sub"].(string); sub != "" && sub != fmt.Sprint(idClaims["sub"]) {
		return nil, errors.New("The UserInfo response's sub does not match the ID Token's.")
	} else if sub == "" {
		return nil, errors.New("The UserInfo response has no sub.")
	}
	out := make(map[string]any, len(idClaims)+len(userInfo))
	for k, v := range idClaims {
		out[k] = v
	}
	for k, v := range userInfo {
		out[k] = v
	}
	return out, nil
}

// graphBase is the Microsoft Graph API's base URL for d.
func (d Discovery) graphBase() string {
	host := d.MSGraphHost
	if host == "" {
		host = "graph.microsoft.com"
	}
	if IsLoopbackURL("http://" + host) {
		return "http://" + host
	}
	return "https://" + host
}

// Groups are the user's groups, as x's attributesType names them; user
// is the user's Entra ID object ID.
func (x ExtraAttributes) Groups(ctx context.Context, user string) ([]string, error) {
	if user == "" {
		return nil, errors.New("Extra attributes need the user's object ID (the oid claim, or the objectidentifier SAML attribute).")
	}
	d, err := Discover(ctx, x.IssuerURI)
	if err != nil {
		return nil, fmt.Errorf("Extra attributes: %v", err)
	}
	out, err := d.tokenRequest(ctx, x.ClientID, x.ClientSecret, url.Values{"grant_type": {"client_credentials"},
		"scope": {"https://graph.microsoft.com/.default"}})
	if err != nil {
		return nil, fmt.Errorf("Extra attributes: %v", err)
	}
	tok, _ := out["access_token"].(string)
	if tok == "" {
		return nil, errors.New("Extra attributes: the token endpoint's response has no access_token.")
	}
	field := map[string]string{AzureADGroupsMail: "mail", AzureADGroupsID: "id", AzureADGroupsDisplayName: "displayName"}[x.AttributesType]
	if field == "" {
		return nil, fmt.Errorf("Extra attributes: attributes type %q is not supported.", x.AttributesType)
	}
	q := url.Values{"$select": {"id,mail,displayName"}, "$top": {fmt.Sprint(MaxExtraGroups)}}
	hdr := http.Header{"Authorization": {"Bearer " + tok}, "Accept": {"application/json"}}
	if x.Filter != "" {
		q.Set("$search", x.Filter)
		q.Set("$count", "true")
		hdr.Set("ConsistencyLevel", "eventual")
	}
	b, err := loopbackGet(ctx, d.graphBase()+"/v1.0/users/"+url.PathEscape(user)+"/transitiveMemberOf/microsoft.graph.group?"+q.Encode(), hdr)
	if err != nil {
		return nil, fmt.Errorf("Extra attributes: %v", err)
	}
	var page struct {
		Value []map[string]any `json:"value"`
		Next  string           `json:"@odata.nextLink"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		return nil, fmt.Errorf("Extra attributes: the Microsoft Graph response is not JSON: %v", err)
	}
	if page.Next != "" || len(page.Value) > MaxExtraGroups {
		return nil, fmt.Errorf("Extra attributes: the Microsoft Graph API returned more than %d groups.", MaxExtraGroups)
	}
	groups := []string{}
	for _, g := range page.Value {
		if s, _ := g[field].(string); s != "" {
			groups = append(groups, s)
		}
	}
	return groups, nil
}

// ApplyExtraAttributes puts p's extra attributes in assertion, a mapped
// OIDC token's claims (assertion.groups) or a SAML assertion's Map()
// (assertion.attributes.groups); without extra attributes it does
// nothing.
func ApplyExtraAttributes(ctx context.Context, p Provider, assertion map[string]any) error {
	if p.Extra == nil {
		return nil
	}
	var user string
	if p.Kind == KindSAML {
		attrs, _ := assertion["attributes"].(map[string]any)
		if l, _ := attrs[SAMLObjectIDAttribute].([]any); len(l) > 0 {
			user, _ = l[0].(string)
		}
	} else {
		user, _ = assertion["oid"].(string)
	}
	groups, err := p.Extra.Groups(ctx, user)
	if err != nil {
		return err
	}
	l := make([]any, len(groups))
	for i, g := range groups {
		l[i] = g
	}
	if p.Kind == KindSAML {
		attrs, _ := assertion["attributes"].(map[string]any)
		if attrs == nil {
			attrs = map[string]any{}
			assertion["attributes"] = attrs
		}
		attrs["groups"] = l
		return nil
	}
	assertion["groups"] = l
	return nil
}
