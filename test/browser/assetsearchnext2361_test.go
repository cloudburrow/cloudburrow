//go:build browser

package browser

import (
	"context"
	"fmt"
	"strings"
	"testing"

	admin "cloud.google.com/go/iam/admin/apiv1"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
)

// TestAssetSearchNextThroughThePage (#2361), in the storage shard: the
// Asset Inventory's Resource tab sorts (searchAllResources' orderBy),
// finds a resource by a tag it inherits (effectiveTagValues) and shows its
// tags and effective tags with the resource each is attached to; and the
// Feeds tab makes a Relationship feed with relationship types, which the
// API refuses for a type the asset types do not start.
func TestAssetSearchNextThroughThePage(t *testing.T) {
	needService(t, "iam")
	ctx := context.Background()
	project := uniqueProject(t)
	opts := rmClientOptions(t)
	iamc, err := admin.NewIamClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = iamc.Close() })
	for _, id := range []string{"sortbot-a", "sortbot-b"} {
		if _, err := iamc.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/" + project, AccountId: id,
			ServiceAccount: &adminpb.ServiceAccount{DisplayName: id}}); err != nil {
			t.Fatalf("CreateServiceAccount %s: %v", id, err)
		}
	}
	keys, err := resourcemanager.NewTagKeysClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	values, err := resourcemanager.NewTagValuesClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := resourcemanager.NewTagBindingsClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = keys.Close(); _ = values.Close(); _ = bindings.Close() })
	kop, err := keys.CreateTagKey(ctx, &rmpb.CreateTagKeyRequest{TagKey: &rmpb.TagKey{Parent: "projects/" + project, ShortName: "stage"}})
	if err != nil {
		t.Fatalf("CreateTagKey: %v", err)
	}
	key, err := kop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateTagKey: %v", err)
	}
	vop, err := values.CreateTagValue(ctx, &rmpb.CreateTagValueRequest{TagValue: &rmpb.TagValue{Parent: key.GetName(), ShortName: "golden"}})
	if err != nil {
		t.Fatalf("CreateTagValue: %v", err)
	}
	value, err := vop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateTagValue: %v", err)
	}
	target := "//cloudresourcemanager.googleapis.com/projects/" + project
	bop, err := bindings.CreateTagBinding(ctx, &rmpb.CreateTagBindingRequest{TagBinding: &rmpb.TagBinding{Parent: target, TagValue: value.GetName()}})
	if err == nil {
		_, err = bop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateTagBinding: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		for it := bindings.ListTagBindings(bg, &rmpb.ListTagBindingsRequest{Parent: target}); ; {
			b, err := it.Next()
			if err != nil {
				break
			}
			if op, err := bindings.DeleteTagBinding(bg, &rmpb.DeleteTagBindingRequest{Name: b.GetName()}); err == nil {
				_ = op.Wait(bg)
			}
		}
		if op, err := values.DeleteTagValue(bg, &rmpb.DeleteTagValueRequest{Name: value.GetName()}); err == nil {
			_, _ = op.Wait(bg)
		}
		if op, err := keys.DeleteTagKey(bg, &rmpb.DeleteTagKeyRequest{Name: key.GetName()}); err == nil {
			_, _ = op.Wait(bg)
		}
	})

	p := open(t)
	p.navigate("/iam-admin/asset-inventory?project=" + project)
	p.waitFor(`document.querySelector("#asset-overview-types") !== null`)
	p.clickText("#view [role=tab]", "Resource")
	p.waitFor(`document.querySelector("#asset-table") !== null`)

	// Sort: Name orders the two accounts a before b.
	p.eval(`(() => { document.querySelector("#asset-query").value = "name:sortbot*";
		document.querySelector("#asset-type-filter").value = "iam.googleapis.com/ServiceAccount";
		const o = document.querySelector("#asset-order"); o.value = "name"; return true; })()`, nil)
	p.clickText("#asset-search-form button", "Search")
	p.waitFor(`document.querySelectorAll("#asset-table tbody tr").length === 2`)
	var order []string
	p.eval(`[...document.querySelectorAll("#asset-table tbody tr")].map((r) => r.dataset.name.split("/").pop())`, &order)
	if len(order) != 2 || !strings.HasPrefix(order[0], "sortbot-a") || !strings.HasPrefix(order[1], "sortbot-b") {
		t.Errorf("sorted by name = %v", order)
	}

	// An inherited tag finds the accounts; the details name the tag and
	// the project it is attached to.
	p.eval(`(() => { document.querySelector("#asset-query").value = "effectiveTagValues:golden name:sortbot-a";
		const o = document.querySelector("#asset-order"); o.value = ""; return true; })()`, nil)
	p.clickText("#asset-search-form button", "Search")
	p.waitFor(`document.querySelectorAll("#asset-table tbody tr").length === 1`)
	p.clickText("#asset-table button", "sortbot-a")
	p.waitFor(`document.querySelector("#asset-detail-fields") !== null`)
	var detail string
	p.eval(`document.querySelector("#asset-detail-fields").textContent`, &detail)
	if !strings.Contains(detail, "Effective tags") || !strings.Contains(detail, "/stage/golden") || !strings.Contains(detail, "(from //cloudresourcemanager.googleapis.com/projects/") {
		t.Errorf("details = %q", detail)
	}
	// The project carries it directly.
	p.eval(`(() => { document.querySelector("#asset-query").value = "tagKeys:stage"; document.querySelector("#asset-type-filter").value = ""; return true; })()`, nil)
	p.clickText("#asset-search-form button", "Search")
	p.waitFor(`document.querySelectorAll("#asset-table tbody tr").length === 1`)
	var row string
	p.eval(`document.querySelector("#asset-table tbody tr").textContent`, &row)
	if !strings.Contains(row, "Project") {
		t.Errorf("tagKeys:stage row = %q", row)
	}
	for _, u := range p.unnamedControls() {
		t.Errorf("Resource tab: an unnamed %s", u)
	}
	for _, f := range p.contrastFailures() {
		t.Errorf("Resource tab: %s", f)
	}

	// Feeds: a Relationship feed with a relationship type its asset types
	// do not start is refused; one they start is made and listed.
	p.clickText("#view [role=tab]", "Feeds")
	p.waitFor(`document.querySelector("#asset-feeds-table") !== null || document.querySelector("#asset-feeds-empty") !== null`)
	fill := func(rel string) {
		t.Helper()
		p.clickText("#asset-feeds button", "Create feed")
		p.waitFor(`document.querySelector("#asset-feed-form") !== null`)
		p.eval(fmt.Sprintf(`(() => {
			const set = (id, v) => { const e = document.querySelector(id); e.value = v; e.dispatchEvent(new Event("input", { bubbles: true })); };
			set("#feed-id", "rels");
			const ct = document.querySelector("#feed-content"); ct.value = "RELATIONSHIP"; ct.dispatchEvent(new Event("change", { bubbles: true }));
			set("#feed-types", "pubsub.googleapis.com/Topic");
			set("#feed-relationship-types", %q);
			set("#feed-topic", %q);
			return true; })()`, rel, "projects/"+project+"/topics/asset-rels"), nil)
		p.clickText("#asset-feed-form button", "Create")
	}
	fill("PUBSUB_SUBSCRIPTION_TO_TOPIC")
	p.waitFor(`!document.querySelector("#asset-feed-form .form-error").hidden`)
	var refusal string
	p.eval(`document.querySelector("#asset-feed-form .form-error").textContent`, &refusal)
	if !strings.Contains(refusal, "PUBSUB_SUBSCRIPTION_TO_TOPIC") {
		t.Errorf("the refusal = %q", refusal)
	}
	p.forgive()
	p.clickText("#asset-feed-form button", "Cancel")
	fill("PUBSUB_TOPIC_TO_SUBSCRIPTION")
	p.waitFor(`document.querySelector("#asset-feeds-table") !== null && document.querySelector("#asset-feeds-table").textContent.includes("rels")`)
	p.clickText("#asset-feeds-table button", "View")
	p.waitFor(`document.querySelector("#asset-feed-view") !== null`)
	var view string
	p.eval(`document.querySelector("#asset-feed-view").textContent`, &view)
	if !strings.Contains(view, "PUBSUB_TOPIC_TO_SUBSCRIPTION") || !strings.Contains(view, "RELATIONSHIP") {
		t.Errorf("the feed = %q", view)
	}
	for _, f := range p.contrastFailures() {
		t.Errorf("Feeds tab: %s", f)
	}
}
