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
	got := OwnBuildCache(before, after, bases, []string{"cloudburrow-ranger-2.8.0-m2", "cloudburrow-ranger-apt-lists"}, nil)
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
		"maven:3.9.11-eclipse-temurin-8@sha256:mmmm"}, []string{"cloudburrow-ranger-2.8.0-m2"}, nil)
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

// TestPrefetchPrunesUnnamedBaseLayersAndItsSteps2913: a build from an
// image Docker's image store already holds gets no "pulled from" record:
// BuildKit records the image's layers unnamed. The builds' records are
// then told by their Dockerfile steps (a COPY with its ${ARG}s expanded,
// a RUN as written with its continuations joined), with what descends
// from them and the new layers below them; but not a layer another
// build also stands on, nor that build. An ADD's download is theirs; a
// cache mount BuildKit names with a leading "/" is too.
func TestPrefetchPrunesUnnamedBaseLayersAndItsSteps2913(t *testing.T) {
	before := recs(rec("old-layer", ""), rec("old-step", "[2/2] COPY x /opt/cloudburrow/", "old-layer"))
	after := recs(before["old-layer"], before["old-step"],
		rec("l1", ""), rec("l2", "", "l1"), rec("l3", "", "l2"),
		rec("copy", "[2/4] COPY requirements-3.5.txt fetch.sh /opt/cloudburrow/", "l3"),
		rec("run", "mount / from exec /bin/sh -c set -e;     bash /opt/cloudburrow/fetch.sh /opt/cloudburrow/almond-${SCALA}.lock /opt/almond/lib", "copy"),
		rec("child", "[4/4] WORKDIR /tmp", "run"),
		// Another image's layers on l2, then another build's step on it.
		rec("m1", "", "l2"), rec("m2", "[ 2/3] COPY python.tar.gz /tmp/cb-python.tar.gz", "m1"),
		rec("t1", "", "old-layer"), rec("theirs", "mount / from exec /bin/sh -c npm ci", "t1"),
		rec("x1", ""), rec("x2", "", "x1"), rec("xs", "[2/2] COPY app.py /app/", "x2"),
		rec("x3", "", "x2"),
		rec("url", "http url https://archive.apache.org/dist/ranger/2.8.0/apache-ranger-2.8.0.tar.gz"),
		rec("other-url", "http url https://example.com/x.tar.gz"),
		rec("ctx", "copy /context /"),
		CacheRecord{ID: "apt", Type: "exec.cachemount", Reclaimable: true,
			Description: `cached mount /var/cache/apt from exec /bin/sh -c sh /cloudburrow/apt-install python3 with id "/cloudburrow-ranger-apt-cache"`},
		CacheRecord{ID: "theirs-apt", Type: "exec.cachemount", Reclaimable: true,
			Description: `cached mount /var/cache/apt from exec /bin/sh -c apt-get install x with id "/var/cache/apt"`},
	)
	// The step of another build ours shares a layer with.
	after["x3"] = rec("x3", "", "l1")
	steps := []string{
		"COPY requirements-${PY}.txt fetch.sh /opt/cloudburrow/",
		"RUN set -e;     bash /opt/cloudburrow/fetch.sh /opt/cloudburrow/almond-${SCALA}.lock /opt/almond/lib",
		"COPY python.tar.gz /tmp/cb-python.tar.gz",
		"ADD --checksum=sha256:0690 https://archive.apache.org/dist/ranger/2.8.0/apache-ranger-2.8.0.tar.gz /src/apache-ranger-2.8.0.tar.gz",
		"RUN --mount=type=cache,id=cloudburrow-ranger-apt-cache,target=/var/cache/apt sh /cloudburrow/apt-install python3",
	}
	got := OwnBuildCache(before, after, nil, []string{"cloudburrow-ranger-apt-cache"}, steps)
	// l1 stays: x3, another build's, stands on it.
	want := []string{"l2", "l3", "copy", "run", "child", "m1", "m2", "url", "apt"}
	if s1, s2 := slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want)); !slices.Equal(s1, s2) {
		t.Fatalf("OwnBuildCache = %v, want %v", s1, s2)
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
