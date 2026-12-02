package main

// Create subscription's and Edit subscription's Enable authentication
// (Service account, Audience) and Enable payload unwrapping (Write
// metadata), under Delivery type Push, as Google's pages have them
// (https://docs.cloud.google.com/pubsub/docs/create-push-subscription and
// https://docs.cloud.google.com/pubsub/docs/payload-unwrapping, read
// 2026-11-30): push_config.oidc_token and push_config.no_wrapper, which
// Pub/Sub's front acts on for each push (internal/pubsubfront/pushauth.go,
// #2341).

import (
	"errors"
	"maps"
	"strconv"
	"strings"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// pushAuthKeys are the fields' names, in the page's order.
var pushAuthKeys = []string{"pushAuth", "pushServiceAccount", "pushAudience", "pushNoWrapper", "pushWriteMetadata"}

// pushAuthFields are the five fields, shown while show holds ("" for
// always), under section.
func pushAuthFields(show, section string) []console.Field {
	and := func(cond string) string {
		if show == "" {
			return cond
		}
		return show + "&" + cond
	}
	return []console.Field{
		{Name: "pushAuth", Label: "Enable authentication", Type: "checkbox", Default: "false", Section: section, ShowWhen: show,
			Help: "Each push carries an Authorization header: Bearer, an OpenID Connect ID token of the service account. " +
				"This instance signs it, so it verifies against the instance's certificates (its metadata server's /certs), never Google's."},
		{Name: "pushServiceAccount", Label: "Service account", Type: "text", Section: section, ShowWhen: and("pushAuth"),
			Help: "Optional: the email of the service account the token is for; the Pub/Sub service agent, " +
				"service-PROJECT_NUMBER@gcp-sa-pubsub.iam.gserviceaccount.com, when empty. Setting it needs " +
				"iam.serviceAccounts.actAs on the account, and each push needs the Pub/Sub service agent to hold " +
				"iam.serviceAccounts.getOpenIdToken on it: it does on this project's accounts; on another project's, " +
				"grant it Service Account Token Creator."},
		{Name: "pushAudience", Label: "Audience", Type: "text", Section: section, ShowWhen: and("pushAuth"),
			Help: "Optional: the token's aud claim, a single string the endpoint checks; the endpoint URL when empty."},
		{Name: "pushNoWrapper", Label: "Enable payload unwrapping", Type: "checkbox", Default: "false", Section: section, ShowWhen: show,
			Help: "Strips the message of all its metadata: the message data is the request's body, with no JSON wrapper and no Content-Type."},
		{Name: "pushWriteMetadata", Label: "Write metadata", Type: "checkbox", Default: "false", Section: section, ShowWhen: and("pushNoWrapper"),
			Help: "Adds the removed metadata back as headers: x-goog-pubsub-subscription-name, x-goog-pubsub-message-id, " +
				"x-goog-pubsub-publish-time and x-goog-pubsub-ordering-key, and each attribute as a header of its own " +
				"(a Content-Type attribute sets the media type)."},
	}
}

// pushAuthDefaults are the fields' values for a push config.
func pushAuthDefaults(p *pubsubpb.PushConfig) map[string]string {
	o, nw := p.GetOidcToken(), p.GetNoWrapper()
	return map[string]string{
		"pushAuth": strconv.FormatBool(o != nil), "pushServiceAccount": o.GetServiceAccountEmail(), "pushAudience": o.GetAudience(),
		"pushNoWrapper": strconv.FormatBool(nw != nil), "pushWriteMetadata": strconv.FormatBool(nw.GetWriteMetadata()),
	}
}

// applyPushAuth sets the OIDC token and the payload wrapper the fields
// describe on p. A form posted without a field (an older page) leaves what
// it sets as it is.
func applyPushAuth(p *pubsubpb.PushConfig, values map[string]string) {
	if v, ok := values["pushAuth"]; ok {
		p.AuthenticationMethod = nil
		if v == "true" {
			p.AuthenticationMethod = &pubsubpb.PushConfig_OidcToken_{OidcToken: &pubsubpb.PushConfig_OidcToken{
				ServiceAccountEmail: strings.TrimSpace(values["pushServiceAccount"]),
				Audience:            strings.TrimSpace(values["pushAudience"])}}
		}
	}
	if v, ok := values["pushNoWrapper"]; ok {
		switch {
		case v == "true":
			p.Wrapper = &pubsubpb.PushConfig_NoWrapper_{NoWrapper: &pubsubpb.PushConfig_NoWrapper{
				WriteMetadata: values["pushWriteMetadata"] == "true"}}
		case p.GetNoWrapper() != nil:
			p.Wrapper = nil
		}
	}
}

// errPushAuthWithoutEndpoint refuses authentication or unwrapping on a
// subscription with no push endpoint: they configure pushes, and a pull
// subscription makes none.
var errPushAuthWithoutEndpoint = errors.New("Enable authentication and Enable payload unwrapping need a push endpoint")

// pushAuthWithoutEndpoint reports whether the form turns either on.
func pushAuthWithoutEndpoint(values map[string]string) bool {
	return values["pushAuth"] == "true" || values["pushNoWrapper"] == "true"
}

// insertFieldsAfter is fields with more after the one named after, or at
// the end when there is none.
func insertFieldsAfter(fields []console.Field, after string, more ...console.Field) []console.Field {
	for i, f := range fields {
		if f.Name == after {
			out := append(append(append([]console.Field{}, fields[:i+1]...), more...), fields[i+1:]...)
			return out
		}
	}
	return append(fields, more...)
}

// samePushConfig reports whether a and b push alike: the same endpoint,
// attributes, OIDC token and wrapper, a nil config being one with none.
func samePushConfig(a, b *pubsubpb.PushConfig) bool {
	if a.GetPushEndpoint() != b.GetPushEndpoint() || !maps.Equal(a.GetAttributes(), b.GetAttributes()) {
		return false
	}
	ao, bo := a.GetOidcToken(), b.GetOidcToken()
	if (ao == nil) != (bo == nil) || ao.GetServiceAccountEmail() != bo.GetServiceAccountEmail() || ao.GetAudience() != bo.GetAudience() {
		return false
	}
	an, bn := a.GetNoWrapper(), b.GetNoWrapper()
	return (an == nil) == (bn == nil) && an.GetWriteMetadata() == bn.GetWriteMetadata()
}
