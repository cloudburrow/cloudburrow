package dockergc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

const sparkBase = "docker.io/apache/spark@sha256:aaaa"

func rec(id, desc string, parents ...string) CacheRecord {
	return CacheRecord{ID: id, Description: desc, Parents: parents, Type: "regular", Reclaimable: true}
}

func recs(rs ...CacheRecord) map[string]CacheRecord {
	m := map[string]CacheRecord{}
	for _, r := range rs {
		m[r.ID] = r
	}
	return m
}

// buildCacheFixture: before prefetch, another project's build and an
// earlier build of CloudBurrow's from the Spark image; during it, the
// Dataproc builds' chain, a Ranger cache mount, and another project's
// build that ran at the same time.
func buildCacheFixture() (before, after map[string]CacheRecord) {
	before = recs(
		rec("theirs-base", "pulled from docker.io/library/python:3.12-slim@sha256:pppp"),
		rec("theirs-run", "mount / from exec /bin/sh -c pip install flask", "theirs-base"),
		rec("spark-old", "pulled from "+sparkBase),
		rec("node-old", "mount / from exec /bin/sh -c tar -C /opt -xzf python.tar.gz", "spark-old"),
	)
	after = recs(
		before["theirs-base"], before["theirs-run"], before["spark-old"], before["node-old"],
		// Ours: on the Spark image's record from before, and on the
		// node image a build of ours made.
		rec("node-run", "mount / from exec /bin/sh -c ln -sf python3", "spark-old"),
		rec("node-copy", "[2/4] COPY python.tar.gz /tmp/", "node-run"),
		rec("jup-base", "pulled from cloudburrow.local/dataproc-node:abc"),
		rec("jup-pip", "mount / from exec /bin/sh -c pip install -r requirements.txt", "jup-base"),
		rec("jup-last", "[5/5] WORKDIR /home/spark", "jup-pip"),
		rec("ranger-base", "pulled from docker.io/library/maven:3.9.11-eclipse-temurin-8@sha256:mmmm"),
		CacheRecord{ID: "m2", Type: "exec.cachemount", Reclaimable: true,
			Description: `cached mount /root/.m2 from exec /bin/sh -c mvn package with id "cloudburrow-ranger-2.8.0-m2"`},
		// Theirs, at the same time: another base, another cache mount.
		rec("theirs-new", "mount / from exec /bin/sh -c npm ci", "theirs-base"),
		CacheRecord{ID: "theirs-m2", Type: "exec.cachemount", Reclaimable: true,
			Description: `cached mount /root/.m2 from exec /bin/sh -c mvn verify with id "m2"`},
		rec("theirs-alone", "local source for context"),
	)
	// A build of ours still running uses this one.
	busy := rec("jup-busy", "mount / from exec /bin/sh -c jupyter lab build", "jup-last")
	busy.Reclaimable = false
	after["jup-busy"] = busy
	return before, after
}

// TestPrefetchPrunesOnlyItsOwnBuildCache2913: the records prefetch's
// Dataproc builds made (new since it started, from their base images or
// in their cache mounts) are pruned, children first; every record from
// before, every other project's, and one a build is using stay.
func TestPrefetchPrunesOnlyItsOwnBuildCache2913(t *testing.T) {
	before, after := buildCacheFixture()
	bases := []string{sparkBase, "cloudburrow.local/dataproc-node:abc", "maven:3.9.11-eclipse-temurin-8@sha256:mmmm"}
	got := OwnBuildCache(before, after, bases, []string{"cloudburrow-ranger-2.8.0-m2", "cloudburrow-ranger-apt-lists"})
	want := []string{"jup-last", "jup-pip", "node-copy", "jup-base", "m2", "node-run", "ranger-base"}
	if s1, s2 := slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want)); !slices.Equal(s1, s2) {
		t.Fatalf("OwnBuildCache = %v, want %v", got, want)
	}
	pos := map[string]int{}
	for i, id := range got {
		pos[id] = i
	}
	for _, id := range got {
		for _, p := range after[id].Parents {
			if j, ok := pos[p]; ok && j < pos[id] {
				t.Errorf("%s is pruned before its child %s", p, id)
			}
		}
	}
}

// buildCacheDocker answers docker buildx du and records each prune.
type buildCacheDocker struct {
	recs   map[string]CacheRecord
	calls  [][]string
	refuse string
}

func (d *buildCacheDocker) Run(_ context.Context, name string, args ...string) (string, error) {
	d.calls = append(d.calls, append([]string{name}, args...))
	switch {
	case slices.Equal(args, []string{"buildx", "du", "--format", "json"}):
		var out []string
		for _, id := range slices.Sorted(func(yield func(string) bool) {
			for id := range d.recs {
				if !yield(id) {
					return
				}
			}
		}) {
			b, _ := json.Marshal(d.recs[id])
			out = append(out, string(b))
		}
		return strings.Join(out, "\n"), nil
	case len(args) > 1 && args[0] == "buildx" && args[1] == "prune":
		id := strings.TrimPrefix(args[len(args)-1], "id=")
		if id == d.refuse {
			return "in use", errors.New("exit status 1")
		}
		delete(d.recs, id)
		return "", nil
	}
	return "", errors.New("unexpected docker " + strings.Join(args, " "))
}

// TestPrefetchBuildCachePruneCommand2913: each record goes by one
// `docker buildx prune --all --force --filter id=<ID>`, never a prune
// without its ID filter, and a refusal does not stop the rest.
func TestPrefetchBuildCachePruneCommand2913(t *testing.T) {
	if got := strings.Join(PruneBuildCacheArgs("abc123"), " "); got != "buildx prune --all --force --filter id=abc123" {
		t.Errorf("PruneBuildCacheArgs = %q", got)
	}
	before, after := buildCacheFixture()
	d := &buildCacheDocker{recs: after, refuse: "node-copy"}
	n, errs := CleanBuildCache(context.Background(), d, before, []string{sparkBase, "cloudburrow.local/dataproc-node:abc",
		"maven:3.9.11-eclipse-temurin-8@sha256:mmmm"}, []string{"cloudburrow-ranger-2.8.0-m2"})
	if n != 6 || len(errs) != 1 || !strings.Contains(errs[0].Error(), "node-copy") {
		t.Errorf("CleanBuildCache = %d, %v; want 6 pruned and node-copy's refusal", n, errs)
	}
	for _, c := range d.calls {
		if len(c) > 2 && c[1] == "buildx" && c[2] == "prune" {
			if len(c) != 7 || !strings.HasPrefix(c[6], "id=") || c[5] != "--filter" {
				t.Errorf("prune without one ID filter: %v", c)
			}
		}
	}
	for _, keep := range []string{"theirs-base", "theirs-run", "spark-old", "node-old", "theirs-new", "theirs-m2", "theirs-alone", "jup-busy", "node-copy"} {
		if _, ok := d.recs[keep]; !ok {
			t.Errorf("record %s was pruned", keep)
		}
	}
}

func TestCanonicalRef2913(t *testing.T) {
	for in, want := range map[string]string{
		"maven:3.9":                 "docker.io/library/maven:3.9",
		"apache/spark:3.5":          "docker.io/apache/spark:3.5",
		"docker.io/maven:3":         "docker.io/library/maven:3",
		"cloudburrow.local/x/y:1":   "cloudburrow.local/x/y:1",
		"localhost/x:1":             "localhost/x:1",
		"docker.io/library/maven:3": "docker.io/library/maven:3",
	} {
		if got := canonicalRef(in); got != want {
			t.Errorf("canonicalRef(%q) = %q, want %q", in, got, want)
		}
	}
}
