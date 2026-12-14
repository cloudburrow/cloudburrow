package prefetch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// idDocker is a Docker whose images have IDs: a load of an archive adds
// its reference to the ID the archive holds, the image already there
// with that ID or a new one.
type idDocker struct {
	mu     sync.Mutex
	tags   map[string]string // reference -> ID
	ids    map[string]bool
	holds  map[string]string // archive path -> the ID it loads as
	loaded []string
}

func (d *idDocker) Run(_ context.Context, name string, args ...string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j := strings.Join(args, " ")
	switch {
	case j == "image ls -a -q --no-trunc":
		var out []string
		for id := range d.ids {
			out = append(out, id)
		}
		sort.Strings(out)
		return strings.Join(out, "\n"), nil
	case strings.HasPrefix(j, "image inspect --format {{.Id}}\t{{json .RepoTags}} "):
		id, ok := d.tags[args[len(args)-1]]
		if !ok {
			return "", errors.New("No such image")
		}
		var tags []string
		for t, i := range d.tags {
			if i == id {
				tags = append(tags, t)
			}
		}
		sort.Strings(tags)
		b, _ := json.Marshal(tags)
		return id + "\t" + string(b), nil
	case strings.HasPrefix(j, "image inspect "):
		if _, ok := d.tags[args[len(args)-1]]; !ok {
			return "", errors.New("No such image")
		}
		return "{}", nil
	case strings.HasPrefix(j, "load "):
		id := d.holds[args[len(args)-1]]
		d.ids[id] = true
		d.loaded = append(d.loaded, id)
		return "", nil
	}
	return "", nil
}

func (d *idDocker) RunStdout(context.Context, io.Writer, string, ...string) error { return nil }

// TestUpRecordsWhatItLoadsFromTheCache2913: each image up loads into
// Docker from the offline cache is recorded by ID, with whether Docker
// held that ID before the load, before and after the load; an image
// Docker already has under the cached reference is not loaded, so not
// recorded.
func TestUpRecordsWhatItLoadsFromTheCache2913(t *testing.T) {
	c := Cache{Dir: t.TempDir()}
	arts := []Artifact{
		{Kind: HostImage, What: "new", Ref: "docker.io/apache/spark@sha256:new"},
		{Kind: HostImage, What: "same ID as one there", Ref: "docker.io/apache/spark@sha256:same"},
		{Kind: HostImage, What: "there by its reference", Ref: "docker.io/apache/hive@sha256:there"},
	}
	d := &idDocker{tags: map[string]string{"apache/spark:3.5.6": "sha256:same", "docker.io/apache/hive@sha256:there": "sha256:hive"},
		ids: map[string]bool{"sha256:same": true, "sha256:hive": true}, holds: map[string]string{}}
	for _, a := range arts {
		write(t, c.Path(a), []byte("archive"))
	}
	d.holds[c.Path(arts[0])] = "sha256:new"
	d.holds[c.Path(arts[1])] = "sha256:same"
	// A load adds the archive's reference as Docker does.
	r := &tagOnLoad{idDocker: d, refs: map[string]string{c.Path(arts[0]): arts[0].Ref, c.Path(arts[1]): arts[1].Ref}}
	rec := dockergc.LoadsIn(filepath.Join(t.TempDir(), "w1"))
	l := &Loader{Cache: c, Runner: r, Record: rec}
	if err := l.LoadHost(context.Background(), arts); err != nil {
		t.Fatal(err)
	}
	got, err := rec.Read()
	if err != nil {
		t.Fatal(err)
	}
	byRef := map[string]dockergc.Loaded{}
	for _, e := range got {
		byRef[e.Ref] = e
	}
	if e := byRef[arts[0].Ref]; e.ID != "sha256:new" || e.Existed || len(e.Before) > 0 || len(e.Tags) != 1 {
		t.Errorf("new image recorded as %+v, want ID sha256:new, not existing, its tag", e)
	}
	if e := byRef[arts[1].Ref]; e.ID != "sha256:same" || !e.Existed {
		t.Errorf("image whose ID was there recorded as %+v, want existing", e)
	}
	if _, ok := byRef[arts[2].Ref]; ok || len(got) != 2 {
		t.Errorf("record %+v: want the two loads only, not the image Docker had", got)
	}
}

type tagOnLoad struct {
	*idDocker
	refs map[string]string
}

func (t *tagOnLoad) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := t.idDocker.Run(ctx, name, args...)
	if len(args) > 0 && args[0] == "load" {
		t.mu.Lock()
		p := args[len(args)-1]
		t.tags[t.refs[p]] = t.holds[p]
		t.mu.Unlock()
	}
	return out, err
}
