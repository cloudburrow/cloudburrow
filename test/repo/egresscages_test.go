package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/test/sampleimage"
)

// TestImageBuildsReachTheCagesRelay (#2389): inside test/tools/gocage's
// cage the docker CLI's BuildKit client cannot fetch a base image's
// registry token, so the cage puts a docker shim first on the binaries'
// PATH that relays an image build, and only that, to the real docker
// outside the cage (test/tools/gocage/dockerrelay.go). A test that ran
// docker by an absolute path would bypass the shim and fail its build in
// CI, so every docker the tests and test tools run is the one on PATH.
func TestImageBuildsReachTheCagesRelay(t *testing.T) {
	root := filepath.Join("..", "..")
	main, err := os.ReadFile(filepath.Join(root, "test", "tools", "gocage", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"startDockerRelay(", "withPath(env,", `filepath.Base(os.Args[0]) == "docker"`, "dockerShim()"} {
		if !strings.Contains(string(main), want) {
			t.Errorf("test/tools/gocage/main.go no longer wires the docker build relay (%s)", want)
		}
	}
	// exec.Command with /usr/bin/docker or the like, or such a path given
	// to one (not a path inside an image or an archive).
	absDocker := regexp.MustCompile(`(Command(Context)?\([^)]*|:?= *)"(/usr(/local)?)?/s?bin/docker"`)
	for _, dir := range []string{"test", "tools"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for i, l := range strings.Split(string(b), "\n") {
				if absDocker.MatchString(l) {
					t.Errorf("%s:%d runs docker by an absolute path, past the cage's build relay: %s", p, i+1, strings.TrimSpace(l))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestBlockedNodesGetTheOnDemandImages (#2390): behind test/tools/
// kindblock's block a kind node pulls nothing from outside the machine,
// so the images a node pulls only when a test creates an instance of
// another version (components.OnDemandNodeImages) are pulled once a run
// by a node-images job, outside the block, one artifact a group, and the
// watch downloads a group's artifact when a node asks for one of its
// images. In ci.yml and nightly-sql-ephemeral.yml:
//
//   - the node-images job's matrix is exactly the groups the parts need
//     (every group in ci.yml but dataprocgke, whose Dataproc on GKE tests
//     only the nightly's spark job runs; the Cloud SQL groups,
//     dataprocgke and gke in the nightly: the watch imports gke into
//     every Kubernetes Engine node, which the spark job's Dataproc on GKE
//     tests start, #3063);
//   - every job that starts the block (in the nightly, sql-ephemeral's
//     and spark's) needs node-images (tolerating its failure, as
//     vm-images), may read the run's artifacts (actions: read) and starts
//     the block with KINDBLOCK_FETCH_NODE_IMAGES and GH_TOKEN.
func TestBlockedNodesGetTheOnDemandImages(t *testing.T) {
	groups := components.OnDemandNodeImages()
	all := make([]string, 0, len(groups))
	for g, refs := range groups {
		if len(refs) == 0 {
			t.Errorf("OnDemandNodeImages' %s group is empty", g)
		}
		all = append(all, g)
	}
	sort.Strings(all)
	// The groups only the nightly's parts need: dataprocgke, the Spark
	// image a Dataproc on GKE driver runs on a Kubernetes Engine node
	// (TestDataprocOnGKEThroughThePage), whose tests ci.yml's compat job
	// leaves to the nightly's spark job (COMPAT_SPARK_TESTS).
	nightlyOnly := []string{"dataprocgke"}
	var ciGroups []string
	for _, g := range append(append([]string{}, all...), sampleimage.TestOnlyGroups()...) {
		if !slices.Contains(nightlyOnly, g) {
			ciGroups = append(ciGroups, g)
		}
	}
	sort.Strings(ciGroups)

	type step struct {
		Name string            `yaml:"name"`
		Uses string            `yaml:"uses"`
		Run  string            `yaml:"run"`
		Env  map[string]string `yaml:"env"`
		With map[string]string `yaml:"with"`
	}
	type job struct {
		Needs       any               `yaml:"needs"`
		If          string            `yaml:"if"`
		Permissions map[string]string `yaml:"permissions"`
		Strategy    struct {
			Matrix any `yaml:"matrix"`
		} `yaml:"strategy"`
		Steps []step `yaml:"steps"`
	}
	for _, c := range []struct {
		file   string
		groups []string
		jobs   []string // the jobs that fetch; nil: every job that starts the block
	}{
		// And test/sampleimage's own groups (workloads: the e2e NFS server
		// the Cloud Run NFS volume tests run in the instance's cluster).
		{"ci.yml", ciGroups, nil},
		// The dataflow and spark jobs' tests create Cloud SQL instances of
		// each engine's default version alone (dataflowjdbc2215_test.go's
		// POSTGRES_17, dataflowprovidedmodules2255_test.go's MYSQL_8_4),
		// which `cloudburrow prefetch` stores; a node that asked for any
		// other would be named UNPREFETCHED by the check.
		// The spark job's TestDataprocOnGKEThroughThePage runs a driver pod
		// on a Kubernetes Engine node (dataprocgke), and the watch imports
		// the gke group into every Kubernetes Engine node as it starts
		// (importWorkloads): without node-images-gke the spark parts'
		// check failed (nightly runs 49861502500 to 50627798866, #3063).
		{"nightly-sql-ephemeral.yml", []string{"dataprocgke", "gke", "mysql", "postgres"}, []string{"sql-ephemeral", "spark"}},
	} {
		var wf struct {
			Jobs map[string]job `yaml:"jobs"`
		}
		if err := yaml.Unmarshal([]byte(readWorkflow(t, c.file)), &wf); err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		ni, ok := wf.Jobs["node-images"]
		if !ok {
			t.Errorf("%s has no node-images job", c.file)
			continue
		}
		var matrix []string
		m, _ := ni.Strategy.Matrix.(map[string]any)
		if l, ok := m["group"].([]any); ok {
			for _, g := range l {
				matrix = append(matrix, g.(string))
			}
		}
		sort.Strings(matrix)
		if !slices.Equal(matrix, c.groups) {
			t.Errorf("%s's node-images matrix is %v, want %v (components.OnDemandNodeImages' groups)", c.file, matrix, c.groups)
		}
		usesAction := false
		for _, s := range ni.Steps {
			if s.Uses == "./.github/actions/node-images" && s.With["group"] == "${{ matrix.group }}" {
				usesAction = true
			}
		}
		if !usesAction {
			t.Errorf("%s's node-images job does not run ./.github/actions/node-images with its matrix.group", c.file)
		}

		blocked := 0
		for name, j := range wf.Jobs {
			for _, s := range j.Steps {
				if !strings.Contains(s.Run, "scripts/kind-egress-block.sh start") || (c.jobs != nil && !slices.Contains(c.jobs, name)) {
					continue
				}
				blocked++
				var needs []string
				switch v := j.Needs.(type) {
				case string:
					needs = []string{v}
				case []any:
					for _, n := range v {
						needs = append(needs, n.(string))
					}
				}
				if !slices.Contains(needs, "node-images") {
					t.Errorf("%s: job %s starts the egress block but does not need node-images", c.file, name)
				}
				if !strings.Contains(j.If, "needs.node-images.result == 'failure'") {
					t.Errorf("%s: job %s does not run when node-images failed (its missing artifact fails the kindblock check, naming it)", c.file, name)
				}
				if j.Permissions["actions"] != "read" {
					t.Errorf("%s: job %s cannot download the run's node-images artifacts (permissions: actions: read)", c.file, name)
				}
				if s.Env["KINDBLOCK_FETCH_NODE_IMAGES"] != "1" || s.Env["GH_TOKEN"] != "${{ github.token }}" {
					t.Errorf("%s: job %s's %q step starts the block without KINDBLOCK_FETCH_NODE_IMAGES=1 and GH_TOKEN", c.file, name, s.Name)
				}
			}
		}
		if blocked == 0 {
			t.Errorf("%s starts no egress block", c.file)
		}
	}

	sh, err := os.ReadFile(filepath.Join("..", "..", "scripts", "kind-egress-block.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// ci.yml builds the block's watch once, not in every part (#3462).
	ci, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`-o "$RUNNER_TEMP/test-binaries/kindblock" ./test/tools/kindblock`,
		`echo "KINDBLOCK_PREBUILT=$RUNNER_TEMP/test-binaries/kindblock"`,
	} {
		if !strings.Contains(string(ci), want) {
			t.Errorf("ci.yml does not have %s: every part compiles the block's watch", want)
		}
	}
	if !strings.Contains(string(sh), "KINDBLOCK_FETCH_NODE_IMAGES") || !strings.Contains(string(sh), "-fetch-artifacts") {
		t.Error("scripts/kind-egress-block.sh no longer passes KINDBLOCK_FETCH_NODE_IMAGES on as -fetch-artifacts")
	}
	action, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "node-images", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-store-only -no-node-pull -on-demand \"$GROUP\"", "name: node-images-${{ inputs.group }}"} {
		if !strings.Contains(string(action), want) {
			t.Errorf(".github/actions/node-images/action.yml lost %q", want)
		}
	}
}

// TestPinnedMediaIsListed (#2389): a media file a compat or browser test
// reads from Hugging Face's datasets is fetched by CI before the tests'
// cage, from test/compat/testdata/media.tsv, and the test reads it from
// $CLOUDBURROW_TEST_MEDIA (prefetchedMedia) rather than fetch it inside the
// cage. Every such URL in the tests is in the list with the SHA-256 the
// test pins, and its file asks prefetchedMedia first.
func TestPinnedMediaIsListed(t *testing.T) {
	root := filepath.Join("..", "..")
	b, err := os.ReadFile(filepath.Join(root, "test", "compat", "testdata", "media.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{} // URL -> SHA-256
	for _, l := range strings.Split(string(b), "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) != 3 || !strings.HasSuffix(f[1], "/"+f[0]) || len(f[2]) != 64 {
			t.Errorf("media.tsv: a line is not name<TAB>URL<TAB>SHA-256: %q", l)
			continue
		}
		listed[f[1]] = f[2]
	}
	media := regexp.MustCompile(`"(https://huggingface\.co/datasets/[^"]+/resolve/[0-9a-f]{40}/[^"]+)"`)
	sha := regexp.MustCompile(`"([0-9a-f]{64})"`)
	found := 0
	for _, dir := range []string{"compat", "browser"} {
		files, _ := filepath.Glob(filepath.Join(root, "test", dir, "*.go"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			src := string(b)
			for _, m := range media.FindAllStringSubmatchIndex(src, -1) {
				found++
				u := src[m[2]:m[3]]
				want, ok := listed[u]
				if !ok {
					t.Errorf("%s names %s, which test/compat/testdata/media.tsv does not list: CI would not fetch it before the cage", f, u)
					continue
				}
				if s := sha.FindStringSubmatch(src[m[1]:min(len(src), m[1]+300)]); s == nil || s[1] != want {
					t.Errorf("%s pins %s at a SHA-256 other than media.tsv's %s", f, u, want)
				}
				if !strings.Contains(src, "prefetchedMedia(t, ") {
					t.Errorf("%s fetches %s without asking prefetchedMedia first", f, u)
				}
			}
		}
	}
	if found == 0 {
		t.Error("no test names a pinned Hugging Face media URL: the check reads nothing")
	}
	ci := readWorkflow(t, "ci.yml")
	// Fetched once a run into the host-tools artifact and checked by each
	// part (.github/scripts/host-tools.sh, #3204).
	tools, err := os.ReadFile(filepath.Join("..", "..", ".github", "scripts", "host-tools.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ci, `.github/scripts/host-tools.sh fetch "$RUNNER_TEMP/host-tools"`) ||
		!strings.Contains(ci, `.github/scripts/host-tools.sh media "$RUNNER_TEMP/host-tools" >> "$GITHUB_ENV"`) ||
		strings.Count(string(tools), `done < "$root/test/compat/testdata/media.tsv"`) != 2 ||
		!strings.Contains(string(tools), `echo "CLOUDBURROW_TEST_MEDIA=$dir/media"`) {
		t.Error("ci.yml's compat job no longer fetches media.tsv's files into CLOUDBURROW_TEST_MEDIA before the tests (host-tools.sh fetch and media)")
	}
}

// TestInstanceImagesCoverEveryShard (#2390): every shard's parts start
// an instance behind kindblock's block, remotehosts' too since #2641, so
// every shard has its instance's images prefetched once a run by the
// instance-images job, and the compat parts restore them into the state
// directory's cache before the block and the suite's own prefetch.
func TestInstanceImagesCoverEveryShard(t *testing.T) {
	want := strings.Fields(compatShard(t, "")["COMPAT_SHARDS"])
	sort.Strings(want)
	var wf struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix any `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	ci := readWorkflow(t, "ci.yml")
	if err := yaml.Unmarshal([]byte(ci), &wf); err != nil {
		t.Fatal(err)
	}
	m, _ := wf.Jobs["instance-images"].Strategy.Matrix.(map[string]any)
	var got []string
	if l, ok := m["shard"].([]any); ok {
		for _, s := range l {
			got = append(got, s.(string))
		}
	}
	sort.Strings(got)
	if !slices.Equal(got, want) {
		t.Errorf("ci.yml's instance-images matrix is %v, want every shard: %v", got, want)
	}
	restore := strings.Index(ci, "- name: Restore the shard's instance images")
	block := strings.Index(ci, "- name: Block the instance's kind nodes' egress")
	if restore < 0 || block < 0 || restore > block ||
		!strings.Contains(ci[restore:block], `.github/scripts/fetch-artifact.sh "$RUNNER_TEMP/cb/cache" "instance-images-$SHARD"`) {
		t.Error("the compat parts do not restore instance-images-<shard> into $RUNNER_TEMP/cb/cache (fetch-artifact.sh) before the block")
	}
}

// TestRemotehostsRunsTheEgressBlock2641: the remotehosts shard's instance,
// whose cluster is on the stand-in host, is behind the same block as every
// other shard's and has the same check (#2641). Its stand-in has no route
// off the machine (REMOTEHOST_INTERNAL), the block and the check reach the
// stand-in's Docker through the harness's own forwarded socket
// (REMOTEHOST_DOCKER), its prefetch runs with the shard's --compute, so it
// loads the host's images there, and no step that blocks or checks is
// skipped for it.
func TestRemotehostsRunsTheEgressBlock2641(t *testing.T) {
	ci := readWorkflow(t, "ci.yml")
	start := strings.Index(ci, "    steps: &compat-steps")
	if start < 0 {
		t.Fatal("ci.yml has no &compat-steps")
	}
	steps := ci[start:]
	if end := strings.Index(steps, "\n  # "); end > 0 {
		steps = steps[:end]
	}
	step := func(name string) string {
		t.Helper()
		i := strings.Index(steps, "- name: "+name+"\n")
		if i < 0 {
			t.Fatalf("the compat parts have no step %q", name)
		}
		s := steps[i+len("- name: "):]
		if j := strings.Index(s, "\n      - "); j > 0 {
			s = s[:j]
		}
		if j := strings.Index(s, "\n\n      # "); j > 0 {
			s = s[:j]
		}
		return s
	}
	for _, name := range []string{"Restore the shard's instance images", "Block the instance's kind nodes' egress", "Check the kind nodes' egress block"} {
		for _, l := range strings.Split(step(name), "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "if:") && strings.Contains(l, "remotehosts") {
				t.Errorf("%q's condition names remotehosts: %s", name, l)
			}
		}
	}
	host := step("Start the stand-in remote host the instance runs on")
	if !strings.Contains(host, "REMOTEHOST_INTERNAL=1 scripts/remote-compute-shard.sh instance-host") ||
		!strings.Contains(host, `scripts/remote-compute-shard.sh docker-socket "$RUNNER_TEMP/remotecompute" 23024`) ||
		!strings.Contains(host, "REMOTEHOST_DOCKER=") {
		t.Error("the remotehosts stand-in the instance runs on is not internal, or its Docker socket is not forwarded for the block (REMOTEHOST_DOCKER)")
	}
	for _, name := range []string{"Block the instance's kind nodes' egress", "Check the kind nodes' egress block"} {
		if !strings.Contains(step(name), `if [ "$SHARD" = remotehosts ]; then export DOCKER_HOST=$REMOTEHOST_DOCKER; fi`) {
			t.Errorf("%q does not reach remotehosts' nodes on the stand-in's Docker (DOCKER_HOST=$REMOTEHOST_DOCKER)", name)
		}
	}
	check := step("Check the kind nodes' egress block")
	if !strings.Contains(check, "set -o pipefail") || !strings.Contains(check, "warning: pods will not reach the metadata server") {
		t.Error("the egress check step lost its pipefail or its cluster-metadata warning check")
	}
	suite := step("Start an instance and run the compatibility suite")
	if strings.Contains(suite, `if [ "$SHARD" != remotehosts ]; then
            echo "== $(date -u +%T) prefetch`) || !strings.Contains(suite, `./bin/cloudburrow prefetch "${CB[@]}"`) {
		t.Error("the suite's prefetch is skipped for remotehosts, or gone")
	}
}

// TestRemotehostsStandInsAndWalkThroughBehindTheBlock2641: the rest of
// the remotehosts shard is behind the egress block too (#2641). The stand-in
// tests' two stand-ins and the walk-through's two share an --internal
// network per pair and get busybox from the stand-in image cache, never
// from a registry; the walk-through's instance has its images prefetched
// before up and its sample images imported, and kind-egress-block.sh
// watches its nodes from before up on this machine's Docker and on each
// stand-in's; after the tests each block and each stand-in is checked,
// and a failed check fails the step.
func TestRemotehostsStandInsAndWalkThroughBehindTheBlock2641(t *testing.T) {
	root := repoRoot(t)
	b, err := os.ReadFile(filepath.Join(root, "scripts", "remote-compute-shard.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)
	section := func(start, end string) string {
		t.Helper()
		i := strings.Index(script, start)
		if i < 0 {
			t.Fatalf("remote-compute-shard.sh has no %q", start)
		}
		rest := script[i:]
		if j := strings.Index(rest, end); j > 0 {
			rest = rest[:j]
		}
		return rest
	}
	before := func(where, body, first, then string) {
		t.Helper()
		i, j := strings.Index(body, first), strings.Index(body, then)
		if i < 0 || j < 0 || i > j {
			t.Errorf("%s: %q is not before %q", where, first, then)
		}
	}
	tests := section("standin_tests() {", "\n}\n")
	for _, want := range []string{
		`REMOTEHOST_INTERNAL=1 REMOTEHOST_NETWORK=cb-remotehost-standin-net standin 23022`,
		`REMOTEHOST_INTERNAL=1 REMOTEHOST_NETWORK=cb-remotehost-standin-net standin 23023`,
		`standin_images cb-remotehost-23022 cb-remotehost-23023`,
		`standin_check cb-remotehost-23022 cb-remotehost-23023 | tee -a "$log" >&2 ||`,
	} {
		if !strings.Contains(tests, want) {
			t.Errorf("standin_tests does not run %s", want)
		}
	}
	before("standin_tests", tests, "standin_images", "pkg_test")
	before("standin_tests", tests, "standin_check", "remove_standins")
	if images := section("standin_images() {", "\n}\n"); !strings.Contains(images, "./test/tools/standinimages -cache") {
		t.Error("standin_images does not load from the cache with test/tools/standinimages")
	}
	check := section("standin_check() {", "\n}\n")
	for _, want := range []string{"{{.Internal}}", "images/create", "docker logs"} {
		if !strings.Contains(check, want) {
			t.Errorf("standin_check does not check %s", want)
		}
	}

	walk := section("  walkthrough)\n", "\n  cleanup)\n")
	for _, want := range []string{
		`read -r pa pb pbase <<< "${WALK_PORTS:-23025 23026 23200}"`,
		`REMOTEHOST_INTERNAL=1 REMOTEHOST_NETWORK="cb-remotehost-$pa-walk-net" standin "$pa"`,
		`REMOTEHOST_INTERNAL=1 REMOTEHOST_NETWORK="cb-remotehost-$pa-walk-net" standin "$pb"`,
		`DOCKER_HOST=$socka scripts/kind-egress-block.sh start "$kb-$pa"`,
		`DOCKER_HOST=$sockb scripts/kind-egress-block.sh start "$kb-$pb"`,
		`DOCKER_HOST=$socka scripts/kind-egress-block.sh check "$kb-$pa"`,
		`DOCKER_HOST=$sockb scripts/kind-egress-block.sh check "$kb-$pb"`,
		`scripts/kind-egress-block.sh check "$kb-local"`,
		`standin_check "cb-remotehost-$pa" "cb-remotehost-$pb" || erc=1`,
		`[ "$erc" = 0 ] || {`,
		`go run ./tools/sampleimage -pull-in-throwaway -cache "$sample" -cluster "cloudburrow-$name"`,
	} {
		if !strings.Contains(walk, want) {
			t.Errorf("the walk-through does not run %s", want)
		}
	}
	up := `"$cli" up --detach`
	before("walkthrough", walk, `"$cli" prefetch --name "$name" --state-dir "$pstate" --port-base "$pbase"`, up)
	before("walkthrough", walk, `walk_cache "$walkcache" "$wstate/cache"`, up)
	before("walkthrough", walk, `scripts/kind-egress-block.sh start "$kb-local"`, up)
	before("walkthrough", walk, `scripts/kind-egress-block.sh start "$kb-$pb"`, up)
	before("walkthrough", walk, up, "go run ./tools/sampleimage")
	before("walkthrough", walk, `scripts/kind-egress-block.sh check "$kb-local"`, `"$cli" stop`)

	ci := readWorkflow(t, "ci.yml")
	if !strings.Contains(ci, `WALK_CACHE=$RUNNER_TEMP/cb/cache SAMPLE_CACHE=$RUNNER_TEMP/sample-image \`+"\n"+`              scripts/remote-compute-shard.sh walkthrough`) {
		t.Error("ci.yml's walk-through phases do not use the shard's instance images and the sample cache")
	}
	if !strings.Contains(ci, `WALK=(--name cbwalk --state-dir "$RUNNER_TEMP/cb" --port-base 23200)`) ||
		!strings.Contains(walk, `name=${WALK_NAME:-cbwalk}`) || !strings.Contains(walk, `--port-base "$pbase"`) {
		t.Error("the instance-images job does not prefetch the walk-through instance's images with its flags")
	}
	for _, step := range []string{"- name: Restore the shard's instance images\n", "- name: Restore the sample images\n"} {
		i := strings.Index(ci, step)
		if i < 0 || !strings.Contains(ci[i:i+200], "steps.part.outputs.walk == 'true'") {
			t.Errorf("%q does not run in a walk-through part", strings.TrimSpace(step))
		}
	}
	if !strings.Contains(ci, `export STANDINIMAGES=$RUNNER_TEMP/remotehosts-binaries/standinimages`) ||
		!strings.Contains(ci, `go build -ldflags='-s -w' -o "$RUNNER_TEMP/remotehosts-binaries/standinimages" ./test/tools/standinimages`) {
		t.Error("the stand-in tests' part does not run the remotehosts-binaries job's standinimages")
	}
}

// TestCompatPartsFetchArtifactsInRanges: a compat part downloads every
// artifact with .github/scripts/fetch-artifact.sh, in parallel ranges
// (actions/download-artifact's one stream ran at 3 to 16 MB/s with 60 jobs
// at once, PR #2456's run 47197909045), notes each one's seconds for the
// setup check, and checks the time setup left before its suite starts.
func TestCompatPartsFetchArtifactsInRanges(t *testing.T) {
	ci := readWorkflow(t, "ci.yml")
	start := strings.Index(ci, "    steps: &compat-steps")
	if start < 0 {
		t.Fatal("ci.yml has no &compat-steps")
	}
	end := strings.Index(ci[start:], "\n  # ")
	steps := ci[start:]
	if end > 0 {
		steps = ci[start : start+end]
	}
	if strings.Contains(steps, "actions/download-artifact@") {
		t.Error("a compat part's step uses actions/download-artifact: use .github/scripts/fetch-artifact.sh")
	}
	// The local actions the parts use download through it too (run
	// 47207823942: load-alloydb-images' single stream took 3 minutes).
	for _, m := range regexp.MustCompile(`uses: \./(\.github/actions/[a-z0-9-]+)`).FindAllStringSubmatch(steps, -1) {
		b, err := os.ReadFile(filepath.Join(repoRoot(t), m[1], "action.yml"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "actions/download-artifact@") {
			t.Errorf("%s, which the compat parts use, uses actions/download-artifact: use .github/scripts/fetch-artifact.sh", m[1])
		}
	}
	if !strings.Contains(steps, `FETCH_ARTIFACT_LOG=$RUNNER_TEMP/fetch-artifact.tsv`) || !strings.Contains(steps, "JOB_START=") {
		t.Error("the compat parts do not note the job's start and fetch-artifact.sh's log")
	}
	check := strings.Index(steps, "- name: Check the time setup left")
	suite := strings.Index(steps, "- name: Start an instance and run the compatibility suite")
	restore := strings.Index(steps, "- name: Restore the shard's instance images")
	if check < 0 || suite < 0 || restore < 0 || !(restore < check && check < suite) {
		t.Error("the compat parts do not check the time setup left after the downloads and before the suite")
	}
	// The part's clock starts once setup is done, the kind nodes' block
	// included (run 47207823942: started before the instance images'
	// restore and the block, it lost gkeupgrade 1/6 57 s of its tests).
	clock := strings.Index(steps, "- name: Start the part's clock")
	block := strings.Index(steps, "- name: Block the instance's kind nodes' egress")
	if clock < 0 || block < 0 || !(restore < clock && block < clock && clock < check) {
		t.Error("the compat parts start the part's clock before their setup (the instance images, the kind nodes' block) is done")
	}
}

// TestCompatPartsBuildTheToolsImageCompatTestUses: the tools-image job
// builds the tools image once a run and the suite step loads it (or builds
// it, when that fails) while the instance starts, through
// .github/scripts/tools-image.sh, under the tag compat.test's toolsImage
// looks for (the first 6 bytes of the Dockerfile's SHA-256), so compat.test
// finds it rather than build it again on the part's time (#2621).
func TestCompatPartsBuildTheToolsImageCompatTestUses(t *testing.T) {
	ci := readWorkflow(t, "ci.yml")
	for _, want := range []string{
		`run: .github/scripts/tools-image.sh build "$RUNNER_TEMP/tools-image"`,
		`tools_image=$(.github/scripts/tools-image.sh tag)`,
		`.github/scripts/tools-image.sh load "$RUNNER_TEMP/tools-image" > tools-build.log 2>&1 &`,
		`.github/scripts/fetch-artifact.sh "$RUNNER_TEMP/tools-image" compat-tools-image`,
	} {
		if !strings.Contains(ci, want) {
			t.Errorf("ci.yml no longer builds the tools image once and loads it in each part: %q is gone", want)
		}
	}
	sh, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "scripts", "tools-image.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sh), `tag() { echo "cloudburrow-compat-tools:$(sha256sum "$dockerfile" | cut -c1-12)"; }`) {
		t.Error("tools-image.sh does not tag the image as toolsImage does")
	}
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "test", "compat", "toolscontainer_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, want := range []string{`const toolsImageName = "cloudburrow-compat-tools"`, `for _, f := range []string{"Dockerfile"} {`, `fmt.Sprintf("%s:%x", toolsImageName, h.Sum(nil)[:6])`} {
		if !strings.Contains(src, want) {
			t.Errorf("toolsImage no longer tags the image as ci.yml does: %q is gone", want)
		}
	}
}

// The compat parts' compat-log artifact keeps compat.log and
// part-items.tsv at its root, where "every compat test ran in a shard"
// reads them: one path under $RUNNER_TEMP in its list roots the artifact
// at the paths' common ancestor instead (PR #2456's run 47207823942).
func TestCompatLogArtifactKeepsItsLayout(t *testing.T) {
	wf := readWorkflow(t, "ci.yml")
	i := strings.Index(wf, "name: compat-log-${{ matrix.shard }}-${{ matrix.part }}")
	if i < 0 {
		t.Fatal("ci.yml uploads no compat-log-<shard>-<part> artifact")
	}
	block := wf[i:]
	if j := strings.Index(block, "\n      - "); j > 0 {
		block = block[:j]
	}
	if strings.Contains(block, "runner.temp") || strings.Contains(block, "RUNNER_TEMP") || strings.Contains(block, "\n            /") {
		t.Errorf("the compat-log artifact lists a path outside the workspace:\n%s", block)
	}
	for _, want := range []string{"\n            part-items.tsv", "\n            compat.log", "\n            kindblock-logs"} {
		if !strings.Contains(block, want) {
			t.Errorf("the compat-log artifact lost %q:\n%s", strings.TrimSpace(want), block)
		}
	}
}
