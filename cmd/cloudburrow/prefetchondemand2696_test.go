package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/buildpacks"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
)

func planFor2696(t *testing.T, arch string, services ...string) prefetch.Plan {
	t.Helper()
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "plan-2696",
		"--services", strings.Join(services, ",")}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	return offlinePlan(context.Background(), cfg, fixedArchRunner(arch))
}

func groupNames(groups map[string][]string) []string {
	var out []string
	for g := range groups {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// The on-demand groups are the enabled services' (#2696): Cloud SQL's
// versions only with Cloud SQL (or AlloyDB, or Database Migration),
// Kubernetes Engine's previous version only with it, as Docker's node
// image and the nodes' kubeadm images.
func TestOnDemandGroupsFollowTheServices2696(t *testing.T) {
	p := planFor2696(t, "arm64", "storage")
	if got := groupNames(p.OnDemand); !reflect.DeepEqual(got, []string{onDemandGPU, onDemandModelGarden}) {
		t.Errorf("storage alone: on-demand node groups %v, want only Model Garden's and the GPU node's", got)
	}
	if len(p.OnDemandHost) != 0 {
		t.Errorf("storage alone: on-demand host groups %v, want none", p.OnDemandHost)
	}
	p = planFor2696(t, "arm64", "cloudsql", "cloudsql-mysql", "gke")
	for _, g := range []string{onDemandPostgres, onDemandMySQL, onDemandGKE} {
		if !reflect.DeepEqual(p.OnDemand[g], components.OnDemandNodeImages()[g]) {
			t.Errorf("group %s is %v, want OnDemandNodeImages' %v", g, p.OnDemand[g], components.OnDemandNodeImages()[g])
		}
	}
	if got := p.OnDemandHost[onDemandGKE]; !reflect.DeepEqual(got, []string{config.GKEPreviousNodeImage}) {
		t.Errorf("gke host group is %v, want the previous version's node image %s", got, config.GKEPreviousNodeImage)
	}
	if got := planFor2696(t, "arm64", "alloydb").OnDemand[onDemandPostgres]; len(got) == 0 {
		t.Error("alloydb: no postgres group, though AlloyDB's versions run Cloud SQL's PostgreSQL images")
	}
}

// Each node architecture gets the engine builds it runs: Text Embeddings
// Inference's CPU build is amd64's, and its CUDA builds amd64's only.
func TestOnDemandModelGardenIsPerArchitecture2696(t *testing.T) {
	arm := planFor2696(t, "arm64", "storage")
	amd := planFor2696(t, "amd64", "storage")
	has := func(refs []string, ref string) bool {
		for _, r := range refs {
			if r == ref {
				return true
			}
		}
		return false
	}
	if !has(arm.OnDemand[onDemandModelGarden], modelgarden.TEIArm64Image) || has(arm.OnDemand[onDemandModelGarden], modelgarden.TEIImage) {
		t.Errorf("arm64 modelgarden group %v: want TEI's arm64 build, not amd64's", arm.OnDemand[onDemandModelGarden])
	}
	if !has(amd.OnDemand[onDemandModelGarden], modelgarden.TEIImage) || has(amd.OnDemand[onDemandModelGarden], modelgarden.TEIArm64Image) {
		t.Errorf("amd64 modelgarden group %v: want TEI's amd64 build, not arm64's", amd.OnDemand[onDemandModelGarden])
	}
	for _, p := range []prefetch.Plan{arm, amd} {
		if !has(p.OnDemand[onDemandModelGarden], modelgarden.VLLMImage) || !has(p.OnDemand[onDemandGPU], cluster.DevicePluginImage) ||
			!has(p.OnDemand[onDemandGPU], modelgarden.VLLMCUDAImage) {
			t.Errorf("%s: vLLM's CPU build, the device plugin or vLLM's CUDA build is missing: %v", p.Arch, p.OnDemand)
		}
	}
	if len(amd.OnDemand[onDemandGPU]) != len(arm.OnDemand[onDemandGPU])+5 {
		t.Errorf("amd64's gpu group has %d images and arm64's %d: want TEI's five CUDA builds more on amd64",
			len(amd.OnDemand[onDemandGPU]), len(arm.OnDemand[onDemandGPU]))
	}
}

func TestParseOnDemand2696(t *testing.T) {
	for _, c := range []struct {
		v     string
		found bool
		want  []string
		err   bool
	}{
		{"", false, []string{"compute", "dataflow", "dataform", "gke", "mysql", "postgres"}, false},
		{"none", true, nil, false},
		{"", true, nil, false},
		{"all", true, onDemandNames(), false},
		{"default,modelgarden", true, []string{"compute", "dataflow", "dataform", "gke", "modelgarden", "mysql", "postgres"}, false},
		{"postgres", true, []string{"postgres"}, false},
		{" gpu , gke ", true, []string{"gke", "gpu"}, false},
		{"postgres,nope", true, nil, true},
	} {
		got, err := parseOnDemand(c.v, c.found)
		if (err != nil) != c.err {
			t.Errorf("parseOnDemand(%q, %v): error %v, want error %v", c.v, c.found, err, c.err)
			continue
		}
		if err != nil {
			continue
		}
		var names []string
		for g := range got {
			names = append(names, g)
		}
		sort.Strings(names)
		if !reflect.DeepEqual(names, c.want) {
			t.Errorf("parseOnDemand(%q, %v) = %v, want %v", c.v, c.found, names, c.want)
		}
	}
}

func TestChooseOnDemand2696(t *testing.T) {
	p := planFor2696(t, "arm64", "cloudsql", "gke")
	want, _ := parseOnDemand("postgres", true)
	skipped := chooseOnDemand(&p, want)
	if got := groupNames(p.OnDemand); !reflect.DeepEqual(got, []string{onDemandPostgres}) {
		t.Errorf("kept node groups %v, want postgres only", got)
	}
	if len(p.OnDemandHost) != 0 {
		t.Errorf("kept host groups %v, want none", p.OnDemandHost)
	}
	if !reflect.DeepEqual(skipped, []string{onDemandGKE, onDemandGPU, onDemandModelGarden}) {
		t.Errorf("skipped %v, want gke (once, though both a node and a host group), gpu, modelgarden", skipped)
	}
}

// The cache lists each on-demand image as optional, so `up --offline`
// starts without it, and with its group.
func TestOnDemandArtifactsAreOptional2696(t *testing.T) {
	p := planFor2696(t, "arm64", "cloudsql", "gke")
	c := prefetch.Cache{Dir: t.TempDir()}
	n := 0
	for _, a := range c.Artifacts(p) {
		if a.Group == "" {
			continue
		}
		n++
		if !a.Optional {
			t.Errorf("%s (group %s) is not optional", a.Ref, a.Group)
		}
		if a.Group == onDemandGKE && a.Ref == config.GKEPreviousNodeImage && a.Kind != prefetch.HostImage {
			t.Errorf("%s is a node image; Docker runs it", a.Ref)
		}
	}
	if n == 0 {
		t.Fatal("no on-demand artifact")
	}
	if a, missing := c.FirstMissing(c.Artifacts(p)); missing && a.Group != "" {
		t.Errorf("FirstMissing names on-demand %s, which up --offline does without", a.Ref)
	}
}

func TestPulledRef2696(t *testing.T) {
	for line, want := range map[string]string{
		`time="x" level=info msg="PullImage \"mysql:8.0@sha256:abc\""`:                                  "mysql:8.0@sha256:abc",
		`level=info msg="PullImage \"registry.k8s.io/kube-proxy:v1.35.8\""`:                             "registry.k8s.io/kube-proxy:v1.35.8",
		`msg="PullImage \"mysql:8.0@sha256:abc\" returns image reference \"sha256:def\""`:               "",
		`level=error msg="PullImage \"mysql:8.0@sha256:abc\" failed" error="failed to pull and unpack"`: "",
		`level=info msg="ImageCreate event name:\"x\""`:                                                 "",
	} {
		if got := pulledRef(line); got != want {
			t.Errorf("pulledRef(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestOwnCluster2696(t *testing.T) {
	for cluster, want := range map[string]bool{
		"cloudburrow-w1": true, "cloudburrow-w1-gke-abc": true, "cloudburrow-w10": false, "cloudburrow-demo": false,
	} {
		if got := ownCluster("cloudburrow-w1", cluster); got != want {
			t.Errorf("ownCluster(cloudburrow-w1, %s) = %v, want %v", cluster, got, want)
		}
	}
}

// recordRunner records docker commands; `docker image inspect` fails
// until `docker load` ran.
type recordRunner struct {
	mu     sync.Mutex
	cmds   []string
	loaded bool
}

func (r *recordRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cmd := name + " " + strings.Join(args, " ")
	r.cmds = append(r.cmds, cmd)
	switch {
	case strings.HasPrefix(cmd, "docker image inspect") && !r.loaded:
		return "", errNoHost
	case strings.HasPrefix(cmd, "docker load"):
		r.loaded = true
	}
	return "", nil
}

func (r *recordRunner) RunStdout(ctx context.Context, _ io.Writer, name string, args ...string) error {
	_, err := r.Run(ctx, name, args...)
	return err
}

// ensure loads a cached on-demand host image into Docker once, and leaves
// an image the cache lacks to be pulled, as does the importer of an
// instance with no cache (#2696).
func TestOnDemandEnsureLoadsHostImageOnce2696(t *testing.T) {
	if err := onDemandNow().ensure(context.Background(), config.GKEPreviousNodeImage); err != nil {
		t.Fatalf("no importer: %v", err)
	}
	p := planFor2696(t, "arm64", "gke")
	c := prefetch.Cache{Dir: t.TempDir()}
	for _, a := range prefetch.OnDemandArtifacts(p) {
		if a.Kind == prefetch.HostImage {
			if err := os.MkdirAll(filepath.Dir(c.Path(a)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(c.Path(a), []byte("archive"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	r := &recordRunner{}
	o := newOnDemandImports(c, p, "cloudburrow-plan-2696", "", r, io.Discard)
	if o.empty() {
		t.Fatal("the cached host image is not indexed")
	}
	for i := 0; i < 2; i++ {
		if err := o.ensure(context.Background(), config.GKEPreviousNodeImage); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.ensure(context.Background(), config.DefaultNodeImage); err != nil {
		t.Fatal(err)
	}
	loads := 0
	for _, cmd := range r.cmds {
		if strings.HasPrefix(cmd, "docker load") {
			loads++
			if !strings.Contains(cmd, c.Path(prefetch.Artifact{Kind: prefetch.HostImage, Ref: config.GKEPreviousNodeImage})) {
				t.Errorf("loaded %q, not the cached archive", cmd)
			}
		}
		if strings.Contains(cmd, config.DefaultNodeImage) {
			t.Errorf("ran %q for an image the cache's on-demand groups lack", cmd)
		}
	}
	if loads != 1 {
		t.Errorf("docker load ran %d times, want once: %v", loads, r.cmds)
	}
}

// up's start loads the host images it needs, never an on-demand one.
func TestLoadHostSkipsOnDemand2696(t *testing.T) {
	p := planFor2696(t, "arm64", "gke")
	c := prefetch.Cache{Dir: t.TempDir()}
	arts := prefetch.OnDemandArtifacts(p)
	for _, a := range arts {
		_ = os.MkdirAll(filepath.Dir(c.Path(a)), 0o755)
		_ = os.WriteFile(c.Path(a), []byte("archive"), 0o644)
	}
	r := &recordRunner{}
	if err := (&prefetch.Loader{Cache: c, Runner: r}).LoadHost(context.Background(), arts); err != nil {
		t.Fatal(err)
	}
	if len(r.cmds) != 0 {
		t.Errorf("LoadHost ran %v for on-demand images", r.cmds)
	}
}

// Dataflow's Beam images and Dataform's compiler's are Docker's, with
// their services only (#2696).
func TestOnDemandDataflowAndDataformAreHostGroups2696(t *testing.T) {
	p := planFor2696(t, "arm64", "dataflow", "dataform")
	flow := p.OnDemandHost[onDemandDataflow]
	want := map[string]bool{beamrun.JobServerImage: true, beamrun.GoImage: true}
	for _, m := range []map[string]string{beamrun.PythonImages, beamrun.JavaImages} {
		for _, ref := range m {
			want[ref] = true
		}
	}
	if len(flow) != len(want) {
		t.Errorf("dataflow group %v, want %d images", flow, len(want))
	}
	for _, ref := range flow {
		if !want[ref] {
			t.Errorf("dataflow group has %s, which is not a Beam image Dataflow runs", ref)
		}
	}
	if got := p.OnDemandHost[onDemandDataform]; !reflect.DeepEqual(got, []string{dataformNodeImage}) {
		t.Errorf("dataform group %v, want [%s]", got, dataformNodeImage)
	}
	if _, ok := p.OnDemand[onDemandDataflow]; ok {
		t.Error("dataflow is a node group; Docker on the host runs its images")
	}
	if q := planFor2696(t, "arm64", "storage"); len(q.OnDemandHost) != 0 {
		t.Errorf("storage alone: host groups %v", q.OnDemandHost)
	}
}

// EnsureHostImages hands the running instance's load each pinned image a
// docker command line names, and nothing else (#2696).
func TestEnsureHostImagesHook2696(t *testing.T) {
	var got []string
	prefetch.SetHostEnsure(func(_ context.Context, ref string) error { got = append(got, ref); return nil })
	defer prefetch.SetHostEnsure(nil)
	args := []string{"run", "-d", "--name", "x", "-v", "/a:/b", "--entrypoint", "python", beamrun.PythonImages["3.12"], "/cb/py/cblaunch.py", "--x=y@sha256:no"}
	if err := prefetch.EnsureHostImages(context.Background(), args...); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{beamrun.PythonImages["3.12"]}) {
		t.Errorf("ensured %v, want the Python SDK image only", got)
	}
	prefetch.SetHostEnsure(nil)
	if err := prefetch.EnsureHostImages(context.Background(), args...); err != nil {
		t.Errorf("with no instance: %v", err)
	}
}

// nodeRunner is one kind node, node-1, whose runtime has an image once
// ctr imported it.
type nodeRunner struct {
	mu       sync.Mutex
	cmds     []string
	imported bool
	size     string
}

func (r *nodeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cmd := name + " " + strings.Join(args, " ")
	r.cmds = append(r.cmds, cmd)
	switch {
	case strings.HasPrefix(cmd, "kind get nodes"):
		return "node-1\n", nil
	case strings.Contains(cmd, "crictl inspecti"):
		if !r.imported {
			return "", errNoHost
		}
	case strings.Contains(cmd, " stat -c %s "):
		return r.size + "\n", nil
	case strings.Contains(cmd, "images import"):
		r.imported = true
	}
	return "", nil
}

func (r *nodeRunner) RunStdout(ctx context.Context, _ io.Writer, name string, args ...string) error {
	_, err := r.Run(ctx, name, args...)
	return err
}

// Before a manifest is applied to the instance's cluster, each cached
// on-demand image it names is imported into the nodes, once, so its pods
// never ask a registry (#2696); another cluster's manifests, and images
// the cache lacks, are left alone.
func TestOnDemandImportsBeforeApply2696(t *testing.T) {
	p := planFor2696(t, "arm64", "cloudsql")
	c := prefetch.Cache{Dir: t.TempDir()}
	pg14 := components.CloudSQLVersionImages["POSTGRES_14"]
	a := prefetch.Artifact{Kind: prefetch.NodeImage, Ref: pg14}
	if err := os.MkdirAll(filepath.Dir(c.Path(a)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.Path(a), []byte("archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &nodeRunner{size: "7"}
	o := newOnDemandImports(c, p, "cloudburrow-plan-2696", "/k/kubeconfig", r, io.Discard)
	manifest := components.CloudSQLInstanceBackend("pg14", "POSTGRES_14", true, "pw", nil).Manifest("cloudburrow", "plan-2696")
	if !strings.Contains(manifest, pg14) {
		t.Fatalf("the instance's manifest does not name %s", pg14)
	}
	if err := o.beforeApply(context.Background(), "/k/other-cluster", manifest); err != nil || len(r.cmds) != 0 {
		t.Fatalf("another cluster's manifest: %v, ran %v", err, r.cmds)
	}
	other := components.CloudSQLInstanceBackend("pg15", "POSTGRES_15", true, "pw", nil).Manifest("cloudburrow", "plan-2696")
	if err := o.beforeApply(context.Background(), "/k/kubeconfig", other); err != nil || len(r.cmds) != 0 {
		t.Fatalf("an image the cache lacks: %v, ran %v", err, r.cmds)
	}
	for i := 0; i < 2; i++ {
		if err := o.beforeApply(context.Background(), "/k/kubeconfig", manifest); err != nil {
			t.Fatal(err)
		}
	}
	imports := 0
	for _, cmd := range r.cmds {
		if strings.Contains(cmd, "images import") {
			imports++
		}
	}
	if imports != 1 || !strings.Contains(strings.Join(r.cmds, "\n"), "docker cp "+c.Path(a)+" node-1:") {
		t.Errorf("want one import of the cached archive into node-1, ran:\n%s", strings.Join(r.cmds, "\n"))
	}
}

// Compute Engine's public images are stored built, and Dataproc's images
// with Dataproc (#2696).
func TestOnDemandComputeAndDataproc2696(t *testing.T) {
	p := planFor2696(t, "arm64", "compute", "dataproc")
	if got := len(p.OnDemandHost[onDemandCompute]); got != len(compute.PublicImages) {
		t.Errorf("compute group has %d images, want %d", got, len(compute.PublicImages))
	}
	for i, img := range compute.PublicImages {
		if p.OnDemandHost[onDemandCompute][i] != img.ImageRef() {
			t.Errorf("compute group %v, want the built ImageRefs", p.OnDemandHost[onDemandCompute])
		}
	}
	dp := p.OnDemandHost[onDemandDataproc]
	for _, ref := range []string{dataprocTrinoImage, dataprocDocker28Image, spark35Runtime.image, spark33Cluster.rImage} {
		if !slices.Contains(dp, ref) {
			t.Errorf("dataproc group lacks %s", ref)
		}
	}
	if built, err := buildOnDemand(context.Background(), dataprocTrinoImage, io.Discard); built || err != nil {
		t.Errorf("buildOnDemand(%s) = %v, %v; want a pull", dataprocTrinoImage, built, err)
	}
}

func TestParseTemplateModules2696(t *testing.T) {
	if m, err := parseTemplateModules("", false); m != nil || err != nil {
		t.Errorf("unset: %v %v", m, err)
	}
	if m, err := parseTemplateModules("all", true); err != nil || !reflect.DeepEqual(m, beamrun.ProvidedModules()) {
		t.Errorf("all: %v %v", m, err)
	}
	first := beamrun.ProvidedModules()[0]
	if m, err := parseTemplateModules(" "+first+" ", true); err != nil || !reflect.DeepEqual(m, []string{first}) {
		t.Errorf("%s: %v %v", first, m, err)
	}
	for _, bad := range []string{"", "nope"} {
		if _, err := parseTemplateModules(bad, true); err == nil {
			t.Errorf("parseTemplateModules(%q) accepted", bad)
		}
	}
}

// Source builds' images are an opt-in group with Cloud Run, and every
// image a build runs on is pinned (#2696).
func TestOnDemandBuildpacks2696(t *testing.T) {
	p := planFor2696(t, "arm64", "run")
	got := p.OnDemandHost[onDemandBuildpacks]
	for _, ref := range append([]string{buildRegistryImage}, buildpacks.Images()...) {
		if !slices.Contains(got, ref) {
			t.Errorf("buildpacks group lacks %s", ref)
		}
		if !strings.Contains(ref, "@sha256:") {
			t.Errorf("%s is not pinned by digest", ref)
		}
	}
}

// Dataproc's built images are in its group, under the tags its runner
// looks for (#2696).
func TestOnDemandDataprocBuiltImages2696(t *testing.T) {
	p := planFor2696(t, "arm64", "dataproc")
	dp := p.OnDemandHost[onDemandDataproc]
	want := []string{sparkproc.RangerTag(),
		sparkproc.NodeTag(spark33Cluster.rImage, nodePython310.files["arm64"])}
	for _, ref := range want {
		if !slices.Contains(dp, ref) {
			t.Errorf("dataproc group lacks %s", ref)
		}
	}
	node := sparkproc.NodeTag(spark33Cluster.rImage, nodePython310.files["arm64"])
	if !slices.Contains(dp, sparkproc.JupyterTag(node)) {
		t.Errorf("dataproc group lacks the Jupyter image on %s", node)
	}
	if sparkproc.NodeTag("i", "/a/x.tar.gz") != sparkproc.NodeTag("i", "/b/x.tar.gz") {
		t.Error("NodeTag depends on the cache's path")
	}
}

// Offline, a buildpacks build's runtimes come from the offline cache, not
// dl.google.com (#2696): the buildpacks group stores every language's
// runtime image, and a build missing one is refused naming the prefetch.
func TestBuildpacksRuntimesOffline2696(t *testing.T) {
	p := planFor2696(t, "arm64", "run")
	got := p.OnDemandHost[onDemandBuildpacks]
	for _, r := range buildpacks.RuntimeImages {
		if !slices.Contains(got, r.Image) {
			t.Errorf("buildpacks group lacks the %s runtime %s", r.Runtime, r.Image)
		}
	}
	if ok, err := (&onDemandBuilder{}).build(context.Background(), "postgres:x"); ok || err != nil {
		t.Errorf("build(postgres:x) = %v, %v; want pulled", ok, err)
	}
	prefetch.SetHostEnsure(func(context.Context, string) error { return nil })
	defer prefetch.SetHostEnsure(nil)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var asked []string
	defer func(f func(context.Context, string) bool) { dockerHasImage = f }(dockerHasImage)
	dockerHasImage = func(_ context.Context, ref string) bool { asked = append(asked, ref); return false }
	_, err := offlineRuntimes(context.Background(), src, "127.0.0.1:1", nil)
	if err == nil || !strings.Contains(err.Error(), "prefetch --on-demand=buildpacks") || !strings.Contains(err.Error(), "go") {
		t.Fatalf("offlineRuntimes without the Go image = %v; want a refusal naming the prefetch", err)
	}
	if !slices.Equal(asked, []string{buildpacks.GoRuntimeImage()}) {
		t.Errorf("a Go build asked Docker for %v; want the Go runtime image only", asked)
	}
}

// The buildpacks group's images are linux/amd64's only, and on an arm64
// Docker the cache keeps them, pulls them and checks them for that
// platform, beside the node's (#2696): before, prefetch on arm64 stored
// none of them ("is for linux/amd64, not linux/arm64").
func TestBuildpacksGroupIsAMD64Only2696(t *testing.T) {
	p := planFor2696(t, "arm64", "run")
	c := prefetch.Cache{Dir: "/c", Arch: "arm64"}
	n := 0
	for _, a := range prefetch.OnDemandArtifacts(p) {
		switch a.Group {
		case onDemandBuildpacks:
			// The build registry and the download mirror (#2775) run
			// beside the build, on the host's platform.
			if a.Ref == buildRegistryImage || a.Ref == buildpacks.MirrorImage() {
				if a.Platform != "" {
					t.Errorf("%s is kept for %s, not the host's", a.Ref, a.Platform)
				}
				continue
			}
			n++
			if a.Platform != "linux/amd64" || !strings.Contains(c.Path(a), "/images/linux-amd64/") {
				t.Errorf("%s: platform %q, kept at %s; want linux/amd64's", a.Ref, a.Platform, c.Path(a))
			}
		default:
			if a.Platform != "" || strings.Contains(c.Path(a), "linux-amd64") {
				t.Errorf("%s (%s): platform %q, kept at %s; want the node's", a.Ref, a.Group, a.Platform, c.Path(a))
			}
		}
	}
	if n != len(buildpacks.Images())+len(buildpacks.RuntimeImages) {
		t.Errorf("%d buildpacks artifacts", n)
	}
}
