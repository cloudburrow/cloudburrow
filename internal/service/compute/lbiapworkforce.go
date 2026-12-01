package compute

import (
	"bytes"
	"compress/flate"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/iapattr"
	"github.com/cloudburrow/cloudburrow/internal/wif"
)

// IAP with Workforce Identity Federation (#2298), as
// https://docs.cloud.google.com/iap/docs/use-workforce-identity-federation
// describes it (read 2026-11-29): with accessSettings.identitySources
// [WORKFORCE_IDENTITY_FEDERATION] and workforceIdentitySettings naming one
// workforce pool (whose one provider signs users in), a browser without a
// session is sent to the external IdP; the assertion comes back to the
// provider's sign-in callback, its attributes are mapped as the provider
// says, and the session is the workforce identity's: IAM checks its
// principal:// (and principalSet://) members, and the signed header has
// sub sts.google.com:ID, identity_source WORKFORCE_IDENTITY,
// workforce_identity {iam_principal, workforce_pool_name} and email only
// when the provider maps google.email. The assertion's SAML attributes are
// what attribute propagation reads as attributes.saml_attributes
// (iap/docs/saml-attribute-propagation).
//
// Google's sign-in callback is
// https://auth.cloud.google/signin-callback/locations/global/workforcePools/POOL/providers/PROVIDER;
// here it is that path on the Compute Engine port (IAPWorkforceCallbackPrefix),
// which the AuthnRequest names as its AssertionConsumerServiceURL, and an
// assertion may name either as its Recipient. A SAML provider signs in
// with SAML 2.0's HTTP-Redirect (or HTTP-POST) binding to the IdP's
// SingleSignOnService. An OIDC provider (#2301) signs in with its
// webSsoConfig: the authorization code flow (CODE, the code redeemed with
// the client secret, UserInfo's claims merged over the ID token's when
// assertionClaimsBehavior says so) or the implicit flow (ID_TOKEN, posted
// with response_mode form_post), as wif/oidcweb.go describes; the
// mapped attributes, condition and extra attributes apply as for SAML.
// An OIDC sign-in has no SAML attributes: attribute propagation passes
// attributes.iap_attributes only.

// IAPWorkforce is what an IAPGate offers for workforce sign-ins.
type IAPWorkforce interface {
	// WorkforceProvider is a workforce pool's live provider (IAP takes a
	// pool with one provider); ok is false when there is none.
	WorkforceProvider(pool string) (wif.Provider, bool)
	// RecordWorkforcePrincipal keeps a signed-in subject's principal sets,
	// as a token exchange does.
	RecordWorkforcePrincipal(principal string, sets []string) error
	// WorkforceSessionLive reports whether a session issued at issued is
	// still valid: its subject and pool live, its sessions not revoked.
	WorkforceSessionLive(principal string, issued time.Time) bool
	// WorkforceCallbackURL is the provider's sign-in callback on this
	// machine.
	WorkforceCallbackURL(pool, provider string) string
}

// IAPWorkforceCallbackPrefix is the sign-in callback's path, as on
// auth.cloud.google.
const IAPWorkforceCallbackPrefix = "/signin-callback/locations/global/workforcePools/"

// iapWorkforce is a resource's workforce settings: its pool's ID and the
// OAuth client its session is scoped to; pool is "" when the resource
// signs in Google accounts.
type iapWorkforce struct {
	pool, clientID string
}

func workforceOf(acc obj) iapWorkforce {
	on := false
	for _, src := range strs(acc, "identitySources") {
		if src == "WORKFORCE_IDENTITY_FEDERATION" {
			on = true
		}
	}
	ws := objOf(acc["workforceIdentitySettings"])
	pools := strs(ws, "workforcePools")
	if !on || len(pools) == 0 {
		return iapWorkforce{}
	}
	pool := strings.TrimPrefix(pools[0], "locations/global/workforcePools/")
	cid := str(objOf(ws["oauth2"]), "clientId")
	if cid == "" {
		cid = "workforce:" + pool
	}
	return iapWorkforce{pool: pool, clientID: cid}
}

func (s *Server) iapWorkforceGate() IAPWorkforce {
	g, _ := s.opts.IAP.(IAPWorkforce)
	return g
}

// iapWorkforceSession is a request's live workforce session for wf.
func (s *Server) iapWorkforceSession(r *http.Request, wf iapWorkforce) (iapWho, bool) {
	who, ok := s.iapSessionWho(r, wf.clientID)
	if !ok || who.principal == "" || who.pool != wf.pool {
		return iapWho{}, false
	}
	if g := s.iapWorkforceGate(); g == nil || !g.WorkforceSessionLive(who.principal, who.issued) {
		return iapWho{}, false
	}
	return who, true
}

// iapWorkforceRedirect sends a browser to the workforce pool provider's
// IdP with a SAML AuthnRequest, or answers 401 to an AJAX request.
func (s *Server) iapWorkforceRedirect(w http.ResponseWriter, r *http.Request, scheme string, bs obj, wf iapWorkforce, msg string) {
	iapGenerated(w)
	g := s.iapWorkforceGate()
	if g == nil || strings.EqualFold(r.Header.Get("X-Requested-With"), "XMLHttpRequest") {
		iapRefuse(w, http.StatusUnauthorized, msg)
		return
	}
	p, ok := g.WorkforceProvider(wf.pool)
	if !ok {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: the workforce pool locations/global/workforcePools/"+htmlEscape(wf.pool)+" has no active provider")
		return
	}
	q := r.URL.Query()
	if q.Get("gcp-iap-mode") == "DO_SESSION_REFRESH" {
		q.Del("gcp-iap-mode")
	}
	uri := r.URL.Path
	if len(q) > 0 {
		uri += "?" + q.Encode()
	}
	pend := iapPending{origin: scheme + "://" + r.Host, uri: uri, resource: iapResource(bs),
		clientID: wf.clientID, pool: wf.pool, provider: p.ID, expires: s.opts.Now().Add(10 * time.Minute)}
	acs := g.WorkforceCallbackURL(wf.pool, p.ID)
	switch p.Kind {
	case wif.KindSAML:
	case wif.KindOIDC:
		d, err := wif.Discover(r.Context(), p.IssuerURI)
		if err != nil {
			iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: "+htmlEscape(err.Error()))
			return
		}
		pend.nonce = wif.NewNonce()
		state := s.iapRemember(s.lb.iap.pendingMap(), pend)
		to, err := d.AuthorizationURL(p.ClientID, acs, p.WebSSO, state, pend.nonce)
		if err != nil {
			iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: "+htmlEscape(err.Error()))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusFound)
		return
	default:
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: the workforce pool's provider is neither OIDC nor SAML")
		return
	}
	md, err := wif.ParseSAMLMetadata(p.SAMLMetadata)
	if err != nil {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: "+htmlEscape(err.Error()))
		return
	}
	var sso wif.SAMLEndpoint
	for _, e := range md.SSO {
		if e.Binding == wif.SAMLRedirectBinding || (sso.Location == "" && e.Binding == wif.SAMLPostBinding) {
			sso = e
		}
	}
	if sso.Location == "" {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: the provider's IdP metadata has no SingleSignOnService")
		return
	}
	state := s.iapRemember(s.lb.iap.pendingMap(), pend)
	req := samlAuthnRequest(s.opts.Now(), sso.Location, acs, p.SAMLAudience())
	w.Header().Set("Cache-Control", "no-store")
	if sso.Binding == wif.SAMLPostBinding {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Signing in</title><body onload="document.forms[0].submit()"><form method="post" action="%s"><input type="hidden" name="SAMLRequest" value="%s"><input type="hidden" name="RelayState" value="%s"><noscript><button>Continue</button></noscript></form>`,
			html.EscapeString(sso.Location), html.EscapeString(base64.StdEncoding.EncodeToString([]byte(req))), html.EscapeString(state))
		return
	}
	var buf bytes.Buffer
	fw, _ := flate.NewWriter(&buf, flate.BestCompression)
	_, _ = fw.Write([]byte(req))
	_ = fw.Close()
	sep := "?"
	if strings.Contains(sso.Location, "?") {
		sep = "&"
	}
	w.Header().Set("Location", sso.Location+sep+url.Values{"SAMLRequest": {base64.StdEncoding.EncodeToString(buf.Bytes())}, "RelayState": {state}}.Encode())
	w.WriteHeader(http.StatusFound)
}

// samlAuthnRequest is a SAML 2.0 AuthnRequest from the provider (issuer
// is its SAML audience) asking for an HTTP-POST response at acs.
func samlAuthnRequest(now time.Time, dest, acs, issuer string) string {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return `<samlp:AuthnRequest xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_` + hex.EncodeToString(id) +
		`" Version="2.0" IssueInstant="` + now.UTC().Format("2006-01-02T15:04:05Z") + `" Destination="` + html.EscapeString(dest) +
		`" AssertionConsumerServiceURL="` + html.EscapeString(acs) + `" ProtocolBinding="` + wif.SAMLPostBinding + `"><saml:Issuer>` +
		html.EscapeString(issuer) + `</saml:Issuer><samlp:NameIDPolicy AllowCreate="true"/></samlp:AuthnRequest>`
}

// ServeIAPWorkforceCallback is a workforce provider's sign-in callback
// (IAPWorkforceCallbackPrefix + POOL/providers/PROVIDER on the Compute
// Engine port): it verifies the IdP's SAML response, maps it, and sends
// the browser back to the app with a ticket for its session.
func (s *Server) ServeIAPWorkforceCallback(w http.ResponseWriter, r *http.Request) {
	iapGenerated(w)
	pool, prov, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, IAPWorkforceCallbackPrefix), "/providers/")
	g := s.iapWorkforceGate()
	if !ok || g == nil || (r.Method != http.MethodPost && r.Method != http.MethodGet) || strings.Contains(prov, "/") {
		iapRefuse(w, http.StatusNotFound, "Not found")
		return
	}
	if err := r.ParseForm(); err != nil {
		iapRefuse(w, http.StatusBadRequest, "Invalid sign-in response")
		return
	}
	// A SAML response is posted with its RelayState; an OIDC one comes
	// back with its state (a query for the code flow, posted for
	// form_post).
	state, oidc := r.Form.Get("state"), true
	if r.Method == http.MethodPost && r.PostForm.Get("RelayState") != "" {
		state, oidc = r.PostForm.Get("RelayState"), false
	}
	if !oidc && r.Method != http.MethodPost {
		iapRefuse(w, http.StatusNotFound, "Not found")
		return
	}
	pend, ok := s.iapTake(s.lb.iap.pendingMap(), state)
	if !ok || pend.pool != pool || pend.provider != prov {
		iapRefuse(w, http.StatusBadRequest, `<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Error 400 (Bad Request)</title><p><b>400.</b> <ins>That's an error.</ins><p>The sign-in request is unknown or expired. Open the app again.`)
		return
	}
	p, ok := g.WorkforceProvider(pool)
	want := wif.KindSAML
	if oidc {
		want = wif.KindOIDC
	}
	if !ok || p.ID != prov || p.Kind != want {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: the workforce pool's provider is not active")
		return
	}
	if oidc {
		s.iapWorkforceOIDCCallback(w, r, g, p, pend)
		return
	}
	md, err := wif.ParseSAMLMetadata(p.SAMLMetadata)
	if err != nil {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: "+htmlEscape(err.Error()))
		return
	}
	now := s.opts.Now()
	a, err := wif.VerifySAML(r.PostForm.Get("SAMLResponse"), md, p.DecryptionKeys,
		wif.SAMLExpect{Audience: p.SAMLAudience(), Recipients: append(p.SAMLRecipients(), g.WorkforceCallbackURL(pool, prov))}, now)
	if err != nil {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: "+htmlEscape(err.Error()))
		return
	}
	// Sign-in fails for more than 2 KB of SAML attributes, or any that is
	// not low ASCII (iap/docs/saml-attribute-propagation).
	if _, err := iapattr.SAMLAttributes(a.Attributes); err != nil {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: "+htmlEscape(err.Error()))
		return
	}
	assertion := a.Map()
	if err := wif.ApplyExtraAttributes(r.Context(), p, assertion); err != nil {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: "+htmlEscape(err.Error()))
		return
	}
	s.iapWorkforceSignIn(w, g, p, pend, assertion, a.Attributes, a.SessionNotOnOrAfter)
}

// iapWorkforceSignIn maps a verified sign-in's assertion, records the
// principal and sends the browser back to the app with a ticket for its
// session; saml are a SAML assertion's attributes (for attribute
// propagation) and sessionEnd its SessionNotOnOrAfter, if any.
func (s *Server) iapWorkforceSignIn(w http.ResponseWriter, g IAPWorkforce, p wif.Provider, pend iapPending, assertion map[string]any, saml map[string][]string, sessionEnd time.Time) {
	now := s.opts.Now()
	pool := p.Pool
	attrs, err := wif.ApplyWorkforce(p.Mapping, p.Condition, assertion)
	if err != nil {
		iapRefuse(w, http.StatusForbidden, `<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Error 403 (Forbidden)</title><p><b>403.</b> <ins>That's an error.</ins><p>`+htmlEscape(err.Error()))
		return
	}
	principal := wif.WorkforcePrincipal(pool, attrs.Subject)
	if err := g.RecordWorkforcePrincipal(principal, wif.WorkforceSets(pool, attrs)); err != nil {
		iapRefuse(w, http.StatusForbidden, "Invalid IAP credentials: "+htmlEscape(err.Error()))
		return
	}
	email, _ := attrs.Google["email"].(string)
	pend.who = iapWho{email: email, principal: principal, pool: pool, saml: saml}
	pend.ttl = p.SessionTTL
	if !sessionEnd.IsZero() {
		if d := sessionEnd.Sub(now); pend.ttl == 0 || d < pend.ttl {
			pend.ttl = d
		}
	}
	if pend.ttl <= 0 && !sessionEnd.IsZero() {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: the assertion's session has ended")
		return
	}
	pend.expires = now.Add(2 * time.Minute)
	t := s.iapRemember(s.lb.iap.ticketMap(), pend)
	w.Header().Set("Location", pend.origin+iapAuthPath+"?"+url.Values{"gcp-iap-ticket": {t}}.Encode())
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusFound)
}

// iapWorkforceOIDCCallback completes an OIDC provider's sign-in: the
// code redeemed (CODE) or the ID token posted (ID_TOKEN), verified, and
// UserInfo merged when the provider says so.
func (s *Server) iapWorkforceOIDCCallback(w http.ResponseWriter, r *http.Request, g IAPWorkforce, p wif.Provider, pend iapPending) {
	if e := r.Form.Get("error"); e != "" {
		msg := e
		if d := r.Form.Get("error_description"); d != "" {
			msg += ": " + d
		}
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: the identity provider refused the sign-in: "+htmlEscape(msg))
		return
	}
	ctx := r.Context()
	fail := func(err error) {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: "+htmlEscape(err.Error()))
	}
	d, err := wif.Discover(ctx, p.IssuerURI)
	if err != nil {
		fail(err)
		return
	}
	set, err := d.Keys(ctx, p.JWKSJSON)
	if err != nil {
		fail(err)
		return
	}
	var idToken, access string
	switch p.WebSSO.ResponseType {
	case wif.ResponseTypeIDToken:
		if r.Method != http.MethodPost || r.PostForm.Get("id_token") == "" {
			fail(errors.New("the implicit flow's response has no id_token (response_mode form_post)"))
			return
		}
		idToken = r.PostForm.Get("id_token")
	default:
		code := r.Form.Get("code")
		if code == "" {
			fail(errors.New("the authorization code flow's response has no code"))
			return
		}
		if p.WebSSO.ClientSecret == "" {
			fail(errors.New("the provider has no client secret for the authorization code flow"))
			return
		}
		if idToken, access, err = d.RedeemCode(ctx, p.ClientID, p.WebSSO.ClientSecret, code, g.WorkforceCallbackURL(p.Pool, p.ID)); err != nil {
			fail(err)
			return
		}
	}
	t, err := wif.VerifyIDToken(idToken, p.IssuerURI, p.ClientID, pend.nonce, set, s.opts.Now())
	if err != nil {
		fail(err)
		return
	}
	assertion := t.Assertion()
	if p.WebSSO.ResponseType == wif.ResponseTypeCode && p.WebSSO.ClaimsBehavior == wif.ClaimsMergeUserInfo {
		ui, err := d.UserInfo(ctx, access)
		if err != nil {
			fail(err)
			return
		}
		if assertion, err = wif.MergeUserInfo(assertion, ui); err != nil {
			fail(err)
			return
		}
	}
	if err := wif.ApplyExtraAttributes(ctx, p, assertion); err != nil {
		fail(err)
		return
	}
	s.iapWorkforceSignIn(w, g, p, pend, assertion, nil, time.Time{})
}
