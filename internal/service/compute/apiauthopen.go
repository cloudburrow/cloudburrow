package compute

import (
	"net/http"
	"strings"
)

// OpenPath reports a request on the Compute port that the credential
// check (internal/apiauth, #3413) leaves to its handler: what Google
// publishes without credentials, a browser's sign-in redirects, and what
// a VM's or a proxy's own agent fetches.
//
//   - the customer-supplied key wrapping certificate, Google-managed
//     certificates' authority and IAP's signed-header keys, which Google
//     publishes;
//   - IAP's OAuth redirect and a workforce provider's sign-in callback,
//     which a browser follows;
//   - a VM's guest agent's polls under GuestPrefix, which carry the VM's
//     own token in the path (bgpspeakers.go);
//   - proxyless gRPC's xDS API and its bootstrap file, which the pods'
//     gRPC clients fetch before they have a channel (a follow-up of #3413
//     has them present their metadata token).
func OpenPath(r *http.Request) bool {
	p := r.URL.Path
	switch {
	case p == CSEKCertPath, p == LBCAPath, p == IAPKeysPath, p == XDSBootstrapPath,
		strings.HasPrefix(p, GuestPrefix),
		strings.HasPrefix(p, IAPRedirectPrefix), strings.HasPrefix(p, IAPWorkforceCallbackPrefix):
		return true
	}
	return r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") &&
		strings.HasPrefix(p, "/envoy.service.")
}
