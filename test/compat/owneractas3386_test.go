//go:build compat

package compat

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
)

// Naming the instance's own account for a service to mint its tokens
// needs the owner's credential (#3386): the token it mints would be the
// owner's, and is sent to whatever target the caller names. Since #3413
// every call needs a credential the instance issued, so a caller without
// one is refused before the account is looked at.

// instanceEmail is the instance's own account, as its metadata server
// names it.
func instanceEmail(t *testing.T, h *Harness) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+h.Endpoint(EnvMetadata)+"/computeMetadata/v1/instance/service-accounts/default/email", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	email := strings.TrimSpace(string(b))
	if resp.StatusCode != http.StatusOK || !strings.Contains(email, "@") {
		t.Fatalf("metadata server email: HTTP %d", resp.StatusCode)
	}
	return email
}

// covers: google.cloud.tasks.v2.CloudTasks/CreateTask
//
// TestTaskOIDCAsTheOwnerNeedsTheOwner (#3386): a task whose OIDC or OAuth
// token account is the instance's own account is created only with the
// instance's token: without a credential, and with a token the instance
// did not issue, it is refused Google's 401 (#3413), as every call is, so
// the owner's account is never minted for. Another account is created
// with the instance's token too.
func TestTaskOIDCAsTheOwnerNeedsTheOwner(t *testing.T) {
	h := New(t)
	c := tasksClient(t, h)
	ctx := h.Context()
	owner := instanceEmail(t, h)
	q := queue(t, h, c, "owner-actas-3386")
	req := func(account string, oauth bool) *cloudtaskspb.CreateTaskRequest {
		hr := &cloudtaskspb.HttpRequest{Url: "http://127.0.0.1:1/never"}
		if oauth {
			hr.AuthorizationHeader = &cloudtaskspb.HttpRequest_OauthToken{OauthToken: &cloudtaskspb.OAuthToken{ServiceAccountEmail: account}}
		} else {
			hr.AuthorizationHeader = &cloudtaskspb.HttpRequest_OidcToken{OidcToken: &cloudtaskspb.OidcToken{ServiceAccountEmail: account}}
		}
		return &cloudtaskspb.CreateTaskRequest{Parent: q, Task: &cloudtaskspb.Task{MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: hr}}}
	}
	const createTask = "google.cloud.tasks.v2.CloudTasks.CreateTask"
	_, err := c.CreateTask(noCredential(ctx), req(owner, false))
	wantCredentialRefused(t, "CreateTask with the owner's OIDC account, no credential", err, true, "cloudtasks.googleapis.com", createTask)
	_, err = c.CreateTask(noCredential(ctx), req(owner, true))
	wantCredentialRefused(t, "CreateTask with the owner's OAuth account, no credential", err, true, "cloudtasks.googleapis.com", createTask)
	_, err = c.CreateTask(foreign(ctx), req(owner, false))
	wantCredentialRefused(t, "CreateTask with the owner's OIDC account, a foreign token", err, false, "", "")
	task, err := c.CreateTask(authed(t, h, ctx), req(owner, false))
	if err != nil {
		t.Fatalf("CreateTask with the owner's account and its token: %v", err)
	}
	_ = c.DeleteTask(context.Background(), &cloudtaskspb.DeleteTaskRequest{Name: task.GetName()})
	other, err := c.CreateTask(ctx, req("invoker@"+h.Project()+".iam.gserviceaccount.com", false))
	if err != nil {
		t.Fatalf("CreateTask with another account, the instance's token: %v", err)
	}
	_ = c.DeleteTask(context.Background(), &cloudtaskspb.DeleteTaskRequest{Name: other.GetName()})
}

// covers: google.pubsub.v1.Subscriber/CreateSubscription
//
// TestPushOIDCAsTheOwnerNeedsTheOwner (#3386): a push subscription whose
// OIDC token account is the instance's own account is refused Google's
// 401 without a credential and with a token the instance did not issue
// (#3413); with the instance's token it is created.
func TestPushOIDCAsTheOwnerNeedsTheOwner(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvMetadata)
	c := pubsubClient(t, h)
	ctx := h.Context()
	owner := instanceEmail(t, h)
	tp := topic(t, h, c, "owner-actas-3386")
	sub := "projects/" + h.Project() + "/subscriptions/owner-actas-3386"
	s := &pubsubpb.Subscription{Name: sub, Topic: tp, PushConfig: &pubsubpb.PushConfig{PushEndpoint: "http://127.0.0.1:1/push",
		AuthenticationMethod: &pubsubpb.PushConfig_OidcToken_{OidcToken: &pubsubpb.PushConfig_OidcToken{ServiceAccountEmail: owner}}}}
	_, err := c.SubscriptionAdminClient.CreateSubscription(noCredential(ctx), s)
	wantCredentialRefused(t, "CreateSubscription with the owner's push account, no credential", err, true,
		"pubsub.googleapis.com", "google.pubsub.v1.Subscriber.CreateSubscription")
	_, err = c.SubscriptionAdminClient.CreateSubscription(foreign(ctx), s)
	wantCredentialRefused(t, "CreateSubscription with the owner's push account, a foreign token", err, false, "", "")
	if _, err := c.SubscriptionAdminClient.CreateSubscription(authed(t, h, ctx), s); err != nil {
		t.Fatalf("CreateSubscription with the owner's push account and its token: %v", err)
	}
	_ = c.SubscriptionAdminClient.DeleteSubscription(context.Background(), &pubsubpb.DeleteSubscriptionRequest{Subscription: sub})
}
