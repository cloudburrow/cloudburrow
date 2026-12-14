package sparkproc

import (
	"bufio"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// TestPrefetchPrunesTheBuildCacheItLeftLive2913: testdata holds the 38
// build cache records that were new after a live `prefetch
// --dataproc-versions=2.2` on Docker 29 (arm64, 2026-12-14), each one
// that the first cleanup left. The Spark images were in Docker's image
// store when the node, kernel and Jupyter images were built from them, so
// BuildKit recorded their layers unnamed (no "pulled from" record), and
// it wrote the Ranger build's cache mount ids with a leading "/". The
// cleanup now finds them by the builds' own Dockerfile steps and the
// layers below those, the Ranger ADDs' downloads, and the mounts. It
// still leaves what nothing ties to these builds: the storage image's
// build (not Dataproc's) and the parentless context records.
func TestPrefetchPrunesTheBuildCacheItLeftLive2913(t *testing.T) {
	f, err := os.Open("testdata/buildcache2913-live.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	after := map[string]dockergc.CacheRecord{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var c dockergc.CacheRecord
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		after[c.ID] = c
	}
	if len(after) != 38 {
		t.Fatalf("%d records in testdata, want 38", len(after))
	}
	d := &Docker{Runtimes: map[string]Runtime{}, Clusters: map[string]Runtime{}}
	got := dockergc.OwnBuildCache(map[string]dockergc.CacheRecord{}, after, d.BuildBases(), BuildCacheMounts(), BuildSteps())
	want := []string{
		// The Spark images' unnamed layers.
		"xbtndv", "m49w46", "qmay57", "m6nhwz", "iys67u", "mwsgzn", "s8xph4", "svz692", "mwbeve", "j6jsgk", "u23fa0", "t0nyhr",
		// The kernel image's steps.
		"kbg8ca", "hiaccz", "cnly9w",
		// The node image's.
		"zx6znn", "rzmx8h",
		// The Jupyter image's.
		"nfjb98", "zkjsd0", "7aaw0o", "m35rz5",
		// The Ranger build's downloads and cache mounts.
		"mrqhz6", "t81q2u", "2dij4g", "t1nk2w", "qo3h9x",
	}
	short := make([]string, len(got))
	for i, id := range got {
		short[i] = id[:6]
	}
	if s1, s2 := slices.Sorted(slices.Values(short)), slices.Sorted(slices.Values(want)); !slices.Equal(s1, s2) {
		t.Errorf("pruned %v,\nwant %v", s1, s2)
	}
	for _, id := range got {
		if strings.HasPrefix(id, "2rxd2f") {
			t.Errorf("the storage image's build record %s is not Dataproc's", id)
		}
	}
	// Children first.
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

// TestBuildSteps2913: the steps are the four Dockerfiles' COPY, ADD and
// RUN instructions, each on one line.
func TestBuildSteps2913(t *testing.T) {
	steps := BuildSteps()
	for _, want := range []string{
		"COPY python.tar.gz /tmp/cb-python.tar.gz",
		"COPY requirements-${PY}.txt almond-${SCALA}.lock connect-${SPARK}.lock fetch.sh predef.sc pyspark-startup.py kernel.sh /opt/cloudburrow/",
		"COPY requirements.txt /opt/cloudburrow/",
		"COPY hive4.patch /src/hive4.patch",
	} {
		if !slices.Contains(steps, want) {
			t.Errorf("BuildSteps lacks %q", want)
		}
	}
	for _, s := range steps {
		if strings.Contains(s, "\n") || strings.HasPrefix(s, "#") {
			t.Errorf("step %q is not one instruction on one line", s)
		}
		if k := strings.ToUpper(strings.Fields(s)[0]); k != "COPY" && k != "ADD" && k != "RUN" {
			t.Errorf("step %q", s)
		}
	}
}
