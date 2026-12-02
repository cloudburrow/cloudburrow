//go:build browser

package browser

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/chromedp/chromedp"
)

// TestPubSubPushAuthenticationAndUnwrappingThroughThePages (#2341), in the
// storage shard, whose instance serves Pub/Sub. As Google's Create
// subscription page has them under Delivery type Push
// (https://docs.cloud.google.com/pubsub/docs/create-push-subscription,
// https://docs.cloud.google.com/pubsub/docs/payload-unwrapping): Enable
// authentication reveals Service account and Audience, and Enable payload
// unwrapping reveals Write metadata, none of them shown with Pull. Both
// checkboxes are reached and toggled with the keyboard. A subscription
// created there reads its token's account and audience and its unwrapping
// back on Edit subscription, which prefills them; Update with Write metadata
// cleared saves that. The Edit page with both on passes the WCAG 2.1 AA
// audit.
func TestPubSubPushAuthenticationAndUnwrappingThroughThePages(t *testing.T) {
	needService(t, "pubsub-subscriptions")
	p := open(t)
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	topic := "projects/" + project + "/topics/authed"
	sub := "projects/" + project + "/subscriptions/authed-sub"
	account := "pusher@" + project + ".iam.gserviceaccount.com"
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/pubsub"+q, `{"name":"authed","defaultSubscription":"false"}`); code != http.StatusOK {
		t.Fatalf("create a topic through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		consoleDo(t, http.MethodDelete, "/api/resources/pubsub-subscriptions"+q+"&name="+url.QueryEscape(sub), "")
		consoleDo(t, http.MethodDelete, "/api/resources/pubsub"+q+"&name="+url.QueryEscape(topic), "")
	})
	hidden := func(scope, id string) bool {
		t.Helper()
		var h bool
		p.eval(fmt.Sprintf(`(() => { const f = document.querySelector(%q); return !f || f.getClientRects().length === 0; })()`, scope+" #"+id), &h)
		return h
	}

	p.navigate("/pubsub/subscriptions/create" + q)
	p.waitFor(`document.querySelector("#view #f-deliveryType-1") !== null`)
	// Every section open, so the page's fields can be set.
	p.eval(`[...document.querySelectorAll("#view .create-step-body")].forEach((b) => { b.hidden = false; })`, nil)
	for _, id := range []string{"f-pushAuth", "f-pushNoWrapper", "f-pushServiceAccount", "f-pushWriteMetadata"} {
		if !hidden("#view", id) {
			t.Errorf("%s is shown with Pull", id)
		}
	}
	p.run(chromedp.Click(chromedp.CSS(`#view #f-deliveryType-1`)))
	if hidden("#view", "f-pushAuth") || hidden("#view", "f-pushNoWrapper") {
		t.Fatal("Delivery type Push does not offer Enable authentication and Enable payload unwrapping")
	}
	if !hidden("#view", "f-pushServiceAccount") || !hidden("#view", "f-pushAudience") || !hidden("#view", "f-pushWriteMetadata") {
		t.Error("Service account, Audience or Write metadata is shown before its checkbox is checked")
	}

	t.Run("keyboard", func(t *testing.T) {
		// Tab reaches each checkbox, and Space checks it and reveals its
		// fields, which Tab then reaches.
		p.tabTo(`a.id === "f-pushAuth"`)
		p.run(chromedp.KeyEvent(" "))
		p.waitFor(`document.querySelector("#view #f-pushAuth").checked && document.querySelector("#view #f-pushServiceAccount").getClientRects().length > 0`)
		p.tabTo(`a.id === "f-pushServiceAccount"`)
		p.tabTo(`a.id === "f-pushNoWrapper"`)
		p.run(chromedp.KeyEvent(" "))
		p.waitFor(`document.querySelector("#view #f-pushNoWrapper").checked && document.querySelector("#view #f-pushWriteMetadata").getClientRects().length > 0`)
		p.tabTo(`a.id === "f-pushWriteMetadata"`)
		p.run(chromedp.KeyEvent(" "))
		p.waitFor(`document.querySelector("#view #f-pushWriteMetadata").checked`)
		var labelled bool
		p.eval(`["f-pushAuth", "f-pushServiceAccount", "f-pushAudience", "f-pushNoWrapper", "f-pushWriteMetadata"].every((id) =>
			document.querySelector("#view label[for=" + id + "]") !== null)`, &labelled)
		if !labelled {
			t.Error("a field of Enable authentication or Enable payload unwrapping has no label")
		}
	})

	// Whatever the keyboard subtest left, the page's choices as typed.
	setField(p, "#view", "f-pushAuth", "true")
	setField(p, "#view", "f-pushNoWrapper", "true")
	setField(p, "#view", "f-pushWriteMetadata", "true")
	setField(p, "#view", "f-name", "authed-sub")
	setField(p, "#view", "f-topic", topic)
	setField(p, "#view", "f-pushEndpoint", "https://push.example/handler")
	setField(p, "#view", "f-pushServiceAccount", account)
	setField(p, "#view", "f-pushAudience", "my-audience")
	p.run(chromedp.Click(chromedp.CSS(`#view button[type="submit"]`)))
	p.waitFor(`location.pathname === "/pubsub/subscriptions"`)
	got := editDefaults(t, "pubsub-subscriptions", project, sub)
	for k, want := range map[string]string{"deliveryType": "Push", "pushEndpoint": "https://push.example/handler", "pushAuth": "true",
		"pushServiceAccount": account, "pushAudience": "my-audience", "pushNoWrapper": "true", "pushWriteMetadata": "true"} {
		if got[k] != want {
			t.Errorf("the subscription created in the browser reads %s = %q, want %q", k, got[k], want)
		}
	}

	auditScreens(t, []a11yPage{
		{"Edit subscription page, push authentication and unwrapping", "/pubsub/subscriptions/" + url.PathEscape(sub) + q + "&edit=1",
			settled + ` && document.querySelector("form.edit-page #f-pushWriteMetadata") !== null`, ""},
	})

	// Edit subscription prefills them; Update with Write metadata cleared.
	p.navigate("/pubsub/subscriptions/" + url.PathEscape(sub) + q)
	p.clickText("#view .page-actions button", "Edit")
	p.waitFor(`document.querySelector("form.edit-page #f-pushWriteMetadata") !== null`)
	var edit struct {
		Auth, Unwrap, Meta bool
		Account, Audience  string
	}
	p.eval(`(() => { const f = (id) => document.querySelector("form.edit-page #" + id);
		return { Auth: f("f-pushAuth").checked, Unwrap: f("f-pushNoWrapper").checked, Meta: f("f-pushWriteMetadata").checked,
			Account: f("f-pushServiceAccount").value, Audience: f("f-pushAudience").value }; })()`, &edit)
	if !edit.Auth || !edit.Unwrap || !edit.Meta || edit.Account != account || edit.Audience != "my-audience" {
		t.Errorf("Edit subscription opens with %+v", edit)
	}
	setField(p, "form.edit-page", "f-pushWriteMetadata", "false")
	p.run(chromedp.Click(chromedp.CSS(`form.edit-page button[type="submit"]`)))
	p.waitFor(`document.querySelector("form.edit-page") === null && document.querySelector("#view .page-actions") !== null`)
	if got := editDefaults(t, "pubsub-subscriptions", project, sub); got["pushWriteMetadata"] != "false" || got["pushNoWrapper"] != "true" ||
		got["pushAuth"] != "true" || got["pushServiceAccount"] != account {
		t.Errorf("after Update with Write metadata cleared the subscription reads %v", got)
	}
	if sent := p.sent(http.MethodPatch, "/api/resources/pubsub-subscriptions"); len(sent) != 1 {
		t.Errorf("Update sent %d PATCHes, want 1: %v", len(sent), sent)
	}
}
