//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	asset "cloud.google.com/go/asset/apiv1"
	"cloud.google.com/go/asset/apiv1/assetpb"
	pubsub "cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Cloud Asset Inventory round 3 (#2366): every source, created through
// its product's own official client, is found by ListAssets,
// SearchAllResources and QueryAssets as its type allows, and its updates
// and deletions reach BatchGetAssetsHistory and a feed. The cases are
// batched: one project, one listing, one search, one query, one feed and
// one history read for all of a test's cases, so a shard pays for the
// inventory once.

// invAsset is an asset a case expects.
type invAsset struct {
	name, typ string
	// folder is set for an asset of the project's folder (a hierarchical
	// firewall policy), listed under the folder, not the project.
	folder bool
	// org is set for an asset of the organization (a workforce pool),
	// listed under the organization alone.
	org bool
}

// invMade is what a case made, and how it changes it.
type invMade struct {
	assets []invAsset
	// update changes the data of the assets named in updated.
	update  func(ctx context.Context) error
	updated []string
	// remove deletes the assets named in removed.
	remove  func(ctx context.Context) error
	removed []string
}

// invEnv is what a case makes its resources in.
type invEnv struct {
	// t is the test: a case's clients and cleanups belong to it, as its
	// subtest ends before the changes are made.
	t                       *testing.T
	project, number, folder string
	// later registers a cleanup on the test, not the case's subtest, so
	// the resources outlive the subtest that made them.
	later func(func())
}

// invCase makes one product's resources, in a subtest whose harness asks
// for the product's endpoints (it skips where they are not served).
type invCase struct {
	name string
	make func(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade
}

// Google's notes on a type's APIs (internal/assetinv/availability.go).
var (
	invUnlisted   = map[string]bool{"cloudresourcemanager.googleapis.com/Lien": true}
	invUnsearched = map[string]bool{"cloudresourcemanager.googleapis.com/TagBinding": true,
		"managedkafka.googleapis.com/ConnectCluster": true, "cloudbuild.googleapis.com/Build": true}
)

// invProject makes a folder and a project in it for a test's assets.
func invProject(t *testing.T, h *Harness, rmEndpoint, prefix string) invEnv {
	t.Helper()
	ctx := h.Context()
	fc, _, pc := foldersClientsAt(t, h, rmOptionsAt(rmEndpoint))
	fop, err := fc.CreateFolder(ctx, &rmpb.CreateFolderRequest{Folder: &rmpb.Folder{Parent: assetOrg, DisplayName: folderLabel(h, prefix)}})
	if err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	folder, err := fop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	project := v1ID(h, prefix)
	op, err := pc.CreateProject(ctx, &rmpb.CreateProjectRequest{Project: &rmpb.Project{ProjectId: project, Parent: folder.GetName()}})
	if err == nil {
		_, err = waitLRO(ctx, op)
	}
	if err != nil {
		t.Fatalf("CreateProject %s: %v", project, err)
	}
	t.Cleanup(func() {
		_, _ = pc.DeleteProject(context.Background(), &rmpb.DeleteProjectRequest{Name: "projects/" + project})
		_, _ = fc.DeleteFolder(context.Background(), &rmpb.DeleteFolderRequest{Name: folder.GetName()})
	})
	return invEnv{project: project, number: assetProjectNumber(t, h, rmEndpoint, project), folder: folder.GetName()}
}

// runInventoryCases makes every case's resources in one project, finds
// them, changes and deletes them, and reads the history and a feed.
func runInventoryCases(t *testing.T, h *Harness, prefix string, cases []invCase) {
	runInventoryCasesAt(t, h, h.Endpoint(EnvResourceManager), prefix, cases)
}

// runInventoryCasesAt is runInventoryCases with Resource Manager at
// rmEndpoint, under the name the shard gives it.
func runInventoryCasesAt(t *testing.T, h *Harness, rmEndpoint, prefix string, cases []invCase) {
	runInventoryCasesIn(t, h, rmEndpoint, invProject(t, h, rmEndpoint, prefix), cases)
}

// runInventoryCasesIn is runInventoryCasesAt in a project that exists
// already (e.folder empty where its folder is not the test's): BigQuery's,
// the one project its engine serves.
func runInventoryCasesIn(t *testing.T, h *Harness, rmEndpoint string, e invEnv, cases []invCase) {
	// The changes wait on the feed: longer than a harness context.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	e.later, e.t = t.Cleanup, t
	c := assetClient(t, h, rmEndpoint)
	start := time.Now().Add(-time.Second)

	var made []*invMade
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if m := tc.make(t, h.For(t), ctx, e); m != nil {
				made = append(made, m)
			}
		})
	}
	if len(made) == 0 {
		t.Skip("no case's product is served")
	}
	var all []invAsset
	types := map[string]bool{}
	orgAssets := false
	for _, m := range made {
		all = append(all, m.assets...)
		for _, a := range m.assets {
			types[a.typ] = true
			orgAssets = orgAssets || a.org
		}
	}
	// The scopes the cases' assets are under: the project, its folder
	// where the test made one, the organization where an asset is its.
	scopes := []string{"projects/" + e.project}
	if e.folder != "" {
		scopes = append(scopes, e.folder)
	}
	if orgAssets {
		scopes = append(scopes, assetOrg)
	}
	var typeList []string
	for ty := range types {
		typeList = append(typeList, ty)
	}
	sort.Strings(typeList)
	project := "projects/" + e.project

	// ListAssets and SearchAllResources, in the project and its folder.
	listed := map[string]*assetpb.Asset{}
	searched := map[string]*assetpb.ResourceSearchResult{}
	for _, scope := range scopes {
		for _, a := range listAssets(t, c, &assetpb.ListAssetsRequest{Parent: scope, AssetTypes: typeList, ContentType: assetpb.ContentType_RESOURCE}) {
			listed[a.GetName()] = a
		}
		for _, r := range searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: scope, AssetTypes: typeList}) {
			searched[r.GetName()] = r
		}
	}
	for _, a := range all {
		got := listed[a.name]
		switch {
		case invUnlisted[a.typ] && got != nil:
			t.Errorf("ListAssets listed %s, which Google keeps out of the list API", a.name)
		case !invUnlisted[a.typ] && got == nil:
			t.Errorf("ListAssets did not list %s (%s)", a.name, a.typ)
		case got != nil && (got.GetAssetType() != a.typ || len(got.GetResource().GetData().GetFields()) == 0 || got.GetResource().GetVersion() == ""):
			t.Errorf("%s = %s, version %q, data %v", a.name, got.GetAssetType(), got.GetResource().GetVersion(), got.GetResource().GetData())
		}
		r := searched[a.name]
		switch {
		case invUnsearched[a.typ] && r != nil:
			t.Errorf("SearchAllResources found %s, which Google keeps out of the search API", a.name)
		case !invUnsearched[a.typ] && r == nil:
			t.Errorf("SearchAllResources did not find %s (%s)", a.name, a.typ)
		case r != nil && r.GetAssetType() != a.typ:
			t.Errorf("search: %s is a %s", a.name, r.GetAssetType())
		}
	}

	// QueryAssets, where BigQuery is served: STANDARD_METADATA has every
	// exported asset.
	invOutsideProject := map[string]bool{}
	for _, a := range all {
		invOutsideProject[a.name] = a.folder || a.org
	}
	t.Run("QueryAssets", func(t *testing.T) {
		h.For(t).Endpoint(EnvBigQuery)
		var quoted []string
		want := map[string]bool{}
		for _, a := range all {
			if !invUnlisted[a.typ] {
				quoted = append(quoted, "'"+a.name+"'")
				want[a.name] = true
			}
		}
		for _, scope := range []string{project, assetOrg} {
			resp, err := c.QueryAssets(ctx, &assetpb.QueryAssetsRequest{Parent: scope, PageSize: 1000,
				Query: &assetpb.QueryAssetsRequest_Statement{Statement: "SELECT name, assetType FROM STANDARD_METADATA WHERE name IN (" +
					strings.Join(quoted, ", ") + ")"}})
			if err != nil {
				t.Fatalf("QueryAssets in %s: %v", scope, err)
			}
			got := map[string]bool{}
			for _, row := range resp.GetQueryResult().GetRows() {
				f, _ := row.AsMap()["f"].([]any)
				if len(f) == 2 {
					got[fmt.Sprint(f[0].(map[string]any)["v"])] = true
				}
			}
			for n := range want {
				if !got[n] && (scope == assetOrg || !invOutsideProject[n]) {
					t.Errorf("QueryAssets in %s: no row for %s", scope, n)
				}
			}
		}
	})

	// The changes: each update, a snapshot, each delete, a snapshot. A feed
	// made before them publishes them where Pub/Sub is served.
	var once sync.Once
	change := func() {
		once.Do(func() {
			snapshot := func() {
				for _, scope := range scopes {
					_ = listAssets(t, c, &assetpb.ListAssetsRequest{Parent: scope, AssetTypes: typeList})
				}
			}
			for _, m := range made {
				if m.update != nil {
					if err := m.update(ctx); err != nil {
						t.Errorf("update %v: %v", m.updated, err)
					}
				}
			}
			snapshot()
			for _, m := range made {
				if m.remove != nil {
					if err := m.remove(ctx); err != nil {
						t.Errorf("remove %v: %v", m.removed, err)
					}
				}
			}
			snapshot()
		})
	}
	var updated, removed []string
	typeOf := map[string]string{}
	folderAsset := map[string]bool{}
	for _, a := range all {
		typeOf[a.name] = a.typ
		folderAsset[a.name] = a.folder || a.org
	}
	// A project's feed watches the project's assets: a folder's are not
	// among them, as in Google's.
	fed := func(n string) bool { return !invUnlisted[typeOf[n]] && !folderAsset[n] }
	for _, m := range made {
		updated = append(updated, m.updated...)
		removed = append(removed, m.removed...)
	}
	t.Run("Feed", func(t *testing.T) {
		fh := h.For(t)
		psEndpoint := fh.Endpoint(EnvPubSub)
		t.Setenv("PUBSUB_EMULATOR_HOST", psEndpoint)
		ps, err := pubsub.NewClient(ctx, e.project, instanceGRPC())
		if err != nil {
			t.Fatal(err)
		}
		// Closed after the topic's deletion (cleanups run last first), and
		// named for the run: a project of the shard's is used again.
		e.later(func() { _ = ps.Close() })
		id := fmt.Sprintf("inv-feed-%d", time.Now().UnixNano()%1e9)
		topic, sub := project+"/topics/"+id, project+"/subscriptions/"+id
		if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
			t.Fatal(err)
		}
		if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
			t.Fatal(err)
		}
		e.later(func() {
			_ = ps.SubscriptionAdminClient.DeleteSubscription(context.Background(), &pubsubpb.DeleteSubscriptionRequest{Subscription: sub})
			_ = ps.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: topic})
		})
		var watched []string
		for _, n := range append(append([]string{}, updated...), removed...) {
			if fed(n) {
				watched = append(watched, n)
			}
		}
		if len(watched) == 0 {
			t.Skip("no change to watch")
		}
		feed, err := c.CreateFeed(ctx, &assetpb.CreateFeedRequest{Parent: project, FeedId: "inv-changes", Feed: &assetpb.Feed{
			AssetNames: watched, ContentType: assetpb.ContentType_RESOURCE,
			FeedOutputConfig: &assetpb.FeedOutputConfig{Destination: &assetpb.FeedOutputConfig_PubsubDestination{
				PubsubDestination: &assetpb.PubsubDestination{Topic: topic}}}}})
		if err != nil {
			t.Fatalf("CreateFeed: %v", err)
		}
		e.later(func() { _ = c.DeleteFeed(context.Background(), &assetpb.DeleteFeedRequest{Name: feed.GetName()}) })
		change()
		wantUpdate, wantDelete := map[string]bool{}, map[string]bool{}
		for _, n := range updated {
			if fed(n) {
				wantUpdate[n] = true
			}
		}
		for _, n := range removed {
			if fed(n) {
				wantDelete[n] = true
			}
		}
		var mu sync.Mutex
		rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		_ = ps.Subscriber(sub).Receive(rctx, func(_ context.Context, m *pubsub.Message) {
			m.Ack()
			var ta struct {
				Asset           struct{ Name string }
				PriorAsset      *struct{ Name string }
				PriorAssetState string
				Deleted         bool
			}
			if json.Unmarshal(m.Data, &ta) != nil {
				return // the welcome message
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case ta.Deleted:
				delete(wantDelete, ta.Asset.Name)
			case ta.PriorAssetState == "PRESENT" && ta.PriorAsset != nil:
				delete(wantUpdate, ta.Asset.Name)
			}
			if len(wantUpdate) == 0 && len(wantDelete) == 0 {
				cancel()
			}
		})
		mu.Lock()
		defer mu.Unlock()
		for n := range wantUpdate {
			t.Errorf("the feed published no update of %s", n)
		}
		for n := range wantDelete {
			t.Errorf("the feed published no deletion of %s", n)
		}
	})
	change()

	// BatchGetAssetsHistory: an updated asset has two windows, the
	// second's data not the first's; a removed asset's last window is its
	// deletion.
	byScope := map[string][]string{}
	for _, n := range append(append([]string{}, updated...), removed...) {
		parent := project
		if folderAsset[n] {
			parent = assetOrg
		}
		if !slicesContains(byScope[parent], n) {
			byScope[parent] = append(byScope[parent], n)
		}
	}
	windows := map[string][]*assetpb.TemporalAsset{}
	for parent, names := range byScope {
		for len(names) > 0 {
			chunk := names
			if len(chunk) > 100 {
				chunk = chunk[:100]
			}
			names = names[len(chunk):]
			resp, err := c.BatchGetAssetsHistory(ctx, &assetpb.BatchGetAssetsHistoryRequest{Parent: parent, AssetNames: chunk,
				ContentType: assetpb.ContentType_RESOURCE, ReadTimeWindow: &assetpb.TimeWindow{StartTime: timestamppb.New(start)}})
			if err != nil {
				t.Fatalf("BatchGetAssetsHistory: %v", err)
			}
			for _, ta := range resp.GetAssets() {
				windows[ta.GetAsset().GetName()] = append(windows[ta.GetAsset().GetName()], ta)
			}
		}
	}
	for _, n := range updated {
		var live []*assetpb.TemporalAsset
		for _, w := range windows[n] {
			if !w.GetDeleted() {
				live = append(live, w)
			}
		}
		if len(live) < 2 {
			t.Errorf("history of updated %s: %d live windows, want 2", n, len(live))
			continue
		}
		a, _ := json.Marshal(live[0].GetAsset().GetResource().GetData())
		b, _ := json.Marshal(live[len(live)-1].GetAsset().GetResource().GetData())
		if string(a) == string(b) {
			t.Errorf("history of updated %s: the data never changed", n)
		}
	}
	for _, n := range removed {
		ws := windows[n]
		if len(ws) == 0 || !ws[len(ws)-1].GetDeleted() {
			t.Errorf("history of removed %s: no deletion in %d windows", n, len(ws))
		}
	}
}

func slicesContains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// keepClient is a client closed when the test ends.
func keepClient(e invEnv, close func() error) { e.later(func() { _ = close() }) }

var _ = asset.NewRESTClient
