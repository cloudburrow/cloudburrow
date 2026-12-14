package dockergc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
)

// fakeDocker is the part of Docker the cleanup reads and changes: images,
// containers, kind clusters' nodes and the images they hold, and volumes.
type fakeDocker struct {
	images     map[string]*fakeImage
	containers []fakeContainer
	volumes    map[string]map[string]string // name -> labels
	mounted    map[string]bool              // volumes a container mounts
	calls      []string
}

type fakeImage struct {
	tags   []string
	labels map[string]string
	size   int64
}

type fakeContainer struct {
	id, image, ref string
	cluster        string // kind cluster label, if a node
	running        bool
	nodeImages     []string // tags the node's runtime holds
}

func newFake() *fakeDocker {
	return &fakeDocker{images: map[string]*fakeImage{}, volumes: map[string]map[string]string{}, mounted: map[string]bool{}}
}

func (f *fakeDocker) image(id string, labels map[string]string, tags ...string) {
	f.images["sha256:"+id] = &fakeImage{tags: tags, labels: labels, size: 113_000_000}
}

func (f *fakeDocker) node(cluster string, running bool, holds ...string) {
	f.containers = append(f.containers, fakeContainer{id: "c-" + cluster + fmt.Sprint(len(f.containers)), image: "sha256:node",
		ref: "kindest/node", cluster: cluster, running: running, nodeImages: holds})
}

func (f *fakeDocker) Run(_ context.Context, name string, args ...string) (string, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if name != "docker" {
		return "", errors.New("not docker")
	}
	j := strings.Join(args, " ")
	switch {
	case j == "image ls -a -q --no-trunc":
		var out []string
		for id := range f.images {
			out = append(out, id)
		}
		sort.Strings(out)
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "image ls -q --no-trunc"):
		var out []string
		if repo, ok := strings.CutPrefix(args[len(args)-1], "reference="); ok {
			for id, img := range f.images {
				for _, t := range img.tags {
					if r, _, _ := strings.Cut(t, ":"); r == repo {
						out = append(out, id)
					}
				}
			}
			sort.Strings(out)
			return strings.Join(out, "\n"), nil
		}
		filter := ""
		if i := strings.Index(j, "label="); i >= 0 {
			filter = j[i+len("label="):]
		}
		key, val, byValue := strings.Cut(filter, "=")
		for id, img := range f.images {
			if filter != "" {
				if v, ok := img.labels[key]; !ok || byValue && v != val {
					continue
				}
			}
			for range max(1, len(img.tags)) {
				out = append(out, id)
			}
		}
		sort.Strings(out)
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "image inspect --format {{.Id}} "):
		if f.lookup(args[len(args)-1]) == "" {
			return "", errors.New("no such image")
		}
		return f.lookup(args[len(args)-1]), nil
	case strings.HasPrefix(j, "image inspect --format"):
		var out []string
		for _, ref := range args[4:] {
			id := f.lookup(ref)
			if id == "" {
				return "", errors.New("no such image " + ref)
			}
			img := f.images[id]
			idj, _ := json.Marshal(id)
			tj, _ := json.Marshal(img.tags)
			lj, _ := json.Marshal(map[string]any{"Labels": img.labels})
			out = append(out, fmt.Sprintf("%s\t%s\t%s\t%d", idj, tj, lj, img.size))
		}
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "image rm "):
		ref := args[2]
		id := f.lookup(ref)
		if id == "" {
			return "", errors.New("no such image")
		}
		for _, c := range f.containers {
			if c.image == id {
				return "", errors.New("image is being used by a container")
			}
		}
		img := f.images[id]
		if ref != id {
			var rest []string
			for _, t := range img.tags {
				if t != ref {
					rest = append(rest, t)
				}
			}
			img.tags = rest
			if len(rest) > 0 {
				return "Untagged: " + ref, nil
			}
		} else if len(img.tags) > 1 {
			return "", errors.New("image is referenced in multiple repositories")
		}
		delete(f.images, id)
		return "Deleted: " + id, nil
	case args[0] == "tag" && len(args) == 3:
		id := f.lookup(args[1])
		if id == "" {
			return "", errors.New("no such image")
		}
		if other := f.lookup(args[2]); other != "" && other != id {
			// Docker moves a tag to the image it is given.
			f.untag(other, args[2])
		}
		if !slices.Contains(f.images[id].tags, args[2]) {
			f.images[id].tags = append(f.images[id].tags, args[2])
		}
		return "", nil
	case j == "ps -a -q --no-trunc":
		var out []string
		for _, c := range f.containers {
			out = append(out, c.id)
		}
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "container inspect"):
		var out []string
		for _, id := range args[4:] {
			for _, c := range f.containers {
				if c.id == id {
					out = append(out, c.image+"\t"+c.ref)
				}
			}
		}
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "ps --filter label="+kindClusterLabel), strings.HasPrefix(j, "ps -a --filter label="+kindClusterLabel):
		all := args[1] == "-a"
		var out []string
		for _, c := range f.containers {
			if c.cluster == "" || (!all && !c.running) {
				continue
			}
			if all {
				out = append(out, c.cluster)
			} else {
				out = append(out, c.cluster+"\t"+c.id)
			}
		}
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "exec "):
		for _, c := range f.containers {
			if c.id == args[1] && c.running {
				type img struct {
					ID       string   `json:"id"`
					RepoTags []string `json:"repoTags"`
				}
				var doc struct {
					Images []img `json:"images"`
				}
				for _, t := range c.nodeImages {
					doc.Images = append(doc.Images, img{ID: "sha256:node-" + t, RepoTags: []string{t}})
				}
				b, _ := json.Marshal(doc)
				return string(b), nil
			}
		}
		return "", errors.New("container is not running")
	case strings.HasPrefix(j, "volume ls -q --filter label="):
		key, val, _ := strings.Cut(strings.TrimPrefix(args[4], "label="), "=")
		var out []string
		for n, l := range f.volumes {
			if v, ok := l[key]; ok && v == val {
				out = append(out, n)
			}
		}
		sort.Strings(out)
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "volume ls --filter label="):
		key := strings.TrimPrefix(args[3], "label=")
		var out []string
		for n, l := range f.volumes {
			if v, ok := l[key]; ok {
				out = append(out, n+"\t"+v)
			}
		}
		sort.Strings(out)
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "volume rm "):
		if f.mounted[args[2]] {
			return "", errors.New("volume is in use")
		}
		delete(f.volumes, args[2])
		return args[2], nil
	}
	return "", fmt.Errorf("unexpected docker %s", j)
}

// untag removes tag from the image id.
func (f *fakeDocker) untag(id, tag string) {
	img := f.images[id]
	img.tags = slices.DeleteFunc(slices.Clone(img.tags), func(t string) bool { return t == tag })
}

// lookup resolves an ID or a tag to an ID.
func (f *fakeDocker) lookup(ref string) string {
	if _, ok := f.images[ref]; ok {
		return ref
	}
	for id, img := range f.images {
		for _, t := range img.tags {
			if t == ref {
				return id
			}
		}
	}
	return ""
}

func (f *fakeDocker) has(id string) bool { _, ok := f.images["sha256:"+id]; return ok }

func inst(name string) map[string]string { return map[string]string{InstanceLabel: name} }

func TestLabels(t *testing.T) {
	if got := LabelArgs("w1"); strings.Join(got, " ") != "--label io.cloudburrow.instance=w1" {
		t.Errorf("LabelArgs = %v", got)
	}
	if LabelArgs("") != nil {
		t.Error("LabelArgs of no instance labels")
	}
	if got := LabelDockerfile("127.0.0.1:5000/build-1:latest", "w1"); got != "FROM 127.0.0.1:5000/build-1:latest\nLABEL io.cloudburrow.instance=\"w1\"\n" {
		t.Errorf("LabelDockerfile = %q", got)
	}
	if ClusterName("cloudburrow") != "cloudburrow" || ClusterName("w1") != "cloudburrow-w1" {
		t.Error("ClusterName differs from config.ClusterName")
	}
}

func TestKnownRepository(t *testing.T) {
	for ref, want := range map[string]bool{
		"dev.local/cloudburrow-storage:0123456789abcdef":             true,
		"dev.local/cloudburrow-bigquery:0123456789abcdef":            true,
		"dev.local/us-central1-docker.pkg.dev/p/r/app:latest":        true,
		"dev.local/us-docker.pkg.dev/p/r/app:v1":                     true,
		"dev.local/gcr.io/p/app:latest":                              true,
		"dev.local/eu.gcr.io/p/app:latest":                           true,
		"cloudburrow.local/spark-container:0123":                     true,
		"cloudburrow-vm-debian-12:1ab64d203ce3":                      true,
		"dev.local/myapp:1":                                          false,
		"dev.local/docker.io/library/nginx:1":                        false,
		"us-central1-docker.pkg.dev/p/r/app:latest":                  false,
		"gcr.io/distroless/static-debian12:latest":                   false,
		"kindest/node:v1.36.4":                                       false,
		"dev.local/gcr.io":                                           false,
		"example.com/dev.local/cloudburrow-storage:0123456789abcdef": false,
	} {
		if got := KnownRepository(ref); got != want {
			t.Errorf("KnownRepository(%s) = %v, want %v", ref, got, want)
		}
	}
}

// Stop removes what was labelled for the instance and nothing else: not
// another instance's, not an unlabelled one, not one a container uses,
// not one another running instance's nodes hold.
func TestCleanInstance(t *testing.T) {
	f := newFake()
	f.image("mine", inst("w1"), "dev.local/us-central1-docker.pkg.dev/p/r/app:latest")
	f.image("mine2", inst("w1"), "dev.local/gcr.io/p/a:v1", "dev.local/gcr.io/p/a:v2")
	f.image("dangling", inst("w1"))
	f.image("shared", inst("w1"), "dev.local/cloudburrow-storage:aaaa")
	f.image("inuse", inst("w1"), "dev.local/gcr.io/p/b:v1")
	f.image("other", inst("w2"), "dev.local/gcr.io/p/c:v1")
	f.image("user", nil, "dev.local/myapp:1")
	f.image("unlabelled", nil, "dev.local/cloudburrow-storage:bbbb")
	f.node("cloudburrow-w1", false) // stopped
	f.node("cloudburrow-w2", true, "dev.local/cloudburrow-storage:aaaa")
	f.containers = append(f.containers, fakeContainer{id: "app", image: "sha256:inuse", ref: "dev.local/gcr.io/p/b:v1"})
	f.volumes["cb-build-ws"] = map[string]string{legacyVolumeLabel: "w1"}
	f.volumes["anon1"] = map[string]string{InstanceLabel: "w1"}
	f.volumes["busy"] = map[string]string{InstanceLabel: "w1"}
	f.volumes["theirs"] = map[string]string{InstanceLabel: "w2"}
	f.volumes["users"] = map[string]string{}
	f.mounted["busy"] = true

	res, err := CleanInstance(context.Background(), f, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"mine", "mine2", "dangling"} {
		if f.has(id) {
			t.Errorf("image %s was not removed", id)
		}
	}
	for _, id := range []string{"shared", "inuse", "other", "user", "unlabelled"} {
		if !f.has(id) {
			t.Errorf("image %s was removed", id)
		}
	}
	if len(res.Removed) != 3 || len(res.Kept) != 2 {
		t.Errorf("removed %v, kept %v", res.Removed, res.Kept)
	}
	for _, k := range res.Kept {
		if k.Image.ID == "sha256:shared" && k.Reason != "cluster cloudburrow-w2 uses it" ||
			k.Image.ID == "sha256:inuse" && k.Reason != "a container uses it" {
			t.Errorf("kept %s: %s", k.Image.ID, k.Reason)
		}
	}
	sort.Strings(res.Volumes)
	if strings.Join(res.Volumes, ",") != "anon1,cb-build-ws" || len(res.Errors) != 1 {
		t.Errorf("volumes removed %v, errors %v", res.Volumes, res.Errors)
	}
	for _, v := range []string{"busy", "theirs", "users"} {
		if _, ok := f.volumes[v]; !ok {
			t.Errorf("volume %s was removed", v)
		}
	}
	for _, c := range f.calls {
		if strings.Contains(c, " -f") && strings.HasPrefix(c, "image rm") {
			t.Errorf("forced removal: %s", c)
		}
	}
}

// A shared image another instance built and left, because this one still
// used it, goes with this one's stop once its builder no longer runs.
func TestCleanInstanceAdoptsSharedImage(t *testing.T) {
	f := newFake()
	f.image("shared", inst("w2"), "dev.local/cloudburrow-storage:aaaa")
	f.image("w2only", inst("w2"), "dev.local/gcr.io/p/c:v1")
	f.image("w3", inst("w3"), "dev.local/cloudburrow-bigquery:cccc")
	f.node("cloudburrow-w1", false)
	f.node("cloudburrow-w2", false)
	f.node("cloudburrow-w3", true)
	used := map[string]bool{"dev.local/cloudburrow-storage:aaaa": true, "dev.local/cloudburrow-bigquery:cccc": true}
	res, err := CleanInstance(context.Background(), f, "w1", used)
	if err != nil {
		t.Fatal(err)
	}
	if f.has("shared") || !f.has("w2only") || !f.has("w3") || len(res.Removed) != 1 {
		t.Errorf("removed %v; left %v", res.Removed, f.images)
	}
}

// Without an instance name there is no label to clean by.
func TestCleanInstanceNoInstance(t *testing.T) {
	if _, err := CleanInstance(context.Background(), newFake(), "", nil); err == nil {
		t.Error("CleanInstance with no instance ran")
	}
}

// gc lists unlabelled CloudBurrow builds and orphans, never the user's own
// images, never one a container uses or a running node holds.
func TestCollect(t *testing.T) {
	f := newFake()
	f.image("old-storage", nil, "dev.local/cloudburrow-storage:1111")
	f.image("old-run", nil, "dev.local/us-central1-docker.pkg.dev/p/r/app:latest")
	f.image("vm", map[string]string{ownedLabel: "true"}, "cloudburrow-vm-debian-12:1ab64d203ce3")
	f.image("orphan", inst("gone"), "dev.local/gcr.io/p/a:v1")
	f.image("stopped", inst("w1"), "dev.local/gcr.io/p/b:v1")
	f.image("user", nil, "dev.local/myapp:1")
	f.image("mixed", nil, "dev.local/cloudburrow-storage:2222", "myrepo/storage:copy")
	f.image("dangling", nil)
	f.image("running-node", nil, "dev.local/cloudburrow-storage:3333")
	f.image("container", nil, "dev.local/gcr.io/p/c:v1")
	f.image("base", nil, "gcr.io/distroless/static-debian12:latest")
	f.node("cloudburrow-w1", false)
	f.node("cloudburrow-demo", true, "dev.local/cloudburrow-storage:3333")
	f.containers = append(f.containers, fakeContainer{id: "app", image: "sha256:container", ref: "dev.local/gcr.io/p/c:v1"})
	f.volumes["orphan-vol"] = map[string]string{InstanceLabel: "gone"}
	f.volumes["kept-vol"] = map[string]string{InstanceLabel: "w1"}
	f.volumes["legacy-orphan"] = map[string]string{legacyVolumeLabel: "gone2"}
	f.volumes["users"] = map[string]string{"com.example": "x"}

	imgs, err := Collect(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, i := range imgs {
		got = append(got, strings.TrimPrefix(i.ID, "sha256:"))
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "old-run,old-storage,orphan,vm" {
		t.Errorf("Collect = %v", got)
	}
	vols, err := OrphanVolumes(context.Background(), f)
	sort.Strings(vols)
	if err != nil || strings.Join(vols, ",") != "legacy-orphan,orphan-vol" {
		t.Errorf("OrphanVolumes = %v, %v", vols, err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "image rm") || strings.HasPrefix(c, "volume rm") {
			t.Errorf("Collect removed something: %s", c)
		}
	}
}

func TestRemoveImageUntagsEachTag(t *testing.T) {
	f := newFake()
	f.image("x", inst("w1"), "dev.local/gcr.io/p/a:v1", "dev.local/gcr.io/p/a:v2")
	if err := RemoveImage(context.Background(), f, Image{ID: "sha256:x", Tags: []string{"dev.local/gcr.io/p/a:v1", "dev.local/gcr.io/p/a:v2"}}); err != nil || f.has("x") {
		t.Errorf("RemoveImage = %v; left %v", err, f.images)
	}
	f.image("y", inst("w1"))
	f.containers = append(f.containers, fakeContainer{id: "c", image: "sha256:y"})
	if err := RemoveImage(context.Background(), f, Image{ID: "sha256:y"}); err == nil || !f.has("y") {
		t.Errorf("RemoveImage of a used image = %v", err)
	}
}

func moveOf(name string) map[string]string { return map[string]string{MoveLabel: name} }

// A move's image (#2259) is the instance's: delete removes it once the
// node that ran from it is gone, stop keeps it while the node exists, and
// it is never another instance's to remove.
func TestCleanInstanceRemovesMoveImages(t *testing.T) {
	f := newFake()
	f.image("moved", moveOf("w1"), "cloudburrow.local/move-w1-cloudburrow-w1-control-plane:1764000000")
	f.image("theirs", moveOf("w2"), "cloudburrow.local/move-w2-cloudburrow-w2-control-plane:1764000000")
	f.containers = append(f.containers, fakeContainer{id: "w2-node", image: "sha256:theirs",
		ref: "cloudburrow.local/move-w2-cloudburrow-w2-control-plane:1764000000", cluster: "cloudburrow-w2"})
	// Stop: the stopped node runs from the move's image still.
	f.containers = append(f.containers, fakeContainer{id: "w1-node", image: "sha256:moved",
		ref: "cloudburrow.local/move-w1-cloudburrow-w1-control-plane:1764000000", cluster: "cloudburrow-w1"})
	res, err := CleanInstance(context.Background(), f, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.has("moved") || len(res.Kept) != 1 || res.Kept[0].Image.ID != "sha256:moved" {
		t.Fatalf("stop: removed %v, kept %v", res.Removed, res.Kept)
	}
	// Delete: the node is gone, and its image with it.
	f.containers = f.containers[:1]
	res, err = CleanInstance(context.Background(), f, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.has("moved") || len(res.Removed) != 1 || res.Removed[0].Instance() != "w1" {
		t.Errorf("delete: removed %v, kept %v; the move's image is there still: %v", res.Removed, res.Kept, f.has("moved"))
	}
	if !f.has("theirs") {
		t.Error("w1's delete removed w2's move image")
	}
}

// The end of a move removes the instance's move images nothing runs from,
// on each end, and only those: not the one its containers run from, not
// another instance's, not the instance's other images.
func TestCleanMoveImages(t *testing.T) {
	f := newFake()
	f.image("stale", moveOf("w1"), "cloudburrow.local/move-w1-cloudburrow-w1-control-plane:1764000000")
	f.image("stale2", moveOf("w1"), "cloudburrow.local/move-w1-cloudburrow-w1-worker:1764000000")
	f.image("current", moveOf("w1"), "cloudburrow.local/move-w1-cloudburrow-w1-control-plane:1764000999")
	f.image("theirs", moveOf("w1x"), "cloudburrow.local/move-w1x-cloudburrow-w1x-control-plane:1764000000")
	f.image("built", inst("w1"), "dev.local/cloudburrow-storage:aaaa")
	f.containers = append(f.containers, fakeContainer{id: "node", image: "sha256:current",
		ref: "cloudburrow.local/move-w1-cloudburrow-w1-control-plane:1764000999", cluster: "cloudburrow-w1", running: true})
	res, err := CleanMoveImages(context.Background(), f, "w1")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"stale", "stale2"} {
		if f.has(id) {
			t.Errorf("move image %s was not removed", id)
		}
	}
	for _, id := range []string{"current", "theirs", "built"} {
		if !f.has(id) {
			t.Errorf("image %s was removed", id)
		}
	}
	if len(res.Removed) != 2 || len(res.Kept) != 1 || len(res.Errors) != 0 {
		t.Errorf("removed %v, kept %v, errors %v", res.Removed, res.Kept, res.Errors)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "image rm") && strings.Contains(c, " -f") {
			t.Errorf("forced removal: %s", c)
		}
	}
	if _, err := CleanMoveImages(context.Background(), f, ""); err == nil {
		t.Error("CleanMoveImages of no instance ran")
	}
}

func refTo(instance, id string) string { return RefTag(instance, "sha256:"+id) }

func TestRefTag(t *testing.T) {
	if got := RefTag("w1", "sha256:abc"); got != "cloudburrow.local/ref/w1:abc" {
		t.Errorf("RefTag = %s", got)
	}
	for tag, want := range map[string]string{
		"cloudburrow.local/ref/w1:abc":        "w1",
		"cloudburrow.local/ref/cloudburrow:a": "cloudburrow",
		"cloudburrow.local/ref/w1/x:abc":      "",
		"cloudburrow.local/refs/w1:abc":       "",
		"cloudburrow-onprem:abc":              "",
	} {
		if got := refInstance(tag); got != want {
			t.Errorf("refInstance(%s) = %q, want %q", tag, got, want)
		}
	}
}

// Two instances share the on-premises routers' image, which carries the
// label of the instance that built it first (#2597). That instance's stop
// keeps it, less its own reference, while the other references it; the
// other's stop then removes it.
func TestCleanInstanceKeepsImageAnotherInstanceReferences(t *testing.T) {
	f := newFake()
	const shared = "cloudburrow-onprem:b22457d27f58"
	f.image("onprem", map[string]string{InstanceLabel: "w1", ownedLabel: "true"}, shared)
	f.image("vm", inst("w2"), "cloudburrow-vm-debian-12:1ab64d203ce3")
	f.image("w1only", inst("w1"), "dev.local/gcr.io/p/a:v1")
	ctx := context.Background()
	for _, ref := range []struct{ instance, image string }{
		{"w1", shared}, {"w2", shared}, {"w1", "cloudburrow-vm-debian-12:1ab64d203ce3"},
		{"w2", "cloudburrow-vm-debian-12:1ab64d203ce3"}, {"w1", "dev.local/gcr.io/p/a:v1"},
	} {
		if err := Reference(ctx, DockerOf(f), ref.instance, ref.image); err != nil {
			t.Fatal(err)
		}
	}
	f.node("cloudburrow-w1", false)
	f.node("cloudburrow-w2", true) // its nodes hold none of them: the routers are plain containers

	res, err := CleanInstance(ctx, f, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.has("onprem") || !f.has("vm") || f.has("w1only") {
		t.Fatalf("w1's stop removed %v; left %v", res.Removed, f.images)
	}
	if f.lookup(shared) != "sha256:onprem" {
		t.Errorf("w1's stop untagged %s", shared)
	}
	if f.lookup(refTo("w1", "onprem")) != "" || f.lookup(refTo("w1", "vm")) != "" {
		t.Error("w1's stop left its own references")
	}
	if f.lookup(refTo("w2", "onprem")) == "" || f.lookup(refTo("w2", "vm")) == "" {
		t.Error("w1's stop removed w2's references")
	}
	// The VM image is w2's, which runs: never w1's to remove.
	if len(res.Kept) != 1 || res.Kept[0].Image.ID != "sha256:onprem" || len(res.Errors) != 0 {
		t.Errorf("kept %v, errors %v", res.Kept, res.Errors)
	}
	for _, k := range res.Kept {
		if k.Reason != "instance w2 uses it" {
			t.Errorf("kept %s: %s", k.Image.ID, k.Reason)
		}
	}
	// w2 still has its image; once it stops, nothing references it.
	if err := Use(ctx, DockerOf(f), "w2", shared, func() error { t.Fatal("rebuilt an image that is there"); return nil }); err != nil {
		t.Fatal(err)
	}
	f.containers = nil
	f.node("cloudburrow-w1", false)
	f.node("cloudburrow-w2", false)
	res, err = CleanInstance(ctx, f, "w2", nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.has("onprem") || f.has("vm") || len(res.Removed) != 2 {
		t.Errorf("w2's stop removed %v, kept %v; left %v", res.Removed, res.Kept, f.images)
	}
}

// A reference to an image CloudBurrow did not make (none of its labels or
// repositories) never makes it removable: only the reference goes.
func TestCleanInstanceNeverRemovesForeignReferencedImage(t *testing.T) {
	f := newFake()
	f.image("user", nil, "dev.local/myapp:1")
	if err := Reference(context.Background(), DockerOf(f), "w1", "dev.local/myapp:1"); err != nil {
		t.Fatal(err)
	}
	res, err := CleanInstance(context.Background(), f, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.has("user") || len(res.Removed) != 0 || f.lookup(refTo("w1", "user")) != "" {
		t.Errorf("removed %v, kept %v; images %v", res.Removed, res.Kept, f.images)
	}
}

// An image whose only tag is the instance's reference is removed with the
// reference when nothing else holds it, and kept with it when a container
// uses it (untagging the last tag would remove it).
func TestCleanInstanceReferenceOnlyTag(t *testing.T) {
	f := newFake()
	f.image("bare", inst("w1"), refTo("w1", "bare"))
	f.image("busy", inst("w1"), refTo("w1", "busy"))
	f.containers = append(f.containers, fakeContainer{id: "c", image: "sha256:busy"})
	res, err := CleanInstance(context.Background(), f, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.has("bare") || !f.has("busy") || f.lookup(refTo("w1", "busy")) == "" {
		t.Errorf("removed %v, kept %v; images %v", res.Removed, res.Kept, f.images)
	}
}

// Use builds a missing image, references an existing one without building,
// and builds again an image that vanished (#2597); with no instance it
// only makes sure the image is there.
func TestUse(t *testing.T) {
	f := newFake()
	ctx := context.Background()
	const ref = "cloudburrow-onprem:abc"
	builds := 0
	build := func() error {
		builds++
		f.image(fmt.Sprintf("built%d", builds), inst("w1"), ref)
		return nil
	}
	if err := Use(ctx, DockerOf(f), "w1", ref, build); err != nil || builds != 1 {
		t.Fatalf("Use of a missing image = %v after %d builds", err, builds)
	}
	if f.lookup(refTo("w1", "built1")) != "sha256:built1" {
		t.Fatalf("Use did not reference the built image: %v", f.images["sha256:built1"].tags)
	}
	if err := Use(ctx, DockerOf(f), "w2", ref, build); err != nil || builds != 1 {
		t.Fatalf("Use of an existing image = %v after %d builds", err, builds)
	}
	if f.lookup(refTo("w2", "built1")) != "sha256:built1" {
		t.Fatal("Use did not reference the existing image")
	}
	delete(f.images, "sha256:built1") // gc, or a CLI before #2597
	if err := Use(ctx, DockerOf(f), "w2", ref, build); err != nil || builds != 2 || f.lookup(ref) != "sha256:built2" {
		t.Fatalf("Use of a vanished image = %v after %d builds", err, builds)
	}
	if err := Use(ctx, DockerOf(f), "", ref, build); err != nil || builds != 2 {
		t.Fatalf("Use with no instance = %v after %d builds", err, builds)
	}
	if n := len(f.images["sha256:built2"].tags); n != 2 {
		t.Errorf("tags %v", f.images["sha256:built2"].tags)
	}
	failed := errors.New("build failed")
	if err := Use(ctx, DockerOf(f), "w1", "cloudburrow-onprem:none", func() error { return failed }); !errors.Is(err, failed) {
		t.Errorf("Use of a failed build = %v", err)
	}
	if err := Reference(ctx, DockerOf(f), "w1", "cloudburrow-onprem:none"); !errors.Is(err, ErrNoImage) {
		t.Errorf("Reference of a missing image = %v", err)
	}
}

// gc never lists an image an existing instance references, whoever built
// it; a reference of an instance that is gone protects nothing.
func TestCollectKeepsReferencedImages(t *testing.T) {
	f := newFake()
	f.image("shared", inst("gone"), "cloudburrow-onprem:aaaa", refTo("w1", "shared"))
	f.image("stale", inst("gone"), "cloudburrow-onprem:bbbb", refTo("gone2", "stale"))
	f.image("unlabelled", nil, "dev.local/cloudburrow-storage:cccc", refTo("w1", "unlabelled"))
	f.node("cloudburrow-w1", false)
	imgs, err := Collect(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	if len(imgs) != 1 || imgs[0].ID != "sha256:stale" {
		t.Errorf("Collect = %v", imgs)
	}
}

// An image another running instance built stays whatever this instance
// referenced: that instance may use it without a reference of its own (a
// CLI before #2597). Only this instance's reference goes.
func TestCleanInstanceKeepsRunningBuildersImage(t *testing.T) {
	f := newFake()
	f.image("demo", inst("demo"), "cloudburrow-onprem:aaaa")
	if err := Reference(context.Background(), DockerOf(f), "w1", "cloudburrow-onprem:aaaa"); err != nil {
		t.Fatal(err)
	}
	f.node("cloudburrow-w1", false)
	f.node("cloudburrow-demo", true)
	res, err := CleanInstance(context.Background(), f, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.has("demo") || len(res.Removed) != 0 || f.lookup(refTo("w1", "demo")) != "" || f.lookup("cloudburrow-onprem:aaaa") == "" {
		t.Errorf("removed %v, kept %v; images %v", res.Removed, res.Kept, f.images)
	}
}
