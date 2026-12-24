//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	pubsub "cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// Cloud Asset Inventory's search and feeds, the rest of #2361: the
// resource search's tag fields (tags, effectiveTags and the tagKeys,
// tagValues, tagValueIds and effectiveTag* query fields), its query
// language's phrases, combinations, existence and time comparisons, its
// orderBy, readMask and paging (a page token bound to the request's other
// parameters), searchAllIamPolicies' query forms and orderBy, and feeds
// with asset type patterns, CEL conditions and relationship types (one
// message per relationship), with Google's refusals. Requests are scoped
// to the types they test, so each stays cheap on a slow runner.

// TestCloudAsset2361SearchNext: tags, the query language, orderBy,
// readMask and paging through the official Go client.
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
// covers: google.cloud.asset.v1.AssetService/SearchAllIamPolicies
func TestCloudAsset2361SearchNext(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	psEndpoint := h.Endpoint(EnvPubSub)
	h.Endpoint(EnvMetadata)
	ctx := h.Context()
	f := newAssetFixture(t, h, rmEndpoint, "asn-")
	num := assetProjectNumber(t, h, rmEndpoint, f.project)
	c := assetClient(t, h, rmEndpoint)
	parent := "projects/" + f.project

	// A tag on the project, which its topics inherit.
	opts := rmOptionsAt(rmEndpoint)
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
	kop, err := keys.CreateTagKey(ctx, &rmpb.CreateTagKeyRequest{TagKey: &rmpb.TagKey{Parent: parent, ShortName: "stage"}})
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
	projectName := "//cloudresourcemanager.googleapis.com/projects/" + num
	bop, err := bindings.CreateTagBinding(ctx, &rmpb.CreateTagBindingRequest{TagBinding: &rmpb.TagBinding{Parent: projectName, TagValue: value.GetName()}})
	if err == nil {
		_, err = bop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateTagBinding: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		for it := bindings.ListTagBindings(bg, &rmpb.ListTagBindingsRequest{Parent: projectName}); ; {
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

	// Three topics, one labelled.
	t.Setenv("PUBSUB_EMULATOR_HOST", psEndpoint)
	ps, err := pubsub.NewClient(ctx, f.project, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	for _, id := range []string{"nx-alpha", "nx-bravo", "nx-charlie"} {
		tp := &pubsubpb.Topic{Name: parent + "/topics/" + id}
		if id == "nx-bravo" {
			tp.Labels = map[string]string{"env": "prod"}
		}
		if _, err := ps.TopicAdminClient.CreateTopic(ctx, tp); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = ps.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: tp.Name})
		})
	}
	topics := []string{"pubsub.googleapis.com/Topic"}
	names := func(rs []*assetpb.ResourceSearchResult) []string {
		var out []string
		for _, r := range rs {
			out = append(out, assetLeaf(r.GetName()))
		}
		return out
	}
	search := func(req *assetpb.SearchAllResourcesRequest) []*assetpb.ResourceSearchResult {
		t.Helper()
		if req.Scope == "" {
			req.Scope = parent
		}
		return searchResources(t, c, req)
	}

	// Tags: the project's own, its topics' inherited.
	proj := search(&assetpb.SearchAllResourcesRequest{AssetTypes: []string{"cloudresourcemanager.googleapis.com/Project"}, Query: "tagKeys:stage"})
	if len(proj) != 1 || len(proj[0].GetTags()) != 1 || proj[0].GetTags()[0].GetTagValueId() != value.GetName() ||
		!strings.HasSuffix(proj[0].GetTags()[0].GetTagValue(), "/stage/golden") {
		t.Errorf("tagKeys:stage = %v", proj)
	}
	if got := search(&assetpb.SearchAllResourcesRequest{AssetTypes: []string{"cloudresourcemanager.googleapis.com/Project"},
		Query: "tagValueIds=" + value.GetName()}); len(got) != 1 {
		t.Errorf("tagValueIds=%s = %v", value.GetName(), names(got))
	}
	if got := search(&assetpb.SearchAllResourcesRequest{AssetTypes: topics, Query: "tagKeys:stage"}); len(got) != 0 {
		t.Errorf("topics with a direct tag: %v", names(got))
	}
	inherited := search(&assetpb.SearchAllResourcesRequest{AssetTypes: topics, Query: "effectiveTagValues:golden",
		ReadMask: &fieldmaskpb.FieldMask{Paths: []string{"name", "tags", "effective_tags"}}})
	if got := names(inherited); len(got) != 3 {
		t.Fatalf("effectiveTagValues:golden = %v", got)
	}
	for _, r := range inherited {
		et := r.GetEffectiveTags()
		if len(r.GetTags()) != 0 || len(et) != 1 || et[0].GetAttachedResource() != projectName || len(et[0].GetEffectiveTags()) != 1 ||
			et[0].GetEffectiveTags()[0].GetTagKeyId() != key.GetName() || r.GetAssetType() != "" {
			t.Errorf("%s tags %v, effectiveTags %v (readMask name,tags,effectiveTags)", r.GetName(), r.GetTags(), et)
		}
	}

	// The query language.
	for q, want := range map[string][]string{
		"name:(nx-alpha OR nx-bravo)": {"nx-alpha", "nx-bravo"},
		`name:"nx charlie"`:           {"nx-charlie"},
		"name:(charlie nx)":           {"nx-charlie"},
		"labels.env:*":                {"nx-bravo"},
		"NOT labels.env:* name:nx*":   {"nx-alpha", "nx-charlie"},
		"labels:prod":                 {"nx-bravo"},
		"name=//pubsub.googleapis.com/" + parent + "/topics/nx-alpha": {"nx-alpha"},
		"name=nx-alpha": nil,
		"bravo":         {"nx-bravo"},
	} {
		got := names(search(&assetpb.SearchAllResourcesRequest{AssetTypes: topics, Query: q}))
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("search %q = %v, want %v", q, got, want)
		}
	}

	// Time comparisons, on the project (a topic has no createTime).
	for q, want := range map[string]int{
		"createTime>2020-01-01": 1, `createTime>="2020-01-01T00:00:00"`: 1, "createTime<1500000000": 0, "updateTime<2020-01-01": 0,
	} {
		if got := search(&assetpb.SearchAllResourcesRequest{AssetTypes: []string{"cloudresourcemanager.googleapis.com/Project"}, Query: q}); len(got) != want {
			t.Errorf("project search %q = %v, want %d", q, names(got), want)
		}
	}

	// orderBy and readMask.
	desc := names(search(&assetpb.SearchAllResourcesRequest{AssetTypes: topics, Query: "name:nx*", OrderBy: "name DESC"}))
	if !slices.Equal(desc, []string{"nx-charlie", "nx-bravo", "nx-alpha"}) {
		t.Errorf("orderBy name DESC = %v", desc)
	}
	if got := names(search(&assetpb.SearchAllResourcesRequest{AssetTypes: topics, Query: "name:nx*", OrderBy: "assetType,  name"})); !slices.Equal(got, []string{"nx-alpha", "nx-bravo", "nx-charlie"}) {
		t.Errorf("orderBy assetType, name = %v", got)
	}
	all := search(&assetpb.SearchAllResourcesRequest{AssetTypes: topics, Query: "name:nx-bravo", ReadMask: &fieldmaskpb.FieldMask{Paths: []string{"name", "labels", "versioned_resources"}}})
	if len(all) != 1 || len(all[0].GetVersionedResources()) == 0 || all[0].GetLabels()["env"] != "prod" {
		t.Errorf("readMask name,labels,versioned_resources = %v", all)
	}
	def := search(&assetpb.SearchAllResourcesRequest{AssetTypes: topics, Query: "name:nx-bravo"})
	if len(def) != 1 || len(def[0].GetVersionedResources()) != 0 || def[0].GetAssetType() == "" {
		t.Errorf("the default fields = %v", def)
	}
	for name, req := range map[string]*assetpb.SearchAllResourcesRequest{
		"an unsortable field":   {Scope: parent, AssetTypes: topics, OrderBy: "labels"},
		"an unknown read mask":  {Scope: parent, AssetTypes: topics, ReadMask: &fieldmaskpb.FieldMask{Paths: []string{"nope"}}},
		"AND mixed with OR":     {Scope: parent, AssetTypes: topics, Query: "policy:(alex charlie OR bola)"},
		"an unknown field":      {Scope: parent, AssetTypes: topics, Query: "colour:blue"},
		"a type no type is":     {Scope: parent, AssetTypes: []string{"nothing\\.example\\.com/.*"}},
		"an unterminated quote": {Scope: parent, AssetTypes: topics, Query: `name:"nx`},
	} {
		if _, err := c.SearchAllResources(ctx, req).Next(); !isCode(err, 400) {
			t.Errorf("%s: %v; want INVALID_ARGUMENT", name, err)
		}
	}

	// Paging: one result a page, every page through the client's
	// iterator; a token is refused with another query.
	it := c.SearchAllResources(ctx, &assetpb.SearchAllResourcesRequest{Scope: parent, AssetTypes: topics, Query: "name:nx*", OrderBy: "name", PageSize: 1})
	var paged []string
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("paging: %v", err)
		}
		paged = append(paged, assetLeaf(r.GetName()))
	}
	if !slices.Equal(paged, []string{"nx-alpha", "nx-bravo", "nx-charlie"}) {
		t.Errorf("paged = %v", paged)
	}
	first := c.SearchAllResources(ctx, &assetpb.SearchAllResourcesRequest{Scope: parent, AssetTypes: topics, Query: "name:nx*", PageSize: 1})
	if _, err := first.Next(); err != nil {
		t.Fatal(err)
	}
	tok := first.PageInfo().Token
	if tok == "" {
		t.Fatal("no next page token")
	}
	if _, err := c.SearchAllResources(ctx, &assetpb.SearchAllResourcesRequest{Scope: parent, AssetTypes: topics, Query: "name:nx-a*", PageSize: 1,
		PageToken: tok}).Next(); !isCode(err, 400) {
		t.Errorf("a page token with another query: %v; want INVALID_ARGUMENT", err)
	}
	if _, err := c.SearchAllResources(ctx, &assetpb.SearchAllResourcesRequest{Scope: parent, AssetTypes: topics, Query: "name:nx*", PageSize: 2,
		PageToken: tok}).Next(); err != nil {
		t.Errorf("the token with another page size: %v", err)
	}

	// searchAllIamPolicies' query forms, on the project's policy.
	proj1 := []string{"cloudresourcemanager.googleapis.com/Project"}
	roles := func(q, order string) []string {
		t.Helper()
		var out []string
		it := c.SearchAllIamPolicies(ctx, &assetpb.SearchAllIamPoliciesRequest{Scope: parent, Query: q, AssetTypes: proj1, OrderBy: order})
		for {
			p, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Errorf("searchAllIamPolicies %q: %v", q, err)
				return nil
			}
			for _, b := range p.GetPolicy().GetBindings() {
				out = append(out, b.GetRole())
			}
		}
		slices.Sort(out)
		return out
	}
	suffix := strings.ToLower(f.project)
	for q, want := range map[string][]string{
		"policy:bob-" + suffix:                                     {"roles/iam.serviceAccountTokenCreator"},
		"policy:(bob-" + suffix + " OR carol-" + suffix + ")":      {"roles/iam.serviceAccountTokenCreator", "roles/secretmanager.admin"},
		"roles:roles/viewer":                                       {"roles/viewer"},
		"memberTypes:serviceAccount":                               {"roles/viewer"},
		"resource=" + projectName + " policy:carol-" + suffix:      {"roles/secretmanager.admin"},
		"resource:(" + num + " OR nothing) policy:carol-" + suffix: {"roles/secretmanager.admin"},
		"policy:2100": {"roles/secretmanager.admin"},
		"policy.role.permissions:iam.serviceAccounts.getAccessToken": {"roles/iam.serviceAccountTokenCreator"},
		"serviceaccounttokencreator":                                 {"roles/iam.serviceAccountTokenCreator"},
	} {
		if got := roles(q, ""); !slices.Equal(got, want) {
			t.Errorf("searchAllIamPolicies %q = %v, want %v", q, got, want)
		}
	}
	if got := roles("policy:assetReader OR policy:carol-"+suffix, "resource DESC, assetType"); len(got) != 2 {
		t.Errorf("an ordered IAM search = %v", got)
	}
	for name, req := range map[string]*assetpb.SearchAllIamPoliciesRequest{
		"NOT":                 {Scope: parent, Query: "NOT policy:carol"},
		"policy=":             {Scope: parent, Query: "policy=carol"},
		"an unsortable field": {Scope: parent, OrderBy: "policy"},
	} {
		if _, err := c.SearchAllIamPolicies(ctx, req).Next(); !isCode(err, 400) {
			t.Errorf("searchAllIamPolicies %s: %v; want INVALID_ARGUMENT", name, err)
		}
	}
}

// TestCloudAsset2361FeedRelationships: a feed of an asset type pattern
// with a CEL condition over the resource's data publishes only what the
// condition lets through; a RELATIONSHIP feed publishes one message for
// each relationship added and ended; and Google's refusals of a feed's
// relationship types and of a condition over 3,000 characters.
// covers: google.cloud.asset.v1.AssetService/CreateFeed
// covers: google.cloud.asset.v1.AssetService/UpdateFeed
func TestCloudAsset2361FeedRelationships(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	psEndpoint := h.Endpoint(EnvPubSub)
	h.Endpoint(EnvMetadata)
	ctx := h.Context()
	f := newAssetFixture(t, h, rmEndpoint, "afr-")
	c := assetClient(t, h, rmEndpoint)
	parent := "projects/" + f.project
	t.Setenv("PUBSUB_EMULATOR_HOST", psEndpoint)
	ps, err := pubsub.NewClient(ctx, f.project, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	mk := func(name string, labels map[string]string) {
		t.Helper()
		if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: name, Labels: labels}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = ps.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: name})
		})
	}
	out, outSub := parent+"/topics/rel-out", parent+"/subscriptions/rel-out-sub"
	mk(out, nil)
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: outSub, Topic: out}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ps.SubscriptionAdminClient.DeleteSubscription(context.Background(), &pubsubpb.DeleteSubscriptionRequest{Subscription: outSub})
	})
	watched := parent + "/topics/rel-watched"
	mk(watched, nil)
	dest := &assetpb.FeedOutputConfig{Destination: &assetpb.FeedOutputConfig_PubsubDestination{PubsubDestination: &assetpb.PubsubDestination{Topic: out}}}

	// Refusals.
	for name, fd := range map[string]*assetpb.Feed{
		"a type with no relationships": {AssetTypes: []string{"iam.googleapis.com/ServiceAccount"}, ContentType: assetpb.ContentType_RELATIONSHIP},
		"a relationship its types do not start": {AssetTypes: []string{"pubsub.googleapis.com/Topic"}, ContentType: assetpb.ContentType_RELATIONSHIP,
			RelationshipTypes: []string{"PUBSUB_SUBSCRIPTION_TO_TOPIC"}},
		"a type the relationship does not start": {AssetTypes: []string{"pubsub.googleapis.com/Topic", "pubsub.googleapis.com/Subscription"},
			ContentType: assetpb.ContentType_RELATIONSHIP, RelationshipTypes: []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION"}},
		"an unknown relationship": {AssetTypes: []string{"pubsub.googleapis.com/Topic"}, ContentType: assetpb.ContentType_RELATIONSHIP,
			RelationshipTypes: []string{"PUBSUB_TOPIC_TO_NOTHING"}},
		"relationship types without RELATIONSHIP": {AssetTypes: []string{"pubsub.googleapis.com/Topic"}, ContentType: assetpb.ContentType_RESOURCE,
			RelationshipTypes: []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION"}},
		"a condition over 3,000 characters": {AssetTypes: []string{"pubsub.googleapis.com/Topic"},
			Condition: exprOf(strings.Repeat(" ", 2990) + "temporal_asset.deleted")},
	} {
		fd.FeedOutputConfig = dest
		if _, err := c.CreateFeed(ctx, &assetpb.CreateFeedRequest{Parent: parent, FeedId: "refused", Feed: fd}); !isCode(err, 400) {
			t.Errorf("%s: %v; want INVALID_ARGUMENT", name, err)
		}
	}

	// A pattern of types and a condition over the data's labels; and the
	// watched topic's relationships.
	cond, err := c.CreateFeed(ctx, &assetpb.CreateFeedRequest{Parent: parent, FeedId: "labelled", Feed: &assetpb.Feed{
		AssetTypes: []string{"pubsub.googleapis.com/Top.*"}, ContentType: assetpb.ContentType_RESOURCE, FeedOutputConfig: dest,
		Condition: exprOf(`has(temporal_asset.asset.resource.data.labels) && "tier" in temporal_asset.asset.resource.data.labels && ` +
			`temporal_asset.prior_asset_state == google.cloud.asset.v1.TemporalAsset.PriorAssetState.DOES_NOT_EXIST`)}})
	if err != nil {
		t.Fatalf("CreateFeed labelled: %v", err)
	}
	t.Cleanup(func() { _ = c.DeleteFeed(context.Background(), &assetpb.DeleteFeedRequest{Name: cond.GetName()}) })
	rel, err := c.CreateFeed(ctx, &assetpb.CreateFeedRequest{Parent: parent, FeedId: "relations", Feed: &assetpb.Feed{
		AssetNames: []string{"//pubsub.googleapis.com/" + watched}, ContentType: assetpb.ContentType_RELATIONSHIP, FeedOutputConfig: dest,
		RelationshipTypes: []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION"}}})
	if err != nil {
		t.Fatalf("CreateFeed relations: %v", err)
	}
	t.Cleanup(func() { _ = c.DeleteFeed(context.Background(), &assetpb.DeleteFeedRequest{Name: rel.GetName()}) })
	if upd, err := c.UpdateFeed(ctx, &assetpb.UpdateFeedRequest{Feed: &assetpb.Feed{Name: rel.GetName(), RelationshipTypes: []string{"PUBSUB_SUBSCRIPTION_TO_TOPIC"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"relationship_types"}}}); err == nil {
		t.Errorf("an update to a relationship the topic does not start was kept: %v", upd)
	}

	// Changes: a labelled and an unlabelled topic; two subscriptions on
	// the watched topic, then one deleted.
	mk(parent+"/topics/rel-tier", map[string]string{"tier": "gold"})
	mk(parent+"/topics/rel-plain", nil)
	subA, subB := parent+"/subscriptions/rel-a", parent+"/subscriptions/rel-b"
	for _, s := range []string{subA, subB} {
		if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: s, Topic: watched}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = ps.SubscriptionAdminClient.DeleteSubscription(context.Background(), &pubsubpb.DeleteSubscriptionRequest{Subscription: s})
		})
	}
	// The relationships are read when the feeds next poll: one poll sees
	// both subscriptions, the next the deletion.
	var mu sync.Mutex
	type msg struct {
		Asset struct {
			Name, AssetType string
			RelatedAsset    *struct{ Asset, RelationshipType string }
		}
		PriorAssetState string
		Deleted         bool
	}
	var msgs []msg
	seen := func(pred func(msg) bool) bool {
		for _, m := range msgs {
			if pred(m) {
				return true
			}
		}
		return false
	}
	added := func(s string) func(msg) bool {
		return func(m msg) bool {
			return !m.Deleted && m.Asset.RelatedAsset != nil && m.Asset.RelatedAsset.Asset == "//pubsub.googleapis.com/"+s
		}
	}
	receive := func(until func() bool) {
		t.Helper()
		rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		_ = ps.Subscriber(outSub).Receive(rctx, func(_ context.Context, m *pubsub.Message) {
			m.Ack()
			var x msg
			if json.Unmarshal(m.Data, &x) != nil {
				return // a welcome message
			}
			mu.Lock()
			defer mu.Unlock()
			msgs = append(msgs, x)
			if until() {
				cancel()
			}
		})
	}
	receive(func() bool {
		return seen(added(subA)) && seen(added(subB)) && seen(func(m msg) bool { return strings.HasSuffix(m.Asset.Name, "/rel-tier") })
	})
	if err := ps.SubscriptionAdminClient.DeleteSubscription(ctx, &pubsubpb.DeleteSubscriptionRequest{Subscription: subA}); err != nil {
		t.Fatal(err)
	}
	ended := func(m msg) bool {
		return m.Deleted && m.PriorAssetState == "PRESENT" && m.Asset.RelatedAsset != nil &&
			m.Asset.RelatedAsset.Asset == "//pubsub.googleapis.com/"+subA
	}
	receive(func() bool { return seen(ended) })
	mu.Lock()
	defer mu.Unlock()
	var got []string
	for _, m := range msgs {
		ra := ""
		if m.Asset.RelatedAsset != nil {
			ra = m.Asset.RelatedAsset.RelationshipType + " " + assetLeaf(m.Asset.RelatedAsset.Asset)
		}
		got = append(got, fmt.Sprintf("%s deleted=%v %s %s", assetLeaf(m.Asset.Name), m.Deleted, m.PriorAssetState, ra))
		if strings.HasSuffix(m.Asset.Name, "/rel-plain") || strings.HasSuffix(m.Asset.Name, "/rel-out") {
			t.Errorf("the condition let %s through", m.Asset.Name)
		}
		if m.Asset.RelatedAsset != nil && (m.Asset.Name != "//pubsub.googleapis.com/"+watched || m.Asset.RelatedAsset.RelationshipType != "PUBSUB_TOPIC_TO_SUBSCRIPTION") {
			t.Errorf("a relationship of another asset or type: %+v", m)
		}
	}
	if !seen(added(subA)) || !seen(added(subB)) || !seen(ended) {
		t.Errorf("relationship messages = %q; want rel-a and rel-b added, then rel-a ended", got)
	}
	n := 0
	for _, m := range msgs {
		if strings.HasSuffix(m.Asset.Name, "/rel-tier") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("rel-tier published %d times: %q", n, got)
	}
}

func assetLeaf(n string) string { return n[strings.LastIndex(n, "/")+1:] }

// TestGcloudAsset2361SearchNext: gcloud asset's search commands with
// --order-by, --read-mask, --asset-types patterns and Google's query
// forms, and its feeds with --content-type=relationship and
// --relationship-types, with Google's refusal.
func TestGcloudAsset2361SearchNext(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	psEndpoint := h.Endpoint(EnvPubSub)
	h.Endpoint(EnvMetadata)
	ctx := h.Context()
	f := newAssetFixture(t, h, rmEndpoint, "ags-")
	g := newGcloudSession(t, h)
	t.Setenv("PUBSUB_EMULATOR_HOST", psEndpoint)
	ps, err := pubsub.NewClient(ctx, f.project, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	parent := "projects/" + f.project
	for _, id := range []string{"gx-one", "gx-two"} {
		name := parent + "/topics/" + id
		if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: name, Labels: map[string]string{"tier": id}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = ps.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: name})
		})
	}
	var res []struct {
		Name, AssetType string
		Labels          map[string]string
	}
	out := g.must("asset", "search-all-resources", "--scope="+parent, "--asset-types=pubsub.googleapis.com/Top.*",
		"--query=labels.tier:* AND name:gx*", "--order-by=name DESC", "--read-mask=name,labels", "--format=json")
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res) != 2 || !strings.HasSuffix(res[0].Name, "/gx-two") ||
		res[0].AssetType != "" || res[0].Labels["tier"] != "gx-two" {
		t.Errorf("search-all-resources --order-by --read-mask = %s (%v)", out, err)
	}
	out = g.must("asset", "search-all-resources", "--scope="+parent, "--asset-types=pubsub.googleapis.com/Topic", "--query=name:gx-one",
		"--read-mask=*", "--format=json")
	if !strings.Contains(out, `"versionedResources"`) || !strings.Contains(out, `"assetType"`) {
		t.Errorf("search-all-resources --read-mask=* = %s", out)
	}
	out = g.must("asset", "search-all-resources", "--scope="+parent, "--asset-types=pubsub.googleapis.com/Topic",
		"--query=name:(gx-one OR gx-two)", "--page-size=1", "--format=value(name)")
	if strings.Count(strings.TrimSpace(out), "\n") != 1 {
		t.Errorf("search-all-resources --page-size=1, every page = %q", out)
	}
	if _, err := g.run(nil, "asset", "search-all-resources", "--scope="+parent, "--order-by=labels"); err == nil {
		t.Errorf("--order-by=labels was not refused")
	}
	out = g.must("asset", "search-all-iam-policies", "--scope="+parent, "--asset-types=cloudresourcemanager.googleapis.com/Project",
		"--query=memberTypes:serviceAccount", "--order-by=resource DESC", "--format=json")
	if !strings.Contains(out, "roles/viewer") || strings.Contains(out, "roles/secretmanager.admin") {
		t.Errorf("search-all-iam-policies memberTypes:serviceAccount = %s", out)
	}
	out = g.must("asset", "search-all-iam-policies", "--scope="+parent, "--query=roles:roles/iam.serviceAccountTokenCreator", "--format=json")
	if !strings.Contains(out, "roles/iam.serviceAccountTokenCreator") || strings.Contains(out, "roles/viewer") {
		t.Errorf("search-all-iam-policies roles: = %s", out)
	}
	if _, err := g.run(nil, "asset", "search-all-iam-policies", "--scope="+parent, "--query=NOT policy:carol"); err == nil {
		t.Errorf("NOT in an IAM policy search was not refused")
	}

	out = g.must("asset", "list", "--project="+f.project, "--content-type=relationship", "--asset-types=pubsub.googleapis.com/Topic",
		"--relationship-types=PUBSUB_TOPIC_TO_SUBSCRIPTION", "--format=json")
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("relationships of topics with no subscription = %s", out)
	}
	topic := parent + "/topics/gx-one"
	if _, err := g.run(nil, "asset", "feeds", "create", "grel-bad", "--project="+f.project, "--asset-types=pubsub.googleapis.com/Topic",
		"--content-type=relationship", "--relationship-types=PUBSUB_SUBSCRIPTION_TO_TOPIC", "--pubsub-topic="+topic); err == nil {
		t.Errorf("a feed of a relationship its types do not start was made")
		_, _ = g.run(nil, "asset", "feeds", "delete", "grel-bad", "--project="+f.project)
	}
	g.must("asset", "feeds", "create", "grel", "--project="+f.project, "--asset-types=pubsub.googleapis.com/Topic",
		"--content-type=relationship", "--relationship-types=PUBSUB_TOPIC_TO_SUBSCRIPTION", "--pubsub-topic="+topic)
	t.Cleanup(func() { _, _ = g.run(nil, "asset", "feeds", "delete", "grel", "--project="+f.project) })
	out = g.must("asset", "feeds", "describe", "grel", "--project="+f.project, "--format=json")
	var fd struct {
		ContentType       string
		RelationshipTypes []string
	}
	if err := json.Unmarshal([]byte(out), &fd); err != nil || fd.ContentType != "RELATIONSHIP" ||
		!slices.Equal(fd.RelationshipTypes, []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION"}) {
		t.Errorf("feeds describe = %s (%v)", out, err)
	}
}

// TestTerraformCloudAsset2361SearchNext: hashicorp/google's
// google_cloud_asset_search_all_resources finds the topics that inherit a
// google_tags_tag_binding on their project (effectiveTagValues), through
// cloudburrow terraform --intercept-hardcoded, as the provider hard-codes
// the data source's URL; the module plans clean and destroys.
func TestTerraformCloudAsset2361SearchNext(t *testing.T) {
	h := New(t)
	rmEndpoint := shardEndpoint(h, "CLOUDBURROW_TEST_RUN_RESOURCEMANAGER", EnvResourceManager)
	h.Endpoint(EnvPubSub)
	h.Endpoint(EnvMetadata)
	f := newAssetFixture(t, h, rmEndpoint, "ats-")
	num := assetProjectNumber(t, h, rmEndpoint, f.project)
	m := newTFModule(t)
	m.flags = append(m.flags, "--intercept-hardcoded")
	m.write(fmt.Sprintf(`
resource "google_tags_tag_key" "k" {
  parent     = "projects/%[1]s"
  short_name = "stage"
}

resource "google_tags_tag_value" "v" {
  parent     = google_tags_tag_key.k.id
  short_name = "golden"
}

resource "google_tags_tag_binding" "b" {
  parent    = "//cloudresourcemanager.googleapis.com/projects/%[2]s"
  tag_value = google_tags_tag_value.v.id
}

resource "google_pubsub_topic" "t" {
  for_each = toset(["tfs-one", "tfs-two"])
  project  = %[1]q
  name     = each.key
}

data "google_cloud_asset_search_all_resources" "tagged" {
  scope       = "projects/%[1]s"
  query       = "effectiveTagValues:golden AND name:tfs*"
  asset_types = ["pubsub.googleapis.com/Top.*"]
  depends_on  = [google_tags_tag_binding.b, google_pubsub_topic.t]
}

output "tagged" {
  value = sort([for r in data.google_cloud_asset_search_all_resources.tagged.results : r.name])
}
`, f.project, num))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	var tagged []string
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "tagged")), &tagged); err != nil || len(tagged) != 2 ||
		!strings.HasSuffix(tagged[0], "/topics/tfs-one") || !strings.HasSuffix(tagged[1], "/topics/tfs-two") {
		t.Errorf("the data source found %v (%v)", tagged, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}
