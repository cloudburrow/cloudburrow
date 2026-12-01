package compute

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/iapattr"
)

// IAP's attribute propagation on the load balancer's proxy (#2298),
// internal/iapattr has the expression and the encodings: with
// applicationSettings.attributePropagationSettings enabled, the attributes
// its expression selects (from the session's SAML attributes, a workforce
// sign-in's, and attributes.iap_attributes) reach the backend in each
// output credential it names:
//
//   - HEADER: x-goog-iap-attr-NAME (NAME alone when strict), URL-escaped
//     and comma-joined;
//   - JWT: the x-goog-iap-jwt-assertion's additional_claims;
//   - RCTOKEN: the RCToken's additional_claims. The RCToken is the
//     service-mesh token of applicationSettings.csmSettings
//     (service-mesh/docs/security/iap-integration): an ES256 JWT from
//     https://cloud.google.com/iap, signed with the same keys, with
//     audience csmSettings.rctokenAud, sent as "Ingress-Authorization:
//     Istio TOKEN"; it is sent whenever rctokenAud is set, with
//     additional_claims only when RCTOKEN is an output credential.
//
// Over 5,000 bytes of encoded names and values across the credentials
// refuses the request with 401. attributes.iap_attributes' timestamp is
// the request's time in RFC 3339 (Google does not show its format:
// UNVERIFIED (docs re-read 2026-11-29:
// https://docs.cloud.google.com/iap/docs/saml-attribute-propagation)),
// and device_id is left out: no device is known on this machine.

// iapRCTokenHeader carries the RCToken.
const iapRCTokenHeader = "Ingress-Authorization"

var iapExprCache sync.Map // expression -> *iapattr.Program

func iapProgram(expr string) (*iapattr.Program, error) {
	if p, ok := iapExprCache.Load(expr); ok {
		return p.(*iapattr.Program), nil
	}
	p, err := iapattr.Compile(expr)
	if err != nil {
		return nil, err
	}
	iapExprCache.Store(expr, p)
	return p, nil
}

// iapPropagation is what a request's attributes go out as.
type iapPropagation struct {
	attrs []iapattr.Attribute
	creds map[string]bool
	// rcAud is csmSettings.rctokenAud, "" for no RCToken.
	rcAud string
}

// iapPropagate evaluates the settings' attribute propagation for who.
func iapPropagate(settings obj, who iapWho, now time.Time) (iapPropagation, error) {
	app := objOf(settings["applicationSettings"])
	out := iapPropagation{rcAud: str(objOf(app["csmSettings"]), "rctokenAud"), creds: map[string]bool{}}
	ap := objOf(app["attributePropagationSettings"])
	if ap == nil || ap["enable"] != true || str(ap, "expression") == "" {
		return out, nil
	}
	for _, c := range strs(ap, "outputCredentials") {
		out.creds[c] = true
	}
	if len(out.creds) == 0 {
		return out, nil
	}
	prg, err := iapProgram(str(ap, "expression"))
	if err != nil {
		return out, err
	}
	saml, err := iapattr.SAMLAttributes(who.saml)
	if err != nil {
		return out, err
	}
	in := iapattr.Input{SAML: saml, IAP: iapattr.IAPAttributes(who.email, "", now.UTC().Format(time.RFC3339))}
	if out.attrs, err = prg.Eval(in); err != nil {
		return out, err
	}
	n := 0
	for _, c := range []string{iapattr.Header, iapattr.JWT, iapattr.RCToken} {
		if out.creds[c] && (c != iapattr.RCToken || out.rcAud != "") {
			n++
		}
	}
	if size := iapattr.OutputSize(out.attrs, n); size > iapattr.MaxOutput {
		return out, fmt.Errorf("the propagated attributes are %d bytes encoded; at most %d are sent", size, iapattr.MaxOutput)
	}
	return out, nil
}

// setHeaders puts the HEADER credential's attributes on r.
func (p iapPropagation) setHeaders(r *http.Request) {
	if !p.creds[iapattr.Header] {
		return
	}
	set := map[string]bool{}
	for _, a := range p.attrs {
		name, value := iapattr.HeaderField(a)
		k := http.CanonicalHeaderKey(name)
		if set[k] {
			// The same name selected twice: one header, its values joined.
			r.Header.Set(name, r.Header.Get(name)+","+value)
			continue
		}
		set[k] = true
		r.Header.Set(name, value) // replaces any the client sent
	}
}
