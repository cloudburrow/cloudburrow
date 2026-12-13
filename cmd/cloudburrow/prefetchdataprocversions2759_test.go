package main

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
)

// --dataproc-versions reads the served runtime and image versions, or all
// (#2759).
func TestParseDataprocVersions2759(t *testing.T) {
	if m, err := parseDataprocVersions("", false); m != nil || err != nil {
		t.Errorf("unset: %v %v", m, err)
	}
	if m, err := parseDataprocVersions("all", true); m != nil || err != nil {
		t.Errorf("all: %v %v", m, err)
	}
	m, err := parseDataprocVersions(" 2.2 ,3.0", true)
	if err != nil || len(m) != 2 || !m["2.2"] || !m["3.0"] {
		t.Errorf("2.2,3.0: %v %v", m, err)
	}
	for _, bad := range []string{"", "9.9", "2.2,nope"} {
		if _, err := parseDataprocVersions(bad, true); err == nil {
			t.Errorf("parseDataprocVersions(%q) accepted", bad)
		}
	}
	for _, v := range []string{"1.2", "2.1", "2.2", "2.3", "3.0", "4.0"} {
		if !slices.Contains(dataprocVersions(), v) {
			t.Errorf("dataprocVersions() lacks %s", v)
		}
	}
}

// A dataproc group narrowed to some versions keeps their Spark images,
// built images and the optional components', and leaves out the other
// versions' (#2759): the whole group needs about 70 GB while it is
// stored, more than a shared machine has free.
func TestDataprocGroupKeepsOnlyTheVersionsAsked2759(t *testing.T) {
	p := planFor2696(t, "arm64", "dataproc")
	whole := slices.Clone(p.OnDemandHost[onDemandDataproc])
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "plan-2759",
		"--services", "dataproc"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if !keepDataprocGroup(&p, cfg, nil) || !slices.Equal(p.OnDemandHost[onDemandDataproc], whole) {
		t.Fatal("nil versions changed the group")
	}
	if !keepDataprocGroup(&p, cfg, map[string]bool{"2.2": true}) {
		t.Fatal("the plan has no dataproc group")
	}
	got := p.OnDemandHost[onDemandDataproc]
	node22 := sparkproc.NodeTag(spark35Runtime.rImage, nodePython311.files["arm64"])
	for _, ref := range []string{spark35Runtime.image, spark35Runtime.rImage, node22, sparkproc.JupyterTag(node22),
		sparkproc.RangerTag(), dataprocTrinoImage, dataprocHiveImage, dataprocDocker28Image} {
		if !slices.Contains(got, ref) {
			t.Errorf("2.2's group lacks %s", ref)
		}
	}
	node21 := sparkproc.NodeTag(spark33Cluster.rImage, nodePython310.files["arm64"])
	for _, ref := range []string{spark33Cluster.rImage, node21, sparkproc.JupyterTag(node21),
		spark40Runtime.image, spark41Cluster.rImage, spark42Runtime.image} {
		if !slices.Contains(whole, ref) {
			t.Errorf("the whole group lacks %s", ref)
		}
		if slices.Contains(got, ref) {
			t.Errorf("2.2's group has %s, another version's", ref)
		}
	}
	if len(got) >= len(whole) {
		t.Errorf("2.2's group has %d images, the whole %d", len(got), len(whole))
	}
	// The builder builds only the kept versions' images.
	b := newOnDemandBuilder(cfg, "arm64", map[string]bool{"2.2": true}, io.Discard)
	if !b.dataproc[node22] || b.dataproc[node21] {
		t.Errorf("builder's dataproc images %v: want 2.2's node image only", b.dataproc)
	}
	d := dataprocDocker(cfg, map[string]bool{"3.0": true})
	if _, ok := d.Clusters["3.0"]; !ok || len(d.Clusters) != 1 || len(d.Runtimes) != 1 {
		t.Errorf("3.0's engine: clusters %d, runtimes %d", len(d.Clusters), len(d.Runtimes))
	}
	other := planFor2696(t, "arm64", "storage")
	if keepDataprocGroup(&other, cfg, map[string]bool{"2.2": true}) {
		t.Error("a plan without dataproc reported the group")
	}
}

// Zeppelin 0.10.1's image is published for linux/amd64 alone: prefetch on
// an arm64 machine refused its archive ("is for linux/amd64, not
// linux/arm64; not caching it") until the plan named its platform, and an
// offline 2.2 cluster with ZEPPELIN then had no image (#2759).
func TestDataprocZeppelinIsKeptAsAMD64_2759(t *testing.T) {
	p := planFor2696(t, "arm64", "dataproc")
	c := prefetch.Cache{Dir: "/c", Arch: "arm64"}
	found := false
	for _, a := range prefetch.OnDemandArtifacts(p) {
		switch a.Ref {
		case dataprocZeppelinImage:
			found = true
			if a.Platform != sparkproc.ZeppelinPlatform || !strings.Contains(c.Path(a), "/images/linux-amd64/") {
				t.Errorf("Zeppelin 0.10.1: platform %q, kept at %s; want linux/amd64's", a.Platform, c.Path(a))
			}
		case dataprocZeppelin30Image, dataprocTrinoImage:
			if a.Platform != "" {
				t.Errorf("%s: platform %q; want the host's", a.Ref, a.Platform)
			}
		}
	}
	if !found {
		t.Error("the dataproc group lacks Zeppelin 0.10.1")
	}
	if sparkproc.ZeppelinPlatform != "linux/amd64" {
		t.Errorf("ZeppelinPlatform %q", sparkproc.ZeppelinPlatform)
	}
}

// The images Dataproc's built images start from wait for the builds
// before prefetch removes them from Docker (#2759): the Spark images of
// the versions kept, and no component's.
func TestDataprocBaseImagesWaitForTheBuilds2759(t *testing.T) {
	all := dataprocBaseImages(nil)
	for _, ref := range []string{spark35Runtime.image, spark35Runtime.rImage, spark33Cluster.rImage, spark42Runtime.image} {
		if !all[ref] {
			t.Errorf("dataprocBaseImages(nil) lacks %s", ref)
		}
	}
	if all[dataprocZeppelinImage] || all[dataprocTrinoImage] {
		t.Error("a component's image waits for the builds")
	}
	kept := dataprocBaseImages(map[string]bool{"2.2": true})
	if !kept[spark35Runtime.rImage] || kept[spark33Cluster.rImage] {
		t.Errorf("2.2's base images %v", kept)
	}
}
