package dockergc

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

// load stands in for up's load of ref from the offline cache: Begin,
// then the image appears under id (unless it is there already), then
// Done, as prefetch.Loader records it.
func load(t *testing.T, f *fakeDocker, l *Loads, ref, id string) {
	t.Helper()
	before, err := ImageIDs(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Begin(ref, before); err != nil {
		t.Fatal(err)
	}
	if img, ok := f.images["sha256:"+id]; ok {
		img.tags = append(img.tags, ref)
	} else {
		f.image(id, nil, ref)
	}
	if err := l.Done(ref, "sha256:"+id, f.images["sha256:"+id].tags); err != nil {
		t.Fatal(err)
	}
}

func removedRefs(f *fakeDocker) []string {
	var out []string
	for _, c := range f.calls {
		if r, ok := strings.CutPrefix(c, "image rm "); ok {
			out = append(out, r)
		}
	}
	return out
}

// TestDeleteRemovesTheImagesLoadedFromTheCache2913: stop and delete
// remove, by ID, exactly the images up loaded from the offline cache
// that Docker did not hold before; an image whose ID was there before
// (under another name) keeps, and so does one a container uses, another
// instance references or that was tagged since. What is kept stays
// recorded for the next delete.
func TestDeleteRemovesTheImagesLoadedFromTheCache2913(t *testing.T) {
	f := newFake()
	// Before up: the user's own Spark image, pulled by tag, whose ID the
	// cache's archive of the same image has; and an image the user built.
	f.image("spark35", nil, "apache/spark:3.5.6")
	f.image("mine", nil, "me/app:1")
	l := LoadsIn(t.TempDir())
	load(t, f, l, "docker.io/apache/spark@sha256:aa", "spark35") // existed: same ID
	load(t, f, l, "docker.io/apache/spark@sha256:bb", "spark40") // new
	load(t, f, l, "docker.io/apache/hive@sha256:cc", "hive")     // new
	load(t, f, l, "cloudburrow.local/dataproc-node:x", "node")   // new, a container runs it
	load(t, f, l, "docker.io/library/zookeeper@sha256:dd", "zk") // new, tagged by the user since
	load(t, f, l, "docker.io/apache/flink@sha256:ee", "flink")   // new, another instance references it
	f.containers = append(f.containers, fakeContainer{id: "c1", image: "sha256:node", ref: "cloudburrow.local/dataproc-node:x"})
	f.images["sha256:zk"].tags = append(f.images["sha256:zk"].tags, "me/zk:latest")
	f.images["sha256:flink"].tags = append(f.images["sha256:flink"].tags, RefTag("other", "sha256:flink"))

	f.calls = nil
	res, err := RemoveLoaded(context.Background(), f, "w1", l)
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("RemoveLoaded: %v %v", err, res.Errors)
	}
	for _, id := range []string{"spark40", "hive"} {
		if f.has(id) {
			t.Errorf("image %s, loaded from the cache, is still in Docker", id)
		}
	}
	for _, id := range []string{"spark35", "mine", "node", "zk", "flink"} {
		if !f.has(id) {
			t.Errorf("image %s was removed; only images the loads added may be", id)
		}
	}
	for _, r := range removedRefs(f) {
		if strings.Contains(r, "spark:3.5.6") || strings.Contains(r, "me/") || strings.Contains(r, "sha256:aa") {
			t.Errorf("docker image rm %s: touched a name of an image that was there before, or one the user added", r)
		}
	}
	if len(res.Removed) != 2 || len(res.Kept) != 3 {
		t.Errorf("removed %d, kept %d; want 2 and 3: %+v", len(res.Removed), len(res.Kept), res.Kept)
	}
	// The kept ones stay recorded; the existing one and the removed ones
	// leave the record.
	left, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range left {
		ids = append(ids, e.ID)
	}
	slices.Sort(ids)
	if want := []string{"sha256:flink", "sha256:node", "sha256:zk"}; !slices.Equal(ids, want) {
		t.Errorf("record after the delete holds %v, want %v", ids, want)
	}
	// Once the container is gone, the next delete removes the node image.
	f.containers = nil
	if _, err := RemoveLoaded(context.Background(), f, "w1", l); err != nil {
		t.Fatal(err)
	}
	if f.has("node") {
		t.Error("the node image stayed after its container went")
	}
}

// TestDeleteAfterAnUpThatDiedMidLoad2913: an up that died between
// starting a load and recording its result leaves the IDs Docker held
// before; a later delete removes what the reference names now only when
// that ID was not among them, and forgets a load that never happened.
func TestDeleteAfterAnUpThatDiedMidLoad2913(t *testing.T) {
	f := newFake()
	f.image("old", nil, "apache/spark:3.5.6")
	l := LoadsIn(t.TempDir())
	before, _ := ImageIDs(context.Background(), f)
	for _, ref := range []string{"docker.io/apache/spark@sha256:new", "docker.io/apache/spark@sha256:old", "docker.io/apache/hive@sha256:none"} {
		if err := l.Begin(ref, before); err != nil {
			t.Fatal(err)
		}
	}
	// The loads ran; up died before recording them. The third never ran.
	f.image("new", nil, "docker.io/apache/spark@sha256:new")
	f.images["sha256:old"].tags = append(f.images["sha256:old"].tags, "docker.io/apache/spark@sha256:old")

	res, err := RemoveLoaded(context.Background(), f, "w1", l)
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("RemoveLoaded: %v %v", err, res.Errors)
	}
	if f.has("new") {
		t.Error("the image the dead up loaded is still in Docker")
	}
	if !f.has("old") {
		t.Error("the image that was in Docker before the dead up's load was removed")
	}
	if _, err := os.Stat(l.Path); !os.IsNotExist(err) {
		t.Errorf("the record is still there after everything was settled: %v", err)
	}
}

// TestDeleteNeverRemovesByName2913: a recorded image that is gone is not
// looked for by its name: an image the reference now names, another ID,
// stays.
func TestDeleteNeverRemovesByName2913(t *testing.T) {
	f := newFake()
	l := LoadsIn(t.TempDir())
	load(t, f, l, "cloudburrow.local/dataproc-node:x", "loaded")
	delete(f.images, "sha256:loaded")
	f.image("rebuilt", nil, "cloudburrow.local/dataproc-node:x")
	if _, err := RemoveLoaded(context.Background(), f, "w1", l); err != nil {
		t.Fatal(err)
	}
	if !f.has("rebuilt") {
		t.Error("an image with the recorded name but another ID was removed")
	}
	if r := removedRefs(f); len(r) > 0 {
		t.Errorf("docker image rm %v for a recorded image that is gone", r)
	}
}
