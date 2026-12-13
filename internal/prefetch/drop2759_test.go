package prefetch

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// dropRunner is a Docker that holds images by ID: a pull or build gives a
// reference an ID (ids), possibly one it already holds.
type dropRunner struct {
	mu      sync.Mutex
	calls   []string
	held    map[string]bool   // image IDs Docker holds
	ids     map[string]string // reference -> the ID a pull or build gives it
	named   map[string]bool   // references Docker can find
	archive []byte
	loadAs  map[string]string // cache path -> reference a load gives
	// tags are each image ID's names (RepoTags); a build or a reference
	// adds one.
	tags map[string][]string
}

func (d *dropRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := name + " " + strings.Join(args, " ")
	d.calls = append(d.calls, c)
	ref := args[len(args)-1]
	switch {
	case strings.HasPrefix(c, "docker image ls --all --quiet --no-trunc"):
		var out []string
		for id := range d.held {
			out = append(out, id)
		}
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(c, "docker image ls --format {{.Repository}}:{{.Tag}} "):
		var out []string
		for _, ts := range d.tags {
			for _, t := range ts {
				if strings.HasPrefix(t, ref+":") {
					out = append(out, t)
				}
			}
		}
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(c, "docker image inspect --format {{range .RepoTags}}"):
		if !d.held[ref] {
			return "", errors.New("No such image")
		}
		var b strings.Builder
		for _, t := range d.tags[ref] {
			b.WriteString(t + "\n")
		}
		return b.String(), nil
	case strings.HasPrefix(c, "docker image inspect --format {{.Id}} sha256:"):
		if !d.held[ref] {
			return "", errors.New("No such image")
		}
		return ref + "\n", nil
	case strings.HasPrefix(c, "docker image inspect --format {{.Id}} "):
		if !d.named[ref] {
			return "", errors.New("No such image")
		}
		return d.ids[ref] + "\n", nil
	case strings.HasPrefix(c, "docker image inspect "):
		if !d.named[ref] {
			return "", errors.New("No such image")
		}
		return "{}", nil
	case strings.HasPrefix(c, "docker pull "):
		d.named[ref], d.held[d.ids[ref]] = true, true
		return "", nil
	case strings.HasPrefix(c, "docker image rm "):
		if !strings.HasPrefix(ref, "sha256:") {
			// Untagging one name: the image goes with its last.
			for id, ts := range d.tags {
				for i, t := range ts {
					if t == ref {
						d.tags[id] = append(ts[:i:i], ts[i+1:]...)
						if len(d.tags[id]) == 0 {
							delete(d.held, id)
						}
						return "", nil
					}
				}
			}
			return "", errors.New("No such image: " + ref)
		}
		if len(d.tags[ref]) > 1 {
			return "", errors.New("conflict: unable to delete (must be forced) - image is referenced in multiple repositories")
		}
		delete(d.held, ref)
		for r, id := range d.ids {
			if id == ref {
				delete(d.named, r)
			}
		}
		return "", nil
	case strings.HasPrefix(c, "docker load "):
		r := d.loadAs[ref]
		d.named[r], d.held[d.ids[r]] = true, true
		return "", nil
	}
	return "", nil
}

func (d *dropRunner) RunStdout(_ context.Context, w io.Writer, name string, args ...string) error {
	d.mu.Lock()
	d.calls = append(d.calls, name+" "+strings.Join(args, " "))
	d.mu.Unlock()
	_, err := w.Write(d.archive)
	return err
}

func (d *dropRunner) removed() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, c := range d.calls {
		if strings.HasPrefix(c, "docker image rm ") || strings.HasPrefix(c, "docker rmi ") {
			out = append(out, strings.TrimPrefix(strings.TrimPrefix(c, "docker image rm "), "docker rmi "))
		}
	}
	return out
}

const (
	refPulled = "example/pulled@sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	refHad    = "example/had@sha256:" + "2222222222222222222222222222222222222222222222222222222222222222"
	refDedup  = "example/dedup@sha256:" + "3333333333333333333333333333333333333333333333333333333333333333"
	refBuilt  = "cloudburrow/built:abc"
	refBase   = "example/base@sha256:" + "4444444444444444444444444444444444444444444444444444444444444444"
	idPulled  = "sha256:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111"
	idHad     = "sha256:bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"
	idBuilt   = "sha256:cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333"
	refNode   = "kindest/node:v1@sha256:node"
	idNode    = "sha256:eeee5555eeee5555eeee5555eeee5555eeee5555eeee5555eeee5555eeee5555"
	idBase    = "sha256:dddd4444dddd4444dddd4444dddd4444dddd4444dddd4444dddd4444dddd4444"
)

func dropPlanAndRunner(t *testing.T) (Plan, *dropRunner) {
	t.Helper()
	r := &dropRunner{
		held:    map[string]bool{idHad: true, idNode: true},
		named:   map[string]bool{refHad: true, refNode: true},
		archive: archive(t, true),
		// refDedup's pull comes to the image Docker already held as refHad.
		ids:    map[string]string{refPulled: idPulled, refHad: idHad, refDedup: idHad, refBuilt: idBuilt, refBase: idBase, refNode: idNode},
		loadAs: map[string]string{},
	}
	plan := Plan{NodeImage: refNode, OnDemandHost: map[string][]string{"g": {refBase, refBuilt, refDedup, refHad, refPulled}}}
	return plan, r
}

func dropPrefetcher(c Cache, r *dropRunner) *Prefetcher {
	return &Prefetcher{Cache: c, Runner: r, DropImages: true,
		BuildOnDemand: func(_ context.Context, ref string) (bool, error) {
			if ref != refBuilt {
				return false, nil
			}
			// The build starts from refBase, which it would pull again
			// were it gone.
			r.mu.Lock()
			defer r.mu.Unlock()
			if !r.named[refBase] {
				r.calls = append(r.calls, "docker pull "+refBase+" (by the build)")
				r.named[refBase], r.held[idBase] = true, true
			}
			r.named[refBuilt], r.held[idBuilt] = true, true
			return true, nil
		}}
}

// Prefetch removes from Docker, by ID, each image it pulled or built once
// its archive is cached, and nothing Docker held before it started: not an
// image it found there, nor one a pull came back to (#2759).
func TestPrefetchDropsOnlyWhatItPulled2759(t *testing.T) {
	plan, r := dropPlanAndRunner(t)
	c := Cache{Dir: t.TempDir()}
	p := dropPrefetcher(c, r)
	p.DropLast = map[string]bool{refBase: true}
	if _, err := p.Run(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for _, a := range c.Artifacts(plan) {
		if !c.Has(a) {
			t.Errorf("%s is not cached", a.Ref)
		}
	}
	got := r.removed()
	want := map[string]bool{idPulled: true, idBuilt: true, idBase: true}
	if len(got) != len(want) {
		t.Errorf("removed %v; want %v", got, want)
	}
	for _, id := range got {
		if !want[id] {
			t.Errorf("removed %s; want only %v", id, want)
		}
		if !strings.HasPrefix(id, "sha256:") {
			t.Errorf("removed %q by a name, not an ID", id)
		}
	}
	if !r.held[idHad] || !r.named[refHad] {
		t.Error("removed the image Docker held before the prefetch")
	}
	// The build's base waited for the build: it was pulled once.
	pulls := 0
	for _, c := range r.calls {
		if strings.HasPrefix(c, "docker pull ") && strings.Contains(c, refBase) {
			pulls++
		}
	}
	if pulls != 1 {
		t.Errorf("%s pulled %d times; want once: %v", refBase, pulls, r.calls)
	}
}

// --keep-images: nothing is removed.
func TestPrefetchKeepsImagesWhenAsked2759(t *testing.T) {
	plan, r := dropPlanAndRunner(t)
	p := dropPrefetcher(Cache{Dir: t.TempDir()}, r)
	p.DropImages = false
	if _, err := p.Run(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if got := r.removed(); len(got) != 0 {
		t.Errorf("removed %v with DropImages off", got)
	}
	for _, id := range []string{idPulled, idBuilt, idHad} {
		if !r.held[id] {
			t.Errorf("%s is gone", id)
		}
	}
}

// Without a list of what Docker held, nothing is removed: what this run
// added cannot be told from what was there.
func TestPrefetchKeepsImagesWhenDockerCannotList2759(t *testing.T) {
	plan, r := dropPlanAndRunner(t)
	p := dropPrefetcher(Cache{Dir: t.TempDir()}, r)
	p.Runner = &failingList{r}
	if _, err := p.Run(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if got := r.removed(); len(got) != 0 {
		t.Errorf("removed %v without a list of Docker's images", got)
	}
}

type failingList struct{ *dropRunner }

func (f *failingList) Run(ctx context.Context, name string, args ...string) (string, error) {
	if len(args) > 1 && args[0] == "image" && args[1] == "ls" {
		return "", errors.New("daemon busy")
	}
	return f.dropRunner.Run(ctx, name, args...)
}

// An image prefetch removed is loaded from the cache when a resource asks
// for it (up's on-demand load, LoadHostOptional), and never pulled.
func TestDroppedImageLoadsFromTheCache2759(t *testing.T) {
	plan, r := dropPlanAndRunner(t)
	c := Cache{Dir: t.TempDir()}
	if _, err := dropPrefetcher(c, r).Run(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if r.named[refPulled] {
		t.Fatal("the pulled image is still in Docker")
	}
	var a Artifact
	for _, x := range c.Artifacts(plan) {
		if x.Ref == refPulled {
			a = x
		}
	}
	r.loadAs[c.Path(a)] = refPulled
	r.calls = nil
	l := &Loader{Cache: c, Runner: r}
	if ok, err := l.LoadHostOptional(context.Background(), a); !ok || err != nil {
		t.Fatalf("LoadHostOptional = %v, %v", ok, err)
	}
	if !r.named[refPulled] {
		t.Error("the image is not back in Docker")
	}
	calls := strings.Join(r.calls, "\n")
	if !strings.Contains(calls, "docker load --quiet --input "+c.Path(a)) || strings.Contains(calls, "docker pull") {
		t.Errorf("want a load from the cache and no pull:\n%s", calls)
	}
}

// rmArgs are every docker image rm argument the run gave.
func (d *dropRunner) rmArgs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, c := range d.calls {
		if a, ok := strings.CutPrefix(c, "docker image rm "); ok {
			out = append(out, a)
		}
	}
	return out
}

// refRun runs a prefetch of refBuilt whose build tags it with names
// (beside its own tag, refBuilt), Docker holding beforeTags beforehand.
func refRun(t *testing.T, names []string, setup func(*dropRunner, *Prefetcher)) *dropRunner {
	t.Helper()
	r := &dropRunner{held: map[string]bool{idNode: true}, named: map[string]bool{refNode: true}, archive: archive(t, true),
		ids: map[string]string{refBuilt: idBuilt, refNode: idNode}, loadAs: map[string]string{}, tags: map[string][]string{}}
	p := &Prefetcher{Cache: Cache{Dir: t.TempDir()}, Runner: r, DropImages: true, RefInstance: "w1",
		BuildOnDemand: func(_ context.Context, ref string) (bool, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.named[refBuilt], r.held[idBuilt] = true, true
			r.tags[idBuilt] = append([]string{refBuilt}, names...)
			return true, nil
		}}
	if setup != nil {
		setup(r, p)
	}
	plan := Plan{NodeImage: refNode, OnDemandHost: map[string][]string{"g": {refBuilt}}}
	if _, err := p.Run(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for _, a := range r.rmArgs() {
		if !strings.HasPrefix(a, "sha256:") && a != dockergc.RefTag("w1", idBuilt) {
			t.Errorf("removed %q: neither an image ID nor this run's own reference tag", a)
		}
	}
	return r
}

// The reference tag this run's build made for its instance is removed,
// that exact tag, and then the image (#2759).
func TestPrefetchRemovesItsOwnNewReferenceTag2759(t *testing.T) {
	own := dockergc.RefTag("w1", idBuilt)
	r := refRun(t, []string{own}, nil)
	if r.held[idBuilt] {
		t.Errorf("the built image is still in Docker: rm %v", r.rmArgs())
	}
	if got := r.rmArgs(); len(got) == 0 || got[0] != own {
		t.Errorf("rm %v; want %s first", got, own)
	}
}

// Another instance's reference keeps the image, and nothing is untagged.
func TestPrefetchNeverUntagsAnotherInstancesReference2759(t *testing.T) {
	own, other := dockergc.RefTag("w1", idBuilt), dockergc.RefTag("w2", idBuilt)
	r := refRun(t, []string{own, other}, nil)
	if !r.held[idBuilt] || len(r.tags[idBuilt]) != 3 {
		t.Errorf("tags %v, held %v; want all three kept", r.tags[idBuilt], r.held[idBuilt])
	}
	for _, a := range r.rmArgs() {
		if !strings.HasPrefix(a, "sha256:") {
			t.Errorf("untagged %s", a)
		}
	}
}

// Any other name (a user's tag on the same image) keeps it, untagged
// nothing; a tag is never matched by a pattern.
func TestPrefetchNeverUntagsAnotherName2759(t *testing.T) {
	own := dockergc.RefTag("w1", idBuilt)
	for _, extra := range []string{"user/mine:latest", dockergc.RefRepository + "/w1x:" + strings.TrimPrefix(idBuilt, "sha256:"),
		dockergc.RefRepository + "/w1:other"} {
		r := refRun(t, []string{own, extra}, nil)
		if !r.held[idBuilt] || len(r.tags[idBuilt]) != 3 {
			t.Errorf("with %s: tags %v; want all kept", extra, r.tags[idBuilt])
		}
		for _, a := range r.rmArgs() {
			if !strings.HasPrefix(a, "sha256:") {
				t.Errorf("with %s: untagged %s", extra, a)
			}
		}
	}
}

// A reference tag there before the run is never removed, though the run
// added the image's other name.
func TestPrefetchNeverUntagsAReferenceFromBeforeTheRun2759(t *testing.T) {
	own := dockergc.RefTag("w1", idBuilt)
	r := &dropRunner{held: map[string]bool{idBuilt: true}, named: map[string]bool{refBuilt: true},
		ids: map[string]string{refBuilt: idBuilt}, tags: map[string][]string{idBuilt: {refBuilt, own}}}
	p := &Prefetcher{Runner: r, RefInstance: "w1", before: map[string]bool{}, beforeRefs: map[string]bool{own: true}}
	p.drop(context.Background(), refBuilt)
	if !r.held[idBuilt] || len(r.tags[idBuilt]) != 2 {
		t.Errorf("tags %v, held %v; want both kept", r.tags[idBuilt], r.held[idBuilt])
	}
	for _, a := range r.rmArgs() {
		if a == own {
			t.Errorf("untagged %s, which was there before the run", own)
		}
	}
	// What refTags read at the start is what drop keeps.
	r2 := &dropRunner{held: map[string]bool{idBuilt: true}, tags: map[string][]string{idBuilt: {own, "user/x:1"}}}
	p2 := &Prefetcher{Runner: r2, RefInstance: "w1"}
	got, err := p2.refTags(context.Background())
	if err != nil || !got[own] || got["user/x:1"] || len(got) != 1 {
		t.Errorf("refTags = %v, %v; want only %s", got, err, own)
	}
}
