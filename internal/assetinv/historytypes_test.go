package assetinv

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

const (
	topicType  = "pubsub.googleapis.com/Topic"
	bucketType = "storage.googleapis.com/Bucket"
)

func topicAsset(n string) *assetpb.Asset {
	return &assetpb.Asset{Name: "//pubsub.googleapis.com/projects/p/topics/" + n, AssetType: topicType, Ancestors: []string{"projects/1"}}
}

func bucketAsset(n string) *assetpb.Asset {
	return &assetpb.Asset{Name: "//storage.googleapis.com/" + n, AssetType: bucketType, Ancestors: []string{"projects/1"}}
}

func coversAll(string) bool { return true }

// lastOf is an asset's latest version.
func lastOf(t *testing.T, h *History, name string) Version {
	t.Helper()
	vs, err := h.Versions(name)
	if err != nil || len(vs) == 0 {
		t.Fatalf("versions of %s = %v, %v", name, vs, err)
	}
	return vs[len(vs)-1]
}

// A snapshot of one type (a history read of a topic) records the
// deletion of a requested topic, ending its version at the snapshot, and
// leaves the other types' assets, absent from it, as they were (main CI
// 46893405408).
func TestHistoryTypeScopedDeletion(t *testing.T) {
	h := &History{St: store.NewMemory()}
	t0 := time.Now().Add(-time.Hour).UTC()
	keep, gone, b := topicAsset("keep"), topicAsset("gone"), bucketAsset("b")
	if err := h.Record("projects/p", []*assetpb.Asset{keep, gone, b}, t0, coversAll); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(time.Minute)
	topics := ForTypes([]string{topicType}, nil)
	if err := h.Record("projects/p", []*assetpb.Asset{keep}, t1, topics.Matches); err != nil {
		t.Fatal(err)
	}
	vs, _ := h.Versions(gone.GetName())
	if len(vs) != 2 || vs[0].Deleted || !vs[0].End.Equal(t1) || !vs[1].Deleted || !vs[1].Start.Equal(t1) || !vs[1].Open() {
		t.Fatalf("the deleted topic's versions = %+v; want a window ending at %v, then a deleted one", vs, t1)
	}
	if got, _ := h.Type(gone.GetName()); got != topicType {
		t.Errorf("Type = %q", got)
	}
	if v := lastOf(t, h, keep.GetName()); !v.Open() || v.Deleted || !v.Start.Equal(t0) {
		t.Errorf("the kept topic = %+v; want its first version, open", v)
	}
	if v := lastOf(t, h, b.GetName()); !v.Open() || v.Deleted {
		t.Errorf("the bucket, outside the snapshot's types = %+v; want it open", v)
	}
	// The window the history read answers: present, then deleted.
	w, err := Window(mustVersions(t, h, gone.GetName()), t0.Add(-time.Second), t1.Add(time.Second), assetpb.ContentType_RESOURCE)
	if err != nil || len(w) != 2 || w[0].GetDeleted() || !w[1].GetDeleted() {
		t.Errorf("window = %v, %v", w, err)
	}
	idx := strings.Join(h.Indexed("projects/p"), " ")
	if strings.Contains(idx, gone.GetName()) || !strings.Contains(idx, keep.GetName()) || !strings.Contains(idx, b.GetName()) {
		t.Errorf("index = %s", idx)
	}
	// The bucket's own snapshot, with no bucket, deletes it.
	t2 := t1.Add(time.Minute)
	if err := h.Record("projects/p", nil, t2, ForTypes([]string{bucketType}, nil).Matches); err != nil {
		t.Fatal(err)
	}
	if v := lastOf(t, h, b.GetName()); !v.Deleted || !v.Start.Equal(t2) {
		t.Errorf("the bucket after its type's snapshot = %+v; want deleted at %v", v, t2)
	}
	if v := lastOf(t, h, keep.GetName()); v.Deleted {
		t.Errorf("a bucket snapshot deleted the topic")
	}
	// A recreated topic opens a new version.
	t3 := t2.Add(time.Minute)
	if err := h.Record("projects/p", []*assetpb.Asset{gone}, t3, topics.Matches); err != nil {
		t.Fatal(err)
	}
	if vs := mustVersions(t, h, gone.GetName()); len(vs) != 3 || vs[2].Deleted || !vs[1].End.Equal(t3) {
		t.Errorf("recreated = %+v", vs)
	}
}

func mustVersions(t *testing.T, h *History, name string) []Version {
	t.Helper()
	vs, err := h.Versions(name)
	if err != nil {
		t.Fatal(err)
	}
	return vs
}

// A nil covers deletes nothing; a service-wide filter covers each of
// its types.
func TestHistoryCoversNothingOrAService(t *testing.T) {
	h := &History{St: store.NewMemory()}
	t0 := time.Now().Add(-time.Hour).UTC()
	a, b := topicAsset("a"), bucketAsset("b")
	if err := h.Record("projects/p", []*assetpb.Asset{a, b}, t0, coversAll); err != nil {
		t.Fatal(err)
	}
	if err := h.Record("projects/p", nil, t0.Add(time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	if lastOf(t, h, a.GetName()).Deleted || lastOf(t, h, b.GetName()).Deleted {
		t.Fatal("a snapshot covering no type deleted an asset")
	}
	if err := h.Record("projects/p", nil, t0.Add(2*time.Minute), ForTypes(nil, []string{"pubsub.googleapis.com"}).Matches); err != nil {
		t.Fatal(err)
	}
	if !lastOf(t, h, a.GetName()).Deleted || lastOf(t, h, b.GetName()).Deleted {
		t.Errorf("a pubsub.googleapis.com snapshot: topic deleted %v, bucket deleted %v; want true, false",
			lastOf(t, h, a.GetName()).Deleted, lastOf(t, h, b.GetName()).Deleted)
	}
}

// countingStore counts reads of asset versions.
type countingStore struct {
	store.Store
	reads atomic.Int64
}

func (c *countingStore) Get(key string) ([]byte, error) {
	if strings.HasPrefix(key, versionsKey) {
		c.reads.Add(1)
	}
	return c.Store.Get(key)
}

// A snapshot of one type reads none of the other types' records: the
// index keeps each asset's type.
func TestHistoryTypeScopedSnapshotReadsItsTypeOnly(t *testing.T) {
	st := &countingStore{Store: store.NewMemory()}
	h := &History{St: st}
	t0 := time.Now().Add(-time.Hour).UTC()
	as := []*assetpb.Asset{topicAsset("t")}
	for i := range 500 {
		as = append(as, bucketAsset(fmt.Sprintf("b-%03d", i)))
	}
	if err := h.Record("projects/p", as, t0, coversAll); err != nil {
		t.Fatal(err)
	}
	st.reads.Store(0)
	if err := h.Record("projects/p", nil, t0.Add(time.Minute), ForTypes([]string{topicType}, nil).Matches); err != nil {
		t.Fatal(err)
	}
	if n := st.reads.Load(); n != 1 {
		t.Errorf("a topic snapshot read %d version records; want 1 (the deleted topic's)", n)
	}
	if !lastOf(t, h, "//pubsub.googleapis.com/projects/p/topics/t").Deleted {
		t.Error("the topic is not deleted")
	}
	// Nothing changed: nothing is written.
	before, _ := st.List("")
	if err := h.Record("projects/p", nil, t0.Add(2*time.Minute), ForTypes([]string{topicType}, nil).Matches); err != nil {
		t.Fatal(err)
	}
	if after, _ := st.List(""); len(after) != len(before) {
		t.Errorf("an unchanged snapshot wrote %d keys", len(after)-len(before))
	}
}

// An index written before it kept types (a list of names) still records
// a type-scoped deletion, and is rewritten with the types.
func TestHistoryLegacyIndex(t *testing.T) {
	h := &History{St: store.NewMemory()}
	t0 := time.Now().Add(-time.Hour).UTC()
	a, b := topicAsset("a"), bucketAsset("b")
	if err := h.Record("projects/p", []*assetpb.Asset{a, b}, t0, coversAll); err != nil {
		t.Fatal(err)
	}
	old, _ := json.Marshal([]string{a.GetName(), b.GetName()})
	if err := h.St.Put(indexKey+"projects/p", old); err != nil {
		t.Fatal(err)
	}
	if got := h.Indexed("projects/p"); len(got) != 2 {
		t.Fatalf("legacy Indexed = %v", got)
	}
	if err := h.Record("projects/p", nil, t0.Add(time.Minute), ForTypes([]string{topicType}, nil).Matches); err != nil {
		t.Fatal(err)
	}
	if !lastOf(t, h, a.GetName()).Deleted || lastOf(t, h, b.GetName()).Deleted {
		t.Fatal("legacy index: want the topic deleted and the bucket kept")
	}
	raw, _ := h.St.Get(indexKey + "projects/p")
	var idx map[string]string
	if err := json.Unmarshal(raw, &idx); err != nil || len(idx) != 1 || idx[b.GetName()] != bucketType {
		t.Errorf("rewritten index = %s, %v", raw, err)
	}
}

func TestTypeFilterForTypesAndUnion(t *testing.T) {
	f := ForTypes([]string{"pubsub.googleapis.com/Topic"}, []string{"storage.googleapis.com"})
	for typ, want := range map[string]bool{
		"pubsub.googleapis.com/Topic": true, "pubsub.googleapis.com/Subscription": false,
		"storage.googleapis.com/Bucket": true, "pubsubXgoogleapis.com/Topic": false, "storage.googleapis.comX/Bucket": false,
	} {
		if f.Matches(typ) != want {
			t.Errorf("ForTypes matches %s = %v", typ, !want)
		}
	}
	if !ForTypes(nil, nil).Empty() {
		t.Error("ForTypes() keeps some types; want every type")
	}
	u := Union(ForTypes([]string{"a.googleapis.com/A"}, nil), ForTypes([]string{"b.googleapis.com/B"}, nil))
	if u.Empty() || !u.Matches("a.googleapis.com/A") || !u.Matches("b.googleapis.com/B") || u.Matches("c.googleapis.com/C") {
		t.Error("Union of two types")
	}
	if !Union(ForTypes([]string{"a.googleapis.com/A"}, nil), nil).Empty() {
		t.Error("Union with every type keeps some")
	}
}
