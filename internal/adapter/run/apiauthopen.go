package run

import (
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/registry"
)

// OpenPath reports a request on the Run port that the generic credential
// check (internal/apiauth, #3413) leaves to its handler: one Google serves
// without an OAuth credential, or one whose handler checks a credential
// the generic check cannot read (Basic credentials, a registry token).
//
//   - the Docker registry's paths, which answer Google's registry token
//     challenge themselves (registry.Auth): every request needs
//     credentials the instance accepts, but a pull of a repository
//     allUsers may pull;
//   - Artifact Registry's package formats (pip, npm, Maven, Go, apt, yum,
//     KFP) and Secure Source Manager's git URLs, whose clients send
//     Basic credentials (oauth2accesstoken, _json_key) as well as Bearer
//     ones: their handlers check them, and serve a request with none only
//     a read of a repository allUsers may read (pkgauth.go);
//   - a function's source upload and download URLs, which Google signs,
//     so they take an unauthenticated PUT and GET;
//   - a Cloud Build webhook trigger's :webhook, which takes its API key
//     and secret (https://docs.cloud.google.com/build/docs/automate-builds-webhook-events,
//     re-read 2026-12-24);
//   - Developer Connect's OAuth start and redirect, which a browser
//     follows;
//   - a push of the instance's own Pub/Sub subscriptions to the
//     endpoints Cloud Build's and Eventarc's events are delivered to, when
//     it carries the push's OIDC token (PushAuthorized); a push without
//     one needs another credential the instance issued, as every call.
func OpenPath(r *http.Request) bool {
	p := r.URL.Path
	switch {
	case registry.IsRegistryPath(p),
		strings.HasPrefix(p, uploadPrefix), strings.HasPrefix(p, downloadPrefix),
		webhookTarget.MatchString(p),
		p == DeveloperConnectOAuthStartPath, p == DeveloperConnectOAuthRedirectPath,
		IsSourceManagerGitPath(p):
		return true
	case strings.HasPrefix(p, cloudBuildPushPrefix), strings.HasPrefix(p, eventarcPushPrefix):
		return PushAuthorized(r)
	}
	// A format request is the format handler's to check, which only
	// serves it with the registry's store (servePackages).
	if _, _, ok := resolvePkgRequest(r); ok && RegistryStore() != nil {
		return true
	}
	return false
}

// PushTokenVerifier is the audience of an ID token this instance signed,
// and whether it did and the token is live (metadata.Credentials'
// IDTokenClaims).
type PushTokenVerifier func(tok string) (audience string, ok bool)

var pushVerifier atomic.Pointer[PushTokenVerifier]

// UsePushTokenVerifier sets the check of a push's OIDC token; nil accepts
// none, so a push needs another credential.
func UsePushTokenVerifier(v PushTokenVerifier) {
	if v == nil {
		pushVerifier.Store(nil)
		return
	}
	pushVerifier.Store(&v)
}

// PushAuthorized reports whether a push to a Cloud Build or Eventarc push
// endpoint carries the OIDC token the instance's Pub/Sub sends for the
// endpoint's subscription (PushSubscription, made with an OIDC token whose
// audience is the endpoint): an ID token this instance signed, whose
// audience is this endpoint. Google's push to an authenticated endpoint
// is checked the same way, by the token's signature and audience
// (https://docs.cloud.google.com/pubsub/docs/authenticate-push-subscriptions,
// re-read 2026-12-24).
func PushAuthorized(r *http.Request) bool {
	v := pushVerifier.Load()
	if v == nil || r.Method != http.MethodPost {
		return false
	}
	tok, _ := apiauth.BearerOf(r.Header.Values("Authorization"))
	if tok == "" {
		return false
	}
	aud, ok := (*v)(tok)
	if !ok {
		return false
	}
	u, err := url.Parse(aud)
	return err == nil && u.Path != "" && u.Path == r.URL.Path
}
