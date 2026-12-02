package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adminpb "cloud.google.com/go/iam/admin/apiv1/adminpb"
	asset "google.golang.org/api/cloudasset/v1"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
)

// countedSource registers a source of one bucket that counts its reads.
func countedSource(h iamAnalysis) *atomic.Int64 {
	var n atomic.Int64
	h.out.inventory().reg.Register(assetinv.Source{Service: "storage.googleapis.com", Types: []string{"storage.googleapis.com/Bucket"},
		List: func(ctx context.Context, project string) []assetinv.Resource {
			n.Add(1)
			return []assetinv.Resource{{Name: "//storage.googleapis.com/counted-" + project, AssetType: "storage.googleapis.com/Bucket",
				Data: map[string]any{"name": "counted-" + project}}}
		}})
	return &n
}

func historyOf(t *testing.T, f analysisFixture, name string, start time.Time) *asset.BatchGetAssetsHistoryResponse {
	t.Helper()
	code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:batchGetAssetsHistory", url.Values{
		"assetNames": {name}, "contentType": {"RESOURCE"},
		"readTimeWindow.startTime": {start.Format(time.RFC3339Nano)}}, "")
	return decode[asset.BatchGetAssetsHistoryResponse](t, code, b)
}

// batchGetAssetsHistory snapshots the requested assets' types only, and
// still records a requested asset's deletion with no list in between
// (main CI 46893405408: a snapshot of every service outlasted the
// client's deadline).
func TestInventoryHistoryReadsRequestedTypesOnly(t *testing.T) {
	f, h := newInventoryFixture(t)
	reads := countedSource(h)
	sa, err := f.reg.CreateServiceAccount(&adminpb.CreateServiceAccountRequest{Name: "projects/an-proj", AccountId: "short-lived"})
	if err != nil {
		t.Fatal(err)
	}
	name := "//iam.googleapis.com/projects/an-proj/serviceAccounts/" + sa.GetEmail()
	start := time.Now().UTC().Add(-time.Minute)
	// Never recorded: found by its service's types, no other service read.
	if got := historyOf(t, f, name, start); len(got.Assets) != 1 || got.Assets[0].Deleted {
		t.Fatalf("history before the deletion = %+v", got.Assets)
	}
	if n := reads.Load(); n != 0 {
		t.Errorf("a history read of a service account read the bucket source %d times", n)
	}
	if err := f.reg.DeleteServiceAccount("projects/an-proj/serviceAccounts/" + sa.GetEmail()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	got := historyOf(t, f, name, start)
	if len(got.Assets) != 2 || got.Assets[0].Deleted || !got.Assets[1].Deleted ||
		got.Assets[0].Window.EndTime == "" || got.Assets[0].Window.EndTime != got.Assets[1].Window.StartTime {
		t.Fatalf("history after the deletion = %+v", got.Assets)
	}
	if n := reads.Load(); n != 0 {
		t.Errorf("history reads read the bucket source %d times", n)
	}
	// The bucket's history is still whole: a full list records it, and a
	// service account's history read does not end it.
	bucket := "//storage.googleapis.com/counted-an-proj"
	if !hasAsset(listAll(t, f, "projects/an-proj", nil), bucket) {
		t.Fatal("the counted bucket is not listed")
	}
	historyOf(t, f, name, start)
	if b := historyOf(t, f, bucket, start); len(b.Assets) != 1 || b.Assets[0].Deleted {
		t.Errorf("the bucket's history = %+v", b.Assets)
	}
	// A name in no service's types is still looked for everywhere, and
	// refused when absent.
	before := reads.Load()
	if code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:batchGetAssetsHistory", url.Values{
		"assetNames": {"//nothing.googleapis.com/projects/an-proj/things/x"}, "contentType": {"RESOURCE"}}, ""); code != http.StatusBadRequest {
		t.Errorf("an unknown asset = %d %s", code, b)
	}
	if reads.Load() == before {
		t.Error("an unknown asset's history read did not fall back to every type")
	}
}

// A feed's polls snapshot the types it selects; an update that adds a
// type does not publish that type's existing assets as created, and
// publishes what changes after it.
func TestInventoryFeedPollsSelectedTypes(t *testing.T) {
	f, h := newInventoryFixture(t)
	reads := countedSource(h)
	var mu sync.Mutex
	var sent []string
	h.out.inventory().feeds.send = func(topic string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, string(data))
		return nil
	}
	body := `{"feedId":"sa-only","feed":{"assetTypes":["iam.googleapis.com/ServiceAccount"],"contentType":"RESOURCE",
		"feedOutputConfig":{"pubsubDestination":{"topic":"projects/an-proj/topics/changes"}}}}`
	code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj/feeds", nil, body)
	feed := decode[asset.Feed](t, code, b)
	h.pollFeeds(context.Background())
	if n := reads.Load(); n != 0 {
		t.Errorf("a service account feed read the bucket source %d times", n)
	}
	mu.Lock()
	sent = nil
	mu.Unlock()

	// The feed now selects buckets too: the bucket that exists is not
	// news; a service account made after the update is.
	code, b = f.call(t, http.MethodPatch, "/v1/"+feed.Name, nil,
		`{"feed":{"assetTypes":["iam.googleapis.com/ServiceAccount","storage.googleapis.com/Bucket"]},"updateMask":"assetTypes"}`)
	decode[asset.Feed](t, code, b)
	if reads.Load() == 0 {
		t.Error("the update did not record the bucket type it adds")
	}
	sa, err := f.reg.CreateServiceAccount(&adminpb.CreateServiceAccountRequest{Name: "projects/an-proj", AccountId: "after-update"})
	if err != nil {
		t.Fatal(err)
	}
	h.pollFeeds(context.Background())
	mu.Lock()
	defer mu.Unlock()
	var names []string
	for _, m := range sent {
		var ta asset.TemporalAsset
		if err := json.Unmarshal([]byte(m), &ta); err == nil && ta.Asset != nil {
			names = append(names, ta.Asset.Name)
		}
	}
	all := strings.Join(names, " ")
	if strings.Contains(all, "counted-an-proj") {
		t.Errorf("the existing bucket was published as a change: %v", names)
	}
	if !strings.Contains(all, sa.GetEmail()) {
		t.Errorf("the service account made after the update was not published: %v", names)
	}
}
