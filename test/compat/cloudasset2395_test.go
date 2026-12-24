//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/container/apiv1/containerpb"
	pubsub "cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/storage"
)

// TestCloudAsset2395KubernetesExportAndFeeds (#2395), in the crossservice
// shard, whose instance serves Kubernetes Engine beside Cloud Storage and
// Pub/Sub (the gke shard's serves neither): an Autopilot cluster's
// Kubernetes objects are exported to Cloud Storage, one JSON asset a line
// under Google's names, relationships too; and a RELATIONSHIP feed of
// k8s.io/Namespace and K8S_NAMESPACE_TO_SERVICE publishes a Service made
// in a namespace, and its deletion.
// covers: google.cloud.asset.v1.AssetService/ExportAssets
// covers: google.cloud.asset.v1.AssetService/CreateFeed
func TestCloudAsset2395KubernetesExportAndFeeds(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_GKE", EnvGKE)
	h.Endpoint(EnvStorage)
	psEndpoint := h.Endpoint(EnvPubSub)
	h.Endpoint(EnvMetadata)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	f := newAssetFixture(t, h, rmEndpoint, "a8x-")
	c := assetClient(t, h, rmEndpoint)
	cm, _ := gkeClients(t, h)
	p, region := f.project, "us-central1"
	parent := "projects/" + p + "/locations/" + region
	clusterRel := parent + "/clusters/a8x"
	op, err := cm.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{Name: "a8x",
		Autopilot:  &containerpb.Autopilot{Enabled: true},
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer dcancel()
		if dop, err := cm.DeleteCluster(dctx, &containerpb.DeleteClusterRequest{Name: clusterRel}); err == nil {
			gkeWait(t, cm, p, region, dop)
		}
	})
	gkeWait(t, cm, p, region, op)
	cl, err := cm.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterRel})
	if err != nil {
		t.Fatalf("GetCluster: %v", err)
	}
	kc := gkeKubeconfig(t, cl)
	if out, err := kubectlRun(kc, "apiVersion: v1\nkind: Namespace\nmetadata: {name: shop}\n", time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	full := "//container.googleapis.com/" + clusterRel
	ns := full + "/k8s/namespaces/shop"
	svc := ns + "/services/cart"

	// The feed first, so its first poll records the namespace without the
	// Service.
	scope := "projects/" + p
	t.Setenv("PUBSUB_EMULATOR_HOST", psEndpoint)
	ps, err := pubsub.NewClient(ctx, p, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	topic, sub := scope+"/topics/k8s-feed", scope+"/subscriptions/k8s-feed-sub"
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ps.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: topic})
	})
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ps.SubscriptionAdminClient.DeleteSubscription(context.Background(), &pubsubpb.DeleteSubscriptionRequest{Subscription: sub})
	})
	feed, err := c.CreateFeed(ctx, &assetpb.CreateFeedRequest{Parent: scope, FeedId: "k8s", Feed: &assetpb.Feed{
		AssetTypes: []string{"k8s.io/Namespace"}, ContentType: assetpb.ContentType_RELATIONSHIP,
		RelationshipTypes: []string{"K8S_NAMESPACE_TO_SERVICE"},
		FeedOutputConfig:  &assetpb.FeedOutputConfig{Destination: &assetpb.FeedOutputConfig_PubsubDestination{PubsubDestination: &assetpb.PubsubDestination{Topic: topic}}}}})
	if err != nil {
		t.Fatalf("CreateFeed: %v", err)
	}
	t.Cleanup(func() { _ = c.DeleteFeed(context.Background(), &assetpb.DeleteFeedRequest{Name: feed.GetName()}) })

	// Export: every namespace and Service, one asset a line.
	sc := instanceStorage(t, h)
	bucket := strings.ToLower(p) + "-k8s"
	if err := sc.Bucket(bucket).Create(ctx, p, &storage.BucketAttrs{Location: "US-CENTRAL1"}); err != nil {
		t.Fatalf("create bucket: %v", err)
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
	if out, err := kubectlRun(kc, "apiVersion: v1\nkind: Service\nmetadata: {name: cart, namespace: shop}\nspec: {ports: [{port: 80}]}\n",
		time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	export := func(ct assetpb.ContentType, object string) map[string][]map[string]any {
		t.Helper()
		eop, err := c.ExportAssets(ctx, &assetpb.ExportAssetsRequest{Parent: scope, ContentType: ct,
			AssetTypes: []string{"k8s.io/Namespace", "k8s.io/Service"},
			OutputConfig: &assetpb.OutputConfig{Destination: &assetpb.OutputConfig_GcsDestination{GcsDestination: &assetpb.GcsDestination{
				ObjectUri: &assetpb.GcsDestination_Uri{Uri: "gs://" + bucket + "/" + object}}}}})
		if err != nil {
			t.Fatalf("ExportAssets: %v", err)
		}
		if _, err := eop.Wait(ctx); err != nil {
			t.Fatalf("ExportAssets: %v", err)
		}
		r, err := sc.Bucket(bucket).Object(object).NewReader(ctx)
		if err != nil {
			t.Fatalf("read the export: %v", err)
		}
		defer r.Close()
		b, _ := io.ReadAll(r)
		out := map[string][]map[string]any{}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var a map[string]any
			if err := json.Unmarshal([]byte(line), &a); err != nil {
				t.Fatalf("export line %q: %v", line, err)
			}
			n, _ := a["name"].(string)
			out[n] = append(out[n], a)
		}
		return out
	}
	res := export(assetpb.ContentType_RESOURCE, "resource.json")
	if a := res[ns]; len(a) != 1 || pick(a[0], "assetType", "asset_type") != "k8s.io/Namespace" {
		t.Errorf("the export's namespace = %v", a)
	} else if r, _ := a[0]["resource"].(map[string]any); r["parent"] != full || pick(r, "discoveryName", "discovery_name") != "io.k8s.api.core.v1.Namespace" {
		t.Errorf("the export's namespace resource = %v", r)
	}
	if a := res[svc]; len(a) != 1 || pick(a[0], "assetType", "asset_type") != "k8s.io/Service" {
		t.Errorf("the export's Service = %v", a)
	}
	if a := res[full+"/k8s/namespaces/kube-system"]; len(a) != 1 {
		t.Errorf("the export has no kube-system namespace: %v", a)
	}
	rels := export(assetpb.ContentType_RELATIONSHIP, "relationship.json")
	var toSvc, toCluster bool
	for _, a := range rels[ns] {
		ra, _ := pick(a, "relatedAsset", "related_asset").(map[string]any)
		rt := pick(ra, "relationshipType", "relationship_type")
		toSvc = toSvc || (rt == "K8S_NAMESPACE_TO_SERVICE" && ra["asset"] == svc)
		toCluster = toCluster || (rt == "NAMESPACE_TO_CLUSTER" && ra["asset"] == full)
	}
	if !toSvc || !toCluster {
		t.Errorf("the relationship export's namespace = %v", rels[ns])
	}

	// The feed: the Service's relationship starts, then ends.
	type msg struct {
		Asset struct {
			Name         string
			RelatedAsset *struct{ Asset, RelationshipType string }
		}
		Deleted bool
	}
	var mu sync.Mutex
	var msgs []msg
	seen := func(deleted bool) bool {
		for _, m := range msgs {
			if m.Asset.Name == ns && m.Deleted == deleted && m.Asset.RelatedAsset != nil && m.Asset.RelatedAsset.Asset == svc &&
				m.Asset.RelatedAsset.RelationshipType == "K8S_NAMESPACE_TO_SERVICE" {
				return true
			}
		}
		return false
	}
	receive := func(deleted bool) {
		t.Helper()
		rctx, rcancel := context.WithTimeout(ctx, 90*time.Second)
		defer rcancel()
		_ = ps.Subscriber(sub).Receive(rctx, func(_ context.Context, m *pubsub.Message) {
			m.Ack()
			var x msg
			if json.Unmarshal(m.Data, &x) != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			msgs = append(msgs, x)
			if seen(deleted) {
				rcancel()
			}
		})
		mu.Lock()
		defer mu.Unlock()
		if !seen(deleted) {
			t.Fatalf("the feed published no K8S_NAMESPACE_TO_SERVICE %s (deleted %v): %+v", svc, deleted, msgs)
		}
	}
	receive(false)
	if out, err := kubectlRun(kc, "", time.Minute, "delete", "service", "cart", "-n", "shop"); err != nil {
		t.Fatalf("kubectl delete: %v\n%s", err, out)
	}
	receive(true)
}

// pick is the first of a JSON object's keys it has: an export's line
// names its fields in camelCase or in the proto's snake_case.
func pick(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v
		}
	}
	return nil
}
