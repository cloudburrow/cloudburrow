//go:build compat

package compat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
)

// TestIAMEnforcementPubSubPushSigner (#2341), with --iam-enforcement=on,
// through the official Pub/Sub and IAM admin clients and a push endpoint on
// this machine. Google's push authentication page
// (https://docs.cloud.google.com/pubsub/docs/authenticate-push-subscriptions):
// the Pub/Sub service agent "must have the iam.serviceAccounts.getOpenIdToken
// permission or a Service Account Token Creator role ... on the push auth
// service account (or on any ancestor resource, such as the project, of the
// push auth service account)"; Cloud Run's Pub/Sub tutorial
// (https://docs.cloud.google.com/run/docs/tutorials/pubsub): a project
// created after April 8, 2021 needs no grant, as its agent "has the
// roles/pubsub.serviceAgent role with identical permissions". So:
//   - an account of the subscription's project is pushed with its token, no
//     grant made;
//   - another project's account is not pushed until the agent is granted
//     Service Account Token Creator on it, and then its message is;
//   - an account disabled after the subscription was set gets no push until
//     it is enabled, and a deleted one none until it is undeleted, the
//     messages kept and delivered then (IAM: a disabled or deleted account
//     cannot be used; Pub/Sub documents nothing more).
//
// covers: google.pubsub.v1.Subscriber/CreateSubscription, google.pubsub.v1.Publisher/Publish
func TestIAMEnforcementPubSubPushSigner(t *testing.T) {
	h := New(t)
	endpoint := h.Endpoint(EnvPubSub)
	h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	// The test waits on retried pushes for minutes: h.Context is 60s.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	base, got := podReachableEndpoint(t)
	project := iamProject(t, h, "pssign-")
	elsewhere := iamProject(t, h, "pssigo-")
	c, err := pubsub.NewClient(ctx, project, grpcAs(stripScheme(endpoint), "")...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	topic := "projects/" + project + "/topics/signed"
	if _, err := c.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	t.Cleanup(func() {
		_ = c.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: topic})
	})
	same := newServiceAccount(t, h, project, "same")
	other := newServiceAccount(t, h, elsewhere, "other")
	for id, sa := range map[string]*adminpb.ServiceAccount{"same": same, "other": other} {
		name := "projects/" + project + "/subscriptions/signed-" + id
		if _, err := c.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: name, Topic: topic,
			PushConfig: &pubsubpb.PushConfig{PushEndpoint: base + "/" + id, AuthenticationMethod: &pubsubpb.PushConfig_OidcToken_{
				OidcToken: &pubsubpb.PushConfig_OidcToken{ServiceAccountEmail: sa.GetEmail()}}}}); err != nil {
			t.Fatalf("CreateSubscription %s: %v", id, err)
		}
		t.Cleanup(func() {
			_ = c.SubscriptionAdminClient.DeleteSubscription(context.Background(), &pubsubpb.DeleteSubscriptionRequest{Subscription: name})
		})
	}
	pub := c.Publisher(topic)
	t.Cleanup(pub.Stop)
	publish := func(data string) {
		t.Helper()
		if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(data)}).Get(ctx); err != nil {
			t.Fatalf("Publish %s: %v", data, err)
		}
	}
	// email is the token's email claim (verified by
	// TestPubSubPushOIDCAndPayloadUnwrapping; read here).
	email := func(p pushed) string {
		parts := strings.Split(strings.TrimPrefix(p.header.Get("Authorization"), "Bearer "), ".")
		if len(parts) != 3 {
			return ""
		}
		b, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var cl struct{ Email string }
		_ = json.Unmarshal(b, &cl)
		return cl.Email
	}
	data := func(p pushed) string {
		var env struct{ Message struct{ Data []byte } }
		_ = json.Unmarshal(p.body, &env)
		return string(env.Message.Data)
	}
	// await waits for a push of want to path.
	await := func(what, path, want string, within time.Duration) {
		t.Helper()
		deadline := time.After(within)
		for {
			select {
			case p := <-got:
				if p.path == "/"+path && data(p) == want {
					acct := same.GetEmail()
					if path == "other" {
						acct = other.GetEmail()
					}
					if email(p) != acct {
						t.Errorf("%s: pushed with a token of %q, want %s", what, email(p), acct)
					}
					return
				}
			case <-deadline:
				t.Fatalf("%s: %s did not reach /%s in %s", what, want, path, within)
			}
		}
	}
	// held fails on a push of want to path within d.
	held := func(what, path, want string, d time.Duration) {
		t.Helper()
		deadline := time.After(d)
		for {
			select {
			case p := <-got:
				if p.path == "/"+path && data(p) == want {
					t.Fatalf("%s: %s was pushed to /%s with a token of %q", what, want, path, email(p))
				}
			case <-deadline:
				return
			}
		}
	}

	// The same project's account: no grant needed. Another project's: held.
	publish("m1")
	await("the same project's account", "same", "m1", 90*time.Second)
	held("another project's account with no grant", "other", "m1", 20*time.Second)
	grantOn(t, h, other.GetName(), "roles/iam.serviceAccountTokenCreator", "serviceAccount:"+pubsubAgent1998(t, h, project))
	await("another project's account after the agent's grant", "other", "m1", 120*time.Second)

	adm := iamAdmin(t, h)
	// Disabled after the subscription was set: held until enabled. A
	// token minted before is reused for seconds only.
	if err := adm.DisableServiceAccount(ctx, &adminpb.DisableServiceAccountRequest{Name: same.GetName()}); err != nil {
		t.Fatalf("DisableServiceAccount: %v", err)
	}
	time.Sleep(12 * time.Second)
	publish("m2")
	await("the other account, still live", "other", "m2", 90*time.Second)
	held("a disabled account", "same", "m2", 20*time.Second)
	if err := adm.EnableServiceAccount(ctx, &adminpb.EnableServiceAccountRequest{Name: same.GetName()}); err != nil {
		t.Fatalf("EnableServiceAccount: %v", err)
	}
	await("the account enabled again", "same", "m2", 120*time.Second)

	// Deleted: held until undeleted, under the same identity.
	if err := adm.DeleteServiceAccount(ctx, &adminpb.DeleteServiceAccountRequest{Name: same.GetName()}); err != nil {
		t.Fatalf("DeleteServiceAccount: %v", err)
	}
	time.Sleep(12 * time.Second)
	publish("m3")
	await("the other account, still live", "other", "m3", 90*time.Second)
	held("a deleted account", "same", "m3", 20*time.Second)
	if _, err := adm.UndeleteServiceAccount(ctx, &adminpb.UndeleteServiceAccountRequest{
		Name: "projects/-/serviceAccounts/" + same.GetUniqueId()}); err != nil {
		t.Fatalf("UndeleteServiceAccount: %v", err)
	}
	await("the account undeleted", "same", "m3", 120*time.Second)
}
