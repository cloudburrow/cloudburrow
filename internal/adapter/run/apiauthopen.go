package run

import (
	"net/http"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/registry"
)

// OpenPath reports a request on the Run port that the generic credential
// check (internal/apiauth, #3413) leaves to its handler: one Google serves
// without an OAuth credential, or one that authenticates itself.
//
//   - the Docker registry's paths, which answer Google's registry token
//     challenge themselves (registry.Auth);
//   - a function's source upload and download URLs, which Google signs,
//     so they take an unauthenticated PUT and GET;
//   - a Cloud Build webhook trigger's :webhook, which takes its API key
//     and secret (https://docs.cloud.google.com/build/docs/automate-builds-webhook-events,
//     re-read 2026-12-24);
//   - Developer Connect's OAuth start and redirect, which a browser
//     follows;
//   - the push endpoints the instance's own Pub/Sub subscriptions deliver
//     Cloud Build's and Eventarc's events to;
//   - Secure Source Manager's git URLs and Artifact Registry's package
//     formats (pip, npm, Maven, Go, apt, yum, KFP), which keep their own
//     checks for now (a follow-up of #3413 makes them need a credential,
//     as Google's do for a repository that is not public).
func OpenPath(r *http.Request) bool {
	p := r.URL.Path
	switch {
	case registry.IsRegistryPath(p),
		strings.HasPrefix(p, uploadPrefix), strings.HasPrefix(p, downloadPrefix),
		webhookTarget.MatchString(p),
		p == DeveloperConnectOAuthStartPath, p == DeveloperConnectOAuthRedirectPath,
		strings.HasPrefix(p, cloudBuildPushPrefix), strings.HasPrefix(p, eventarcPushPrefix),
		IsSourceManagerGitPath(p):
		return true
	}
	if _, _, ok := resolvePkgRequest(r); ok {
		return true
	}
	return false
}
