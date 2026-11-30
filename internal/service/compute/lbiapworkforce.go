package compute

import (
	"bytes"
	"compress/flate"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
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
// SingleSignOnService; an OIDC provider's browser sign-in is not
// implemented (501).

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
	if p.Kind != wif.KindSAML {
		iapRefuse(w, http.StatusNotImplemented, "CloudBurrow signs workforce identities in to IAP through a SAML provider only: an OIDC provider's browser sign-in is not implemented.")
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
	q := r.URL.Query()
	if q.Get("gcp-iap-mode") == "DO_SESSION_REFRESH" {
		q.Del("gcp-iap-mode")
	}
	uri := r.URL.Path
	if len(q) > 0 {
		uri += "?" + q.Encode()
	}
	state := s.iapRemember(s.lb.iap.pendingMap(), iapPending{origin: scheme + "://" + r.Host, uri: uri, resource: iapResource(bs),
		clientID: wf.clientID, pool: wf.pool, provider: p.ID, expires: s.opts.Now().Add(10 * time.Minute)})
	acs := g.WorkforceCallbackURL(wf.pool, p.ID)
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
	if !ok || g == nil || r.Method != http.MethodPost || strings.Contains(prov, "/") {
		iapRefuse(w, http.StatusNotFound, "Not found")
		return
	}
	if err := r.ParseForm(); err != nil {
		iapRefuse(w, http.StatusBadRequest, "Invalid sign-in response")
		return
	}
	pend, ok := s.iapTake(s.lb.iap.pendingMap(), r.PostForm.Get("RelayState"))
	if !ok || pend.pool != pool || pend.provider != prov {
		iapRefuse(w, http.StatusBadRequest, `<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Error 400 (Bad Request)</title><p><b>400.</b> <ins>That's an error.</ins><p>The sign-in request is unknown or expired. Open the app again.`)
		return
	}
	p, ok := g.WorkforceProvider(pool)
	if !ok || p.ID != prov || p.Kind != wif.KindSAML {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: the workforce pool's provider is not active")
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
	attrs, err := wif.ApplyWorkforce(p.Mapping, p.Condition, a.Map())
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
	pend.who = iapWho{email: email, principal: principal, pool: pool, saml: a.Attributes}
	pend.ttl = p.SessionTTL
	if !a.SessionNotOnOrAfter.IsZero() {
		if d := a.SessionNotOnOrAfter.Sub(now); pend.ttl == 0 || d < pend.ttl {
			pend.ttl = d
		}
	}
	if pend.ttl <= 0 && !a.SessionNotOnOrAfter.IsZero() {
		iapRefuse(w, http.StatusUnauthorized, "Invalid IAP credentials: the assertion's session has ended")
		return
	}
	pend.expires = now.Add(2 * time.Minute)
	t := s.iapRemember(s.lb.iap.ticketMap(), pend)
	w.Header().Set("Location", pend.origin+iapAuthPath+"?"+url.Values{"gcp-iap-ticket": {t}}.Encode())
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusFound)
}
