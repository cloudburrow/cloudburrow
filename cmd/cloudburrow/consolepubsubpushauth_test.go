package main

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
)

// Create subscription's Enable authentication (Service account, Audience)
// and Enable payload unwrapping (Write metadata), under Push (#2341): set
// on create, prefilled and changed on Edit subscription, cleared there,
// dropped with Pull, and refused with no endpoint on the topic page's form.
func TestPubSubPushAuthenticationAndUnwrappingOnThePages(t *testing.T) {
	ctx := context.Background()
	const project = "auth-pages"
	addr, c := pubsubEditFixture(t, project)
	subs := pubsubSubscriptionsProvider{endpoint: addr}
	topic := "projects/" + project + "/topics/t"
	if _, err := c.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	get := func(name string) *pubsubpb.PushConfig {
		t.Helper()
		s, err := c.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: name})
		if err != nil {
			t.Fatal(err)
		}
		return s.GetPushConfig()
	}
	_, sf := subs.CreateForm()
	shows := map[string]string{}
	for _, f := range sf {
		shows[f.Name] = f.ShowWhen
	}
	for n, want := range map[string]string{"pushAuth": "deliveryType=Push", "pushServiceAccount": "deliveryType=Push&pushAuth",
		"pushAudience": "deliveryType=Push&pushAuth", "pushNoWrapper": "deliveryType=Push", "pushWriteMetadata": "deliveryType=Push&pushNoWrapper"} {
		if shows[n] != want {
			t.Errorf("%s shows when %q, want %q", n, shows[n], want)
		}
	}

	const sa = "pusher@auth-pages.iam.gserviceaccount.com"
	v := pageDefaults(sf)
	v["name"], v["topic"], v["deliveryType"], v["pushEndpoint"] = "authed", "t", deliveryPush, "https://push.example/h"
	v["pushAuth"], v["pushServiceAccount"], v["pushAudience"] = "true", sa, "my-audience"
	v["pushNoWrapper"], v["pushWriteMetadata"] = "true", "true"
	name, err := subs.Create(ctx, project, v)
	if err != nil {
		t.Fatal(err)
	}
	p := get(name)
	if p.GetOidcToken().GetServiceAccountEmail() != sa || p.GetOidcToken().GetAudience() != "my-audience" ||
		p.GetNoWrapper() == nil || !p.GetNoWrapper().GetWriteMetadata() {
		t.Errorf("Create made %v", p)
	}

	// With Pull chosen the typed choices are not sent.
	v["name"], v["deliveryType"] = "pulled", deliveryPull
	pulled, err := subs.Create(ctx, project, v)
	if err != nil {
		t.Fatal(err)
	}
	if p := get(pulled); p.GetOidcToken() != nil || p.GetNoWrapper() != nil {
		t.Errorf("Pull with the push choices typed made %v", p)
	}

	// Edit subscription prefills them, and saving unchanged sends nothing.
	form := pubsubEditOf(t, subs, project, name)
	got := pubsubSubmitted(form)
	for k, want := range map[string]string{"pushAuth": "true", "pushServiceAccount": sa, "pushAudience": "my-audience",
		"pushNoWrapper": "true", "pushWriteMetadata": "true"} {
		if got[k] != want {
			t.Errorf("Edit prefills %s = %q, want %q", k, got[k], want)
		}
	}
	if err := subs.Edit(ctx, project, []string{name}, got); err != nil {
		t.Fatalf("saving unchanged: %v", err)
	}
	// The audience emptied (the endpoint by default) and Write metadata
	// off; then authentication and unwrapping off.
	got["pushAudience"], got["pushWriteMetadata"] = "", "false"
	if err := subs.Edit(ctx, project, []string{name}, got); err != nil {
		t.Fatal(err)
	}
	if p := get(name); p.GetOidcToken().GetServiceAccountEmail() != sa || p.GetOidcToken().GetAudience() != "" ||
		p.GetNoWrapper() == nil || p.GetNoWrapper().GetWriteMetadata() || p.GetPushEndpoint() != "https://push.example/h" {
		t.Errorf("after the first edit: %v", p)
	}
	got["pushAuth"], got["pushNoWrapper"] = "false", "false"
	if err := subs.Edit(ctx, project, []string{name}, got); err != nil {
		t.Fatal(err)
	}
	if p := get(name); p.GetOidcToken() != nil || p.GetNoWrapper() != nil || p.GetPushEndpoint() != "https://push.example/h" {
		t.Errorf("after turning both off: %v", p)
	}
	// Turned on again on a push subscription made without them.
	got["pushAuth"], got["pushNoWrapper"] = "true", "true"
	if err := subs.Edit(ctx, project, []string{name}, got); err != nil {
		t.Fatal(err)
	}
	if p := get(name); p.GetOidcToken().GetServiceAccountEmail() != sa || p.GetNoWrapper() == nil {
		t.Errorf("after turning both on: %v", p)
	}

	// The topic page's form takes them with an endpoint, and refuses
	// them without one.
	tf := subscriptionCreateFields()
	tv := pageDefaults(tf)
	tv["name"], tv["pushAuth"] = "no-endpoint", "true"
	if _, err := subscriptionFromForm(project, topic, tv); err == nil || !strings.Contains(err.Error(), "need a push endpoint") {
		t.Errorf("authentication with no endpoint = %v", err)
	}
	tv["pushEndpoint"], tv["pushNoWrapper"] = "https://push.example/t", "true"
	s, err := subscriptionFromForm(project, topic, tv)
	if err != nil || s.GetPushConfig().GetOidcToken() == nil || s.GetPushConfig().GetNoWrapper() == nil ||
		s.GetPushConfig().GetNoWrapper().GetWriteMetadata() {
		t.Errorf("the topic page's form made %v, %v", s.GetPushConfig(), err)
	}
}
