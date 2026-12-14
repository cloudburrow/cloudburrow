package dockergc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// LoadedFile is the file, in an instance's directory, recording the
// images `up` loaded into the host's Docker from the offline cache
// (#2913). Such an image is the cached archive's, not built for the
// instance, so it carries no instance label: stop and delete find it
// here, by ID, and remove exactly the ones Docker did not hold before
// the load.
const LoadedFile = "loaded-images.json"

// Loaded is one image `up` loaded from the offline cache.
type Loaded struct {
	// Ref is the reference the cache stored it by.
	Ref string `json:"ref"`
	// ID is its image ID once loaded; empty while the load runs (an up
	// that died then left it so).
	ID string `json:"id,omitempty"`
	// Tags are its tags right after the load; a tag found on it later
	// that is not one of these was added since, and keeps it.
	Tags []string `json:"tags,omitempty"`
	// Existed is whether Docker held its ID before the load (under
	// another name, or untagged): such an image is never removed.
	Existed bool `json:"existed,omitempty"`
	// Before are the image IDs Docker held when the load started, kept
	// only while it runs (ID empty), so a later stop or delete still
	// tells an image the load made from one that was there.
	Before []string `json:"before,omitempty"`
}

// Loads records an instance's loads from the offline cache in its
// LoadedFile. Safe for loads side by side.
type Loads struct {
	// Path is the instance's LoadedFile.
	Path string
	mu   sync.Mutex
}

// LoadsIn is the record of the loads into Docker for the instance whose
// directory is dir.
func LoadsIn(dir string) *Loads { return &Loads{Path: filepath.Join(dir, LoadedFile)} }

// ImageIDs is every image ID Docker holds.
func ImageIDs(ctx context.Context, r Runner) (map[string]bool, error) {
	out, err := r.Run(ctx, "docker", "image", "ls", "-a", "-q", "--no-trunc")
	if err != nil {
		return nil, fmt.Errorf("docker image ls: %w", err)
	}
	ids := map[string]bool{}
	for _, id := range lines(out) {
		ids[id] = true
	}
	return ids, nil
}

// Begin records, before ref is loaded, that it is being loaded and the
// image IDs Docker holds now. Written first so an up that dies mid-load
// leaves what a later delete needs.
func (l *Loads) Begin(ref string, before map[string]bool) error {
	ids := make([]string, 0, len(before))
	for id := range before {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return l.update(func(all []Loaded) []Loaded {
		all = slices.DeleteFunc(all, func(e Loaded) bool { return e.Ref == ref && e.ID == "" })
		return append(all, Loaded{Ref: ref, Before: ids})
	})
}

// Done records that ref's load made Docker hold id, with tags: an
// image whose ID was in before Begin's listing existed already.
func (l *Loads) Done(ref, id string, tags []string) error {
	return l.update(func(all []Loaded) []Loaded {
		existed := false
		for i, e := range all {
			if e.Ref == ref && e.ID == "" {
				existed = slices.Contains(e.Before, id)
				all = slices.Delete(all, i, i+1)
				break
			}
		}
		for _, e := range all {
			if e.ID == id && !e.Existed && !existed {
				return all // recorded already, under another of its names
			}
		}
		return append(all, Loaded{Ref: ref, ID: id, Tags: tags, Existed: existed})
	})
}

// Read is what the record holds; none when there is no file.
func (l *Loads) Read() ([]Loaded, error) {
	b, err := os.ReadFile(l.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Loaded
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("%s: %w", l.Path, err)
	}
	return all, nil
}

func (l *Loads) update(f func([]Loaded) []Loaded) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	all, err := l.Read()
	if err != nil {
		return err
	}
	return l.write(f(all))
}

// write replaces the record, atomically, or removes it when empty.
func (l *Loads) write(all []Loaded) error {
	if len(all) == 0 {
		if err := os.Remove(l.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.Path), LoadedFile+".*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), l.Path)
}

// RemoveLoaded removes, by ID, the images the instance's up loaded from
// the offline cache (Loads) that Docker did not hold before: never one
// that existed before its load, nor one a container uses, another
// instance references (RefTag), another running instance's nodes hold,
// or that gained a tag since the load. Nothing is chosen by name: a tag
// is removed only as one of the recorded ID's own, and only when every
// tag it has now is one it was loaded with or the instance's reference.
// A load an up left unfinished (it died) is settled from the IDs it
// recorded before: its reference's image now is removed only when its ID
// was not among them. What is kept or fails stays recorded, for the next
// stop or delete; the rest leaves the record.
func RemoveLoaded(ctx context.Context, r Runner, instance string, loads *Loads) (Result, error) {
	var res Result
	all, err := loads.Read()
	if err != nil || len(all) == 0 {
		return res, err
	}
	var keep, todo []Loaded
	for _, e := range all {
		if e.ID == "" {
			// Unfinished: what its reference names now, if anything.
			out, err := r.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", e.Ref)
			id := strings.TrimSpace(out)
			if err != nil || !strings.HasPrefix(id, "sha256:") || slices.Contains(e.Before, id) {
				continue // nothing was loaded, or it was there before
			}
			e.ID, e.Before = id, nil
		}
		if e.Existed {
			continue // never removed: the record's job is done
		}
		todo = append(todo, e)
	}
	if len(todo) > 0 {
		containers, err := containerImages(ctx, r)
		if err != nil {
			return res, err
		}
		running, err := RunningClusters(ctx, r)
		if err != nil {
			return res, err
		}
		nodeImages := map[string]map[string]bool{}
		for c, nodes := range running {
			if c != ClusterName(instance) && !strings.HasPrefix(c, ClusterName(instance)+"-gke-") {
				nodeImages[c] = NodeImages(ctx, r, nodes)
			}
		}
		for _, e := range todo {
			now, err := inspectImages(ctx, r, []string{e.ID})
			if err != nil || len(now) != 1 {
				continue // gone already
			}
			img := now[0]
			reason := ""
			switch {
			case len(img.otherRefs(instance)) > 0:
				reason = "instance " + strings.Join(img.otherRefs(instance), ", ") + " uses it"
			case containers.uses(img):
				reason = "a container uses it"
			case otherInstanceHolder(img, instance, nodeImages) != "":
				reason = "cluster " + otherInstanceHolder(img, instance, nodeImages) + " uses it"
			default:
				if added := addedTags(img.Tags, e, instance); len(added) > 0 {
					reason = "tagged " + strings.Join(added, ", ") + " since it was loaded"
				}
			}
			if reason != "" {
				res.Kept = append(res.Kept, Kept{img, reason + " (loaded from the offline cache)"})
				keep = append(keep, e)
				continue
			}
			if err := RemoveImage(ctx, r, img); err != nil {
				res.Errors = append(res.Errors, err)
				keep = append(keep, e)
				continue
			}
			res.Removed = append(res.Removed, img)
		}
	}
	if err := loads.write(keep); err != nil {
		res.Errors = append(res.Errors, fmt.Errorf("the record of the images loaded from the offline cache: %w", err))
	}
	return res, nil
}

// addedTags are the tags of tags that the load did not give the image,
// less the instance's own reference. An unfinished load's tags were not
// recorded: what its reference names now is taken as the load's.
func addedTags(tags []string, e Loaded, instance string) []string {
	if e.Tags == nil {
		return nil
	}
	var out []string
	for _, t := range tags {
		if !slices.Contains(e.Tags, t) && t != RefTag(instance, e.ID) {
			out = append(out, t)
		}
	}
	return out
}
