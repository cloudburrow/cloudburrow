//go:build compat

package compat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	asset "cloud.google.com/go/asset/apiv1"
	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	pubsub "cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	"google.golang.org/genproto/googleapis/type/expr"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Cloud Asset Inventory (#2361), through the official client
// (cloud.google.com/go/asset/apiv1, its REST transport, as Cloud Asset is
// served on the Resource Manager port's JSON API): listAssets,
// batchGetAssetsHistory, searchAllResources and searchAllIamPolicies over
// what the instance's services hold, feeds publishing to Pub/Sub, and
// exportAssets to Cloud Storage and BigQuery. The inventory is the
// services' own state, read when asked; nothing here is a fixture of the
// inventory's.

// listAssets is every asset of a ListAssets request.
func listAssets(t *testing.T, c *asset.Client, req *assetpb.ListAssetsRequest) []*assetpb.Asset {
	t.Helper()
	var out []*assetpb.Asset
	it := c.ListAssets(context.Background(), req)
	for {
		a, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatalf("ListAssets %v: %v", req, err)
		}
		out = append(out, a)
	}
}

func searchResources(t *testing.T, c *asset.Client, req *assetpb.SearchAllResourcesRequest) []*assetpb.ResourceSearchResult {
	t.Helper()
	var out []*assetpb.ResourceSearchResult
	it := c.SearchAllResources(context.Background(), req)
	for {
		r, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatalf("SearchAllResources %v: %v", req, err)
		}
		out = append(out, r)
	}
}

func assetNamed(as []*assetpb.Asset, name string) *assetpb.Asset {
	for _, a := range as {
		if a.GetName() == name {
			return a
		}
	}
	return nil
}

// projectNumberOf is a project's number, as Resource Manager answers it.
func assetProjectNumber(t *testing.T, h *Harness, rmEndpoint, project string) string {
	t.Helper()
	_, _, pc := foldersClientsAt(t, h, rmOptionsAt(rmEndpoint))
	p, err := pc.GetProject(h.Context(), &rmpb.GetProjectRequest{Name: "projects/" + project})
	if err != nil {
		t.Fatalf("GetProject %s: %v", project, err)
	}
	return strings.TrimPrefix(p.GetName(), "projects/")
}

// TestCloudAsset2361InventoryAcrossServices: a project's Cloud Storage
// bucket, Pub/Sub topic and subscription, Cloud KMS key ring and key, and
// IAM service account and custom role are listed by their Cloud Asset
// names and types with their REST representation, their allow policies
// (IAM_POLICY) and the topic's and subscription's relationships
// (RELATIONSHIP); searchAllResources finds them with Google's query
// syntax and searchAllIamPolicies the project's bindings; a deleted topic
// keeps its history; and the documented limits are refused.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
// covers: google.cloud.asset.v1.AssetService/SearchAllIamPolicies
// covers: google.cloud.asset.v1.AssetService/BatchGetAssetsHistory
func TestCloudAsset2361InventoryAcrossServices(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvStorage)
	psEndpoint := h.Endpoint(EnvPubSub)
	h.Endpoint(EnvKMS)
	h.Endpoint(EnvMetadata)
	ctx := h.ContextWithin(4 * time.Minute)
	f := newAssetFixture(t, h, rmEndpoint, "ai6-")
	num := assetProjectNumber(t, h, rmEndpoint, f.project)
	c := assetClient(t, h, rmEndpoint)

	// Cloud Storage: a labelled bucket with a binding of its own.
	sc := instanceStorage(t, h)
	bucket := strings.ToLower(f.project) + "-inv"
	if err := sc.Bucket(bucket).Create(ctx, f.project, &storage.BucketAttrs{Location: "US-CENTRAL1", Labels: map[string]string{"env": "prod"}}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	t.Cleanup(func() { _ = sc.Bucket(bucket).Delete(context.Background()) })
	bh := sc.Bucket(bucket).IAM()
	bp, err := bh.Policy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bp.Add("user:"+f.member, "roles/storage.objectViewer")
	if err := bh.SetPolicy(ctx, bp); err != nil {
		t.Fatal(err)
	}

	// Pub/Sub: a topic with a subscription, and a topic deleted below.
	t.Setenv("PUBSUB_EMULATOR_HOST", psEndpoint)
	ps, err := pubsub.NewClient(ctx, f.project, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	topic, gone := "projects/"+f.project+"/topics/inv-topic", "projects/"+f.project+"/topics/inv-gone"
	sub := "projects/" + f.project + "/subscriptions/inv-sub"
	for _, tn := range []string{topic, gone} {
		if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: tn, Labels: map[string]string{"team": "data"}}); err != nil {
			t.Fatalf("CreateTopic: %v", err)
		}
	}
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_ = ps.SubscriptionAdminClient.DeleteSubscription(bg, &pubsubpb.DeleteSubscriptionRequest{Subscription: sub})
		_ = ps.TopicAdminClient.DeleteTopic(bg, &pubsubpb.DeleteTopicRequest{Topic: topic})
		_ = ps.TopicAdminClient.DeleteTopic(bg, &pubsubpb.DeleteTopicRequest{Topic: gone})
	})

	// Cloud KMS: a key ring and a key (key rings and keys are never deleted).
	kc := kmsClients(t, h)["grpc"]
	ring := "projects/" + f.project + "/locations/us-central1/keyRings/inv-ring"
	if _, err := kc.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: "projects/" + f.project + "/locations/us-central1", KeyRingId: "inv-ring"}); err != nil {
		t.Fatalf("CreateKeyRing: %v", err)
	}
	key, err := kc.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring, CryptoKeyId: "inv-key",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT, Labels: map[string]string{"env": "prod"}}})
	if err != nil {
		t.Fatalf("CreateCryptoKey: %v", err)
	}

	parent := "projects/" + f.project
	all := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_RESOURCE})
	want := map[string]string{
		"//cloudresourcemanager.googleapis.com/projects/" + num:                   "cloudresourcemanager.googleapis.com/Project",
		"//storage.googleapis.com/" + bucket:                                      "storage.googleapis.com/Bucket",
		"//pubsub.googleapis.com/" + topic:                                        "pubsub.googleapis.com/Topic",
		"//pubsub.googleapis.com/" + sub:                                          "pubsub.googleapis.com/Subscription",
		"//cloudkms.googleapis.com/" + ring:                                       "cloudkms.googleapis.com/KeyRing",
		"//cloudkms.googleapis.com/" + key.GetName():                              "cloudkms.googleapis.com/CryptoKey",
		"//iam.googleapis.com/projects/" + f.project + "/serviceAccounts/" + f.sa: "iam.googleapis.com/ServiceAccount",
		"//iam.googleapis.com/" + f.custom:                                        "iam.googleapis.com/Role",
	}
	for name, typ := range want {
		a := assetNamed(all, name)
		if a == nil {
			t.Errorf("ListAssets does not list %s", name)
			continue
		}
		if a.GetAssetType() != typ || a.GetResource().GetData() == nil || a.GetResource().GetDiscoveryDocumentUri() == "" {
			t.Errorf("%s = %s, data %v, discovery %q", name, a.GetAssetType(), a.GetResource().GetData() != nil, a.GetResource().GetDiscoveryDocumentUri())
		}
		if got := a.GetAncestors(); len(got) != 3 || got[0] != "projects/"+num || got[1] != f.folder || got[2] != "organizations/100000000001" {
			t.Errorf("%s ancestors = %v", name, got)
		}
	}
	if b := assetNamed(all, "//storage.googleapis.com/"+bucket); b != nil {
		if b.GetResource().GetLocation() != "us-central1" || b.GetResource().GetParent() != "//cloudresourcemanager.googleapis.com/projects/"+num ||
			b.GetResource().GetData().GetFields()["labels"].GetStructValue().GetFields()["env"].GetStringValue() != "prod" {
			t.Errorf("bucket resource = %v", b.GetResource())
		}
	}
	// assetTypes takes Google's regular expressions.
	for _, a := range listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, AssetTypes: []string{"pubsub.googleapis.com.*"}}) {
		if !strings.HasPrefix(a.GetAssetType(), "pubsub.googleapis.com/") {
			t.Errorf("assetTypes pubsub.googleapis.com.* listed %s", a.GetAssetType())
		}
	}

	// IAM_POLICY: the bucket's and the project's own policies.
	pols := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_IAM_POLICY})
	hasBinding := func(name, role, member string) bool {
		a := assetNamed(pols, name)
		for _, b := range a.GetIamPolicy().GetBindings() {
			for _, m := range b.GetMembers() {
				if b.GetRole() == role && m == member {
					return true
				}
			}
		}
		return false
	}
	if !hasBinding("//storage.googleapis.com/"+bucket, "roles/storage.objectViewer", "user:"+f.member) {
		t.Errorf("the bucket's binding is not in IAM_POLICY")
	}
	if !hasBinding("//cloudresourcemanager.googleapis.com/projects/"+num, "roles/viewer", "serviceAccount:"+f.sa) {
		t.Errorf("the project's binding is not in IAM_POLICY")
	}

	// RELATIONSHIP: the topic to its subscription and back.
	rels := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_RELATIONSHIP,
		RelationshipTypes: []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION", "PUBSUB_SUBSCRIPTION_TO_TOPIC"}})
	var seen []string
	for _, a := range rels {
		seen = append(seen, a.GetRelatedAsset().GetRelationshipType()+" "+a.GetName()+" -> "+a.GetRelatedAsset().GetAsset())
	}
	for _, w := range []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION //pubsub.googleapis.com/" + topic + " -> //pubsub.googleapis.com/" + sub,
		"PUBSUB_SUBSCRIPTION_TO_TOPIC //pubsub.googleapis.com/" + sub + " -> //pubsub.googleapis.com/" + topic} {
		if !strings.Contains(strings.Join(seen, "\n"), w) {
			t.Errorf("RELATIONSHIP lacks %q in %q", w, seen)
		}
	}

	// searchAllResources: field, label, free text and NOT, from the folder.
	for q, w := range map[string]string{
		"labels.env=prod":                    "//storage.googleapis.com/" + bucket,
		"name:inv-topic":                     "//pubsub.googleapis.com/" + topic,
		"inv-sub":                            "//pubsub.googleapis.com/" + sub,
		"location:us-central1 AND name:inv*": "//cloudkms.googleapis.com/" + ring,
	} {
		var names []string
		for _, r := range searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: f.folder, Query: q}) {
			names = append(names, r.GetName())
		}
		if !strings.Contains(strings.Join(names, " "), w) {
			t.Errorf("search %q = %v; want %s", q, names, w)
		}
	}
	keys := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: parent, AssetTypes: []string{"cloudkms.googleapis.com/CryptoKey"},
		Query: "labels.env:prod"})
	if len(keys) != 1 || keys[0].GetProject() != "projects/"+num || keys[0].GetParentFullResourceName() != "//cloudkms.googleapis.com/"+ring {
		t.Errorf("the key's search result = %v", keys)
	}
	if got := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: parent, Query: "name:inv-topic NOT labels.team:data"}); len(got) != 0 {
		t.Errorf("NOT kept %v", got)
	}
	if _, err := c.SearchAllResources(ctx, &assetpb.SearchAllResourcesRequest{Scope: parent, Query: "name:a AND name:b OR name:c"}).Next(); !isCode(err, 400) {
		t.Errorf("AND mixed with OR: %v; want INVALID_ARGUMENT", err)
	}

	// searchAllIamPolicies: a member, and a role's permission.
	it := c.SearchAllIamPolicies(ctx, &assetpb.SearchAllIamPoliciesRequest{Scope: parent, Query: "policy:carol"})
	p, err := it.Next()
	if err != nil || p.GetResource() != "//cloudresourcemanager.googleapis.com/projects/"+num || len(p.GetPolicy().GetBindings()) != 1 {
		t.Errorf("policy:carol = %v, %v", p, err)
	}
	it = c.SearchAllIamPolicies(ctx, &assetpb.SearchAllIamPoliciesRequest{Scope: parent, Query: "policy.role.permissions:storage.objects.get"})
	var bucketHit bool
	for {
		p, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("permission search: %v", err)
		}
		if p.GetResource() == "//storage.googleapis.com/"+bucket {
			bucketHit = len(p.GetExplanation().GetMatchedPermissions()) > 0
		}
	}
	if !bucketHit {
		t.Errorf("the permission search does not explain the bucket's binding")
	}

	// batchGetAssetsHistory: the deleted topic's two windows.
	start := time.Now().Add(-time.Minute)
	if err := ps.TopicAdminClient.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: gone}); err != nil {
		t.Fatal(err)
	}
	if a := assetNamed(listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent}), "//pubsub.googleapis.com/"+gone); a != nil {
		t.Errorf("the deleted topic is still listed")
	}
	hist, err := c.BatchGetAssetsHistory(ctx, &assetpb.BatchGetAssetsHistoryRequest{Parent: parent, AssetNames: []string{"//pubsub.googleapis.com/" + gone},
		ContentType: assetpb.ContentType_RESOURCE, ReadTimeWindow: &assetpb.TimeWindow{StartTime: timestamppb.New(start)}})
	if err != nil {
		t.Fatalf("BatchGetAssetsHistory: %v", err)
	}
	if as := hist.GetAssets(); len(as) != 2 || as[0].GetDeleted() || !as[1].GetDeleted() || as[0].GetAsset().GetResource() == nil {
		t.Errorf("history = %v", as)
	}
	// readTime before the deletion still lists it.
	at := hist.GetAssets()[0].GetWindow().GetStartTime()
	if a := assetNamed(listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ReadTime: at}), "//pubsub.googleapis.com/"+gone); a == nil {
		t.Errorf("readTime %v does not list the deleted topic", at.AsTime())
	}

	// Limits and refusals, as Google documents them.
	for name, req := range map[string]*assetpb.ListAssetsRequest{
		"readTime past 35 days":   {Parent: parent, ReadTime: timestamppb.New(time.Now().Add(-36 * 24 * time.Hour))},
		"an unknown asset type":   {Parent: parent, AssetTypes: []string{"nothing\\.example\\.com/.*"}},
		"ACCESS_POLICY a project": {Parent: parent, ContentType: assetpb.ContentType_ACCESS_POLICY},
	} {
		if _, err := c.ListAssets(ctx, req).Next(); !isCode(err, 400) {
			t.Errorf("%s: %v; want INVALID_ARGUMENT", name, err)
		}
	}
	if _, err := c.ListAssets(ctx, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_OS_INVENTORY}).Next(); !isCode(err, 501) {
		t.Errorf("OS_INVENTORY: %v; want UNIMPLEMENTED", err)
	}
	names := make([]string, 101)
	for i := range names {
		names[i] = fmt.Sprintf("//pubsub.googleapis.com/projects/%s/topics/t%d", f.project, i)
	}
	if _, err := c.BatchGetAssetsHistory(ctx, &assetpb.BatchGetAssetsHistoryRequest{Parent: parent, AssetNames: names,
		ContentType: assetpb.ContentType_RESOURCE, ReadTimeWindow: &assetpb.TimeWindow{StartTime: timestamppb.New(start)}}); !isCode(err, 400) {
		t.Errorf("101 asset names: %v; want INVALID_ARGUMENT", err)
	}
}

// TestCloudAsset2361FeedToPubSub: a project feed of Pub/Sub topics
// publishes the welcome message, then a TemporalAsset for a topic made
// after it, prior state DOES_NOT_EXIST, and nothing for a type it does not
// select; its condition filters on the CEL temporal_asset; and the feed is
// read, listed, updated and deleted through the official client.
// covers: google.cloud.asset.v1.AssetService/CreateFeed
// covers: google.cloud.asset.v1.AssetService/GetFeed
// covers: google.cloud.asset.v1.AssetService/ListFeeds
// covers: google.cloud.asset.v1.AssetService/UpdateFeed
// covers: google.cloud.asset.v1.AssetService/DeleteFeed
func TestCloudAsset2361FeedToPubSub(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	psEndpoint := h.Endpoint(EnvPubSub)
	h.Endpoint(EnvMetadata)
	ctx := h.Context()
	f := newAssetFixture(t, h, rmEndpoint, "af6-")
	c := assetClient(t, h, rmEndpoint)
	t.Setenv("PUBSUB_EMULATOR_HOST", psEndpoint)
	ps, err := pubsub.NewClient(ctx, f.project, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	out, outSub := "projects/"+f.project+"/topics/feed-out", "projects/"+f.project+"/subscriptions/feed-out-sub"
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: out}); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: outSub, Topic: out}); err != nil {
		t.Fatal(err)
	}
	made := "projects/" + f.project + "/topics/feed-watched"
	t.Cleanup(func() {
		bg := context.Background()
		_ = ps.SubscriptionAdminClient.DeleteSubscription(bg, &pubsubpb.DeleteSubscriptionRequest{Subscription: outSub})
		_ = ps.TopicAdminClient.DeleteTopic(bg, &pubsubpb.DeleteTopicRequest{Topic: out})
		_ = ps.TopicAdminClient.DeleteTopic(bg, &pubsubpb.DeleteTopicRequest{Topic: made})
	})

	parent := "projects/" + f.project
	feed, err := c.CreateFeed(ctx, &assetpb.CreateFeedRequest{Parent: parent, FeedId: "topics", Feed: &assetpb.Feed{
		AssetTypes: []string{"pubsub.googleapis.com/Topic"}, ContentType: assetpb.ContentType_RESOURCE,
		FeedOutputConfig: &assetpb.FeedOutputConfig{Destination: &assetpb.FeedOutputConfig_PubsubDestination{
			PubsubDestination: &assetpb.PubsubDestination{Topic: out}}},
		// The output topic itself is not reported.
		Condition: exprOf(`!temporal_asset.asset.name.endsWith("/feed-out")`)}})
	if err != nil {
		t.Fatalf("CreateFeed: %v", err)
	}
	t.Cleanup(func() { _ = c.DeleteFeed(context.Background(), &assetpb.DeleteFeedRequest{Name: feed.GetName()}) })
	if !strings.HasSuffix(feed.GetName(), "/feeds/topics") || !strings.HasPrefix(feed.GetName(), "projects/") {
		t.Errorf("feed name = %s", feed.GetName())
	}
	if _, err := c.CreateFeed(ctx, &assetpb.CreateFeedRequest{Parent: parent, FeedId: "topics", Feed: feed}); !isCode(err, 409) {
		t.Errorf("a second CreateFeed: %v; want ALREADY_EXISTS", err)
	}
	if _, err := c.CreateFeed(ctx, &assetpb.CreateFeedRequest{Parent: parent, FeedId: "nothing", Feed: &assetpb.Feed{
		FeedOutputConfig: feed.GetFeedOutputConfig()}}); !isCode(err, 400) {
		t.Errorf("a feed with no names or types: %v; want INVALID_ARGUMENT", err)
	}

	// After the feed, a topic is made (selected) and a subscription (not).
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: made}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var msgs []string
	rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	_ = ps.Subscriber(outSub).Receive(rctx, func(_ context.Context, m *pubsub.Message) {
		m.Ack()
		mu.Lock()
		defer mu.Unlock()
		msgs = append(msgs, string(m.Data))
		for _, s := range msgs {
			if strings.Contains(s, made) {
				cancel()
			}
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) < 2 || strings.HasPrefix(msgs[0], "{") {
		t.Fatalf("messages = %q; want the welcome text, then the topic", msgs)
	}
	var found bool
	for _, s := range msgs[1:] {
		var m struct {
			Asset struct {
				Name, AssetType string
			}
			PriorAssetState string
			Window          struct{ StartTime string }
		}
		if json.Unmarshal([]byte(s), &m) != nil {
			t.Errorf("not TemporalAsset JSON: %s", s)
			continue
		}
		if m.Asset.AssetType != "pubsub.googleapis.com/Topic" {
			t.Errorf("published %s, which the feed does not select", m.Asset.AssetType)
		}
		if m.Asset.Name == "//pubsub.googleapis.com/"+made {
			found = m.PriorAssetState == "DOES_NOT_EXIST" && m.Window.StartTime != ""
		}
		if strings.HasSuffix(m.Asset.Name, "/feed-out") {
			t.Errorf("the condition let %s through", m.Asset.Name)
		}
	}
	if !found {
		t.Errorf("no DOES_NOT_EXIST message for %s in %q", made, msgs)
	}

	got, err := c.GetFeed(ctx, &assetpb.GetFeedRequest{Name: feed.GetName()})
	if err != nil || got.GetCondition().GetExpression() == "" {
		t.Errorf("GetFeed = %v, %v", got, err)
	}
	list, err := c.ListFeeds(ctx, &assetpb.ListFeedsRequest{Parent: parent})
	if err != nil || len(list.GetFeeds()) != 1 {
		t.Errorf("ListFeeds = %v, %v", list, err)
	}
	upd, err := c.UpdateFeed(ctx, &assetpb.UpdateFeedRequest{Feed: &assetpb.Feed{Name: feed.GetName(), ContentType: assetpb.ContentType_IAM_POLICY},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content_type"}}})
	if err != nil || upd.GetContentType() != assetpb.ContentType_IAM_POLICY || len(upd.GetAssetTypes()) != 1 {
		t.Errorf("UpdateFeed = %v, %v", upd, err)
	}
	if _, err := c.UpdateFeed(ctx, &assetpb.UpdateFeedRequest{Feed: &assetpb.Feed{Name: feed.GetName()}}); !isCode(err, 400) {
		t.Errorf("UpdateFeed without a mask: %v; want INVALID_ARGUMENT", err)
	}
	if err := c.DeleteFeed(ctx, &assetpb.DeleteFeedRequest{Name: feed.GetName()}); err != nil {
		t.Errorf("DeleteFeed: %v", err)
	}
	if _, err := c.GetFeed(ctx, &assetpb.GetFeedRequest{Name: feed.GetName()}); !isCode(err, 404) {
		t.Errorf("GetFeed after delete: %v; want NOT_FOUND", err)
	}
}

// TestCloudAsset2361ExportToStorage: exportAssets writes newline-delimited
// Asset JSON to a uri (overwriting it) and to {uriPrefix}/{assetType}/0,
// as a long-running operation named .../operations/ExportAssets/RESOURCE/...;
// a uriPrefix whose objects exist is refused.
// covers: google.cloud.asset.v1.AssetService/ExportAssets
func TestCloudAsset2361ExportToStorage(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvMetadata)
	ctx := h.Context()
	f := newAssetFixture(t, h, rmEndpoint, "ae6-")
	c := assetClient(t, h, rmEndpoint)
	sc := instanceStorage(t, h)
	bucket := strings.ToLower(f.project) + "-export"
	if err := sc.Bucket(bucket).Create(ctx, f.project, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		it := sc.Bucket(bucket).Objects(bg, nil)
		for {
			o, err := it.Next()
			if err != nil {
				break
			}
			_ = sc.Bucket(bucket).Object(o.Name).Delete(bg)
		}
		_ = sc.Bucket(bucket).Delete(bg)
	})
	export := func(gcs *assetpb.GcsDestination, types ...string) (*assetpb.ExportAssetsResponse, error) {
		t.Helper()
		op, err := c.ExportAssets(ctx, &assetpb.ExportAssetsRequest{Parent: "projects/" + f.project, ContentType: assetpb.ContentType_RESOURCE,
			AssetTypes: types, OutputConfig: &assetpb.OutputConfig{Destination: &assetpb.OutputConfig_GcsDestination{GcsDestination: gcs}}})
		if err != nil {
			return nil, err
		}
		if !strings.Contains(op.Name(), "/operations/ExportAssets/RESOURCE/") {
			t.Errorf("operation name = %s", op.Name())
		}
		return op.Wait(ctx)
	}
	resp, err := export(&assetpb.GcsDestination{ObjectUri: &assetpb.GcsDestination_Uri{Uri: "gs://" + bucket + "/all.json"}})
	if err != nil {
		t.Fatalf("export to a uri: %v", err)
	}
	if uris := resp.GetOutputResult().GetGcsResult().GetUris(); len(uris) != 1 || uris[0] != "gs://"+bucket+"/all.json" || resp.GetReadTime() == nil {
		t.Errorf("response = %v", resp)
	}
	lines := readLines(t, sc, bucket, "all.json")
	types := map[string]bool{}
	for _, l := range lines {
		var a struct {
			Name, AssetType string
			Resource        struct{ Data map[string]any }
		}
		if err := json.Unmarshal([]byte(l), &a); err != nil || a.Name == "" || a.Resource.Data == nil {
			t.Errorf("line %q (%v)", l, err)
		}
		types[a.AssetType] = true
	}
	if !types["cloudresourcemanager.googleapis.com/Project"] || !types["iam.googleapis.com/ServiceAccount"] || !types["storage.googleapis.com/Bucket"] {
		t.Errorf("exported types = %v", types)
	}

	resp, err = export(&assetpb.GcsDestination{ObjectUri: &assetpb.GcsDestination_UriPrefix{UriPrefix: "gs://" + bucket + "/by-type"}},
		"iam.googleapis.com/.*")
	if err != nil {
		t.Fatalf("export to a uriPrefix: %v", err)
	}
	uris := resp.GetOutputResult().GetGcsResult().GetUris()
	if !slices.Contains(uris, "gs://"+bucket+"/by-type/iam.googleapis.com/ServiceAccount/0") {
		t.Errorf("uris = %v", uris)
	}
	if l := readLines(t, sc, bucket, "by-type/iam.googleapis.com/ServiceAccount/0"); len(l) != 1 || !strings.Contains(l[0], f.sa) {
		t.Errorf("the service accounts' object = %q", l)
	}
	if _, err := export(&assetpb.GcsDestination{ObjectUri: &assetpb.GcsDestination_UriPrefix{UriPrefix: "gs://" + bucket + "/by-type"}}); !isCode(err, 400) {
		t.Errorf("a uriPrefix with objects: %v; want INVALID_ARGUMENT", err)
	}
	if _, err := export(&assetpb.GcsDestination{ObjectUri: &assetpb.GcsDestination_Uri{Uri: "gs://no-such-bucket-" + strings.ToLower(f.project) + "/x"}}); !isCode(err, 400) {
		t.Errorf("a missing bucket: %v; want INVALID_ARGUMENT", err)
	}
}

func readLines(t *testing.T, sc *storage.Client, bucket, object string) []string {
	t.Helper()
	rd, err := sc.Bucket(bucket).Object(object).NewReader(context.Background())
	if err != nil {
		t.Fatalf("read gs://%s/%s: %v", bucket, object, err)
	}
	defer rd.Close()
	var out []string
	s := bufio.NewScanner(rd)
	s.Buffer(make([]byte, 1<<20), 16<<20)
	for s.Scan() {
		if l := bytes.TrimSpace(s.Bytes()); len(l) > 0 {
			out = append(out, string(l))
		}
	}
	return out
}

// TestCloudAsset2361ExportToBigQuery: exportAssets of the BigQuery
// project writes Google's export table (name, asset_type, resource with
// data as a JSON string, ancestors, update_time); force=false on the
// filled table is refused; IAM_POLICY gets the iam_policy record; and
// separateTablesPerAssetType with a READ_TIME partition makes a
// {table}_{type} table per type, partitioned by readTime, its RESOURCE
// data expanded into records. The BigQuery datasets are themselves assets.
// covers: google.cloud.asset.v1.AssetService/ExportAssets
func TestCloudAsset2361ExportToBigQuery(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvBigQuery)
	h.Endpoint(EnvMetadata)
	bq, bqProject := bigqueryClient(t, h)
	ctx := h.ContextWithin(3 * time.Minute)
	c := assetClient(t, h, rmEndpoint)
	ds := fmt.Sprintf("asset_export_%d", time.Now().UnixNano()%1e9)
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	parent := "projects/" + bqProject
	export := func(ct assetpb.ContentType, bd *assetpb.BigQueryDestination, types ...string) error {
		t.Helper()
		bd.Dataset = parent + "/datasets/" + ds
		op, err := c.ExportAssets(ctx, &assetpb.ExportAssetsRequest{Parent: parent, ContentType: ct, AssetTypes: types,
			OutputConfig: &assetpb.OutputConfig{Destination: &assetpb.OutputConfig_BigqueryDestination{BigqueryDestination: bd}}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	if err := export(assetpb.ContentType_RESOURCE, &assetpb.BigQueryDestination{Table: "resources"}); err != nil {
		t.Fatalf("export RESOURCE: %v", err)
	}
	rows := bqRows(t, bq, "SELECT name, asset_type, resource.data AS data, ARRAY_LENGTH(ancestors) AS n FROM `"+bqProject+"."+ds+".resources`"+
		" WHERE asset_type = 'bigquery.googleapis.com/Dataset'")
	found := false
	for _, r := range rows {
		if r["name"] == "//bigquery.googleapis.com/projects/"+bqProject+"/datasets/"+ds {
			found = strings.Contains(fmt.Sprint(r["data"]), `"datasetId":"`+ds+`"`) && r["n"].(int64) >= 1
		}
	}
	if !found {
		t.Errorf("the dataset's row = %v", rows)
	}
	if err := export(assetpb.ContentType_RESOURCE, &assetpb.BigQueryDestination{Table: "resources"}); !isCode(err, 400) {
		t.Errorf("force=false on a filled table: %v; want INVALID_ARGUMENT", err)
	}
	if err := export(assetpb.ContentType_RESOURCE, &assetpb.BigQueryDestination{Table: "resources", Force: true}); err != nil {
		t.Errorf("force=true: %v", err)
	}
	if err := export(assetpb.ContentType_IAM_POLICY, &assetpb.BigQueryDestination{Table: "policies"}); err != nil {
		t.Fatalf("export IAM_POLICY: %v", err)
	}
	if r := bqRows(t, bq, "SELECT b.role FROM `"+bqProject+"."+ds+".policies`, UNNEST(iam_policy.bindings) b LIMIT 1"); len(r) != 1 {
		t.Errorf("iam_policy bindings = %v", r)
	}
	if err := export(assetpb.ContentType_RESOURCE, &assetpb.BigQueryDestination{Table: "per", SeparateTablesPerAssetType: true,
		PartitionSpec: &assetpb.PartitionSpec{PartitionKey: assetpb.PartitionSpec_READ_TIME}}, "bigquery.googleapis.com/Dataset"); err != nil {
		t.Fatalf("export per type: %v", err)
	}
	md, err := bq.Dataset(ds).Table("per_bigquery_googleapis_com_Dataset").Metadata(ctx)
	if err != nil {
		t.Fatalf("the per-type table: %v", err)
	}
	if md.TimePartitioning == nil || md.TimePartitioning.Field != "readTime" {
		t.Errorf("partitioning = %+v", md.TimePartitioning)
	}
	if r := bqRows(t, bq, "SELECT resource.data.datasetReference.datasetId AS id FROM `"+bqProject+"."+ds+".per_bigquery_googleapis_com_Dataset`"+
		" WHERE resource.data.datasetReference.datasetId = '"+ds+"'"); len(r) != 1 {
		t.Errorf("expanded data rows = %v", r)
	}
	if err := export(assetpb.ContentType_RESOURCE, &assetpb.BigQueryDestination{Table: "x"}); err != nil {
		t.Errorf("export: %v", err)
	}
	op, err := c.ExportAssets(ctx, &assetpb.ExportAssetsRequest{Parent: parent, OutputConfig: &assetpb.OutputConfig{
		Destination: &assetpb.OutputConfig_BigqueryDestination{BigqueryDestination: &assetpb.BigQueryDestination{
			Dataset: parent + "/datasets/missing_ds", Table: "t"}}}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if !isCode(err, 400) {
		t.Errorf("a missing dataset: %v; want INVALID_ARGUMENT", err)
	}
}

func exprOf(e string) *expr.Expr { return &expr.Expr{Expression: e} }
