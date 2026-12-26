package compute

import (
	"net/http"
	"strings"
)

// OpenPath reports a request on the Compute port that the credential
// check (internal/apiauth, #3413) leaves to its handler: what Google
// publishes without credentials, a browser's sign-in redirects, and a
// VM's own guest, which presents its instance's token. Each is one Google
// serves without an OAuth credential (re-read 2026-12-24):
//
//   - CSEKCertPath: the certificate a customer-supplied key is wrapped
//     with, which Google publishes at
//     https://cloud-certs.storage.googleapis.com/google-cloud-csek-ingress.pem
//     (https://docs.cloud.google.com/compute/docs/disks/customer-supplied-encryption#rsa-encryption);
//   - LBCAPath: the certificate authority Google-managed certificates
//     chain to here, a public certificate as the public CAs' roots are;
//   - IAPKeysPath: the keys IAP's signed headers verify with, which
//     Google publishes at https://www.gstatic.com/iap/verify/public_key-jwk
//     (https://docs.cloud.google.com/iap/docs/signed-headers-howto);
//   - IAPRedirectPrefix and IAPWorkforceCallbackPrefix: IAP's OAuth
//     redirect URI and a workforce provider's sign-in callback, which a
//     browser follows in the middle of signing in, before it holds a
//     credential, and which check the sign-in's own state;
//   - GuestPrefix: a VM's guest reading its own metadata, Google's
//     metadata server, which a VM reads without a credential
//     (https://docs.cloud.google.com/compute/docs/metadata/querying-metadata);
//     here the path carries the instance's own token, which the instance
//     issued its VM, and a wrong one is answered 404.
//
// The xDS API of proxyless gRPC (envoy.service.*) and its bootstrap file
// are not open: Google's Traffic Director (trafficdirector.googleapis.com)
// takes a client's credential, its VM's or pod's service account token
// (the bootstrap's google_default channel credentials), so here a client
// presents one the instance issued: the metadata token of its VM or pod,
// the owner's for a proxy the CLI runs, or a self-signed JWT of a service
// account key in the TLS bootstrap's jwt_token_file call credentials
// (serveXDSBootstrap's jwt-token-file).
func OpenPath(r *http.Request) bool {
	p := r.URL.Path
	switch {
	case p == CSEKCertPath, p == LBCAPath, p == IAPKeysPath,
		strings.HasPrefix(p, GuestPrefix),
		strings.HasPrefix(p, IAPRedirectPrefix), strings.HasPrefix(p, IAPWorkforceCallbackPrefix):
		return !isGRPC(r)
	}
	return false
}

// isGRPC reports a gRPC request, which none of the open paths is.
func isGRPC(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}
