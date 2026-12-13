package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// imageDocker is the part of Docker the routers' image needs: images by ID
// and tag, builds, tags, and removals.
type imageDocker struct {
	tags   map[string]string // tag -> ID
	builds []string
	n      int
}

func (d *imageDocker) run(_ context.Context, args ...string) (string, error) {
	switch {
	case len(args) == 5 && args[0] == "image" && args[1] == "inspect":
		ref := args[4]
		if strings.HasPrefix(ref, "sha256:") {
			for _, id := range d.tags {
				if id == ref {
					return id, nil
				}
			}
		} else if id, ok := d.tags[ref]; ok {
			return id, nil
		}
		return "", errors.New("Error: No such image: " + ref)
	case args[0] == "build":
		d.n++
		d.builds = append(d.builds, strings.Join(args, " "))
		d.tags[args[len(args)-2]] = fmt.Sprintf("sha256:%064d", d.n)
		return "", nil
	case args[0] == "tag" && len(args) == 3:
		d.tags[args[2]] = args[1]
		return "", nil
	}
	return "", fmt.Errorf("unexpected docker %v", args)
}

// TestOnPremImageReferencedPerInstance (#2597): the routers' image is one
// for every instance on the machine; each instance that uses it
// references it, the second reusing what the first built, and an image
// gone from Docker is built again rather than failing the site.
func TestOnPremImageReferencedPerInstance(t *testing.T) {
	d := &imageDocker{tags: map[string]string{}}
	ctx := context.Background()
	ref, err := onPremImage(ctx, d.run, "w1", "cloudburrow-vm-debian-12:1ab64d203ce3", "cloudburrow-gobgp:v3.37.0")
	if err != nil || !strings.HasPrefix(ref, "cloudburrow-onprem:") || len(d.builds) != 1 {
		t.Fatalf("onPremImage = %s, %v; builds %v", ref, err, d.builds)
	}
	if !strings.Contains(d.builds[0], "--label cloudburrow.dev/owned=true --label io.cloudburrow.instance=w1 -t "+ref) {
		t.Errorf("build %s", d.builds[0])
	}
	id := d.tags[ref]
	again, err := onPremImage(ctx, d.run, "w2", "cloudburrow-vm-debian-12:1ab64d203ce3", "cloudburrow-gobgp:v3.37.0")
	if err != nil || again != ref || len(d.builds) != 1 {
		t.Fatalf("a second instance's onPremImage = %s, %v; builds %v", again, err, d.builds)
	}
	for _, inst := range []string{"w1", "w2"} {
		if d.tags[dockergc.RefTag(inst, id)] != id {
			t.Errorf("%s does not reference the image: %v", inst, d.tags)
		}
	}
	// Gone (gc, or another instance's stop before #2597): built again.
	d.tags = map[string]string{}
	if again, err := onPremImage(ctx, d.run, "w2", "cloudburrow-vm-debian-12:1ab64d203ce3", "cloudburrow-gobgp:v3.37.0"); err != nil || again != ref || len(d.builds) != 2 {
		t.Fatalf("onPremImage of a vanished image = %s, %v; builds %v", again, err, d.builds)
	}
	if d.tags[dockergc.RefTag("w2", d.tags[ref])] == "" {
		t.Error("the rebuilt image is not referenced")
	}
}

// TestOnPremEnsureImageChecksCachedImage (#2597): a running instance does
// not trust the name it cached: with the image gone it goes to build it
// again (here failing on the VMs this test does not serve) rather than
// answering a name Docker then cannot find.
func TestOnPremEnsureImageChecksCachedImage(t *testing.T) {
	d := &imageDocker{tags: map[string]string{"cloudburrow-onprem:abc": "sha256:1"}}
	old := onPremDocker
	t.Cleanup(func() { onPremDocker = old })
	onPremDocker = d.run
	m := &onPremSites{svc: &computeService{cfg: config.Config{Name: "w1"}}, image: "cloudburrow-onprem:abc"}
	if img, err := m.ensureImage(context.Background()); err != nil || img != "cloudburrow-onprem:abc" {
		t.Fatalf("ensureImage with the image there = %s, %v", img, err)
	}
	delete(d.tags, "cloudburrow-onprem:abc")
	if img, err := m.ensureImage(context.Background()); err == nil || img != "" {
		t.Fatalf("ensureImage with the image gone = %s, %v; want it built again", img, err)
	}
}
