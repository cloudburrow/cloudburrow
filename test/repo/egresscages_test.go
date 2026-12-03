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
//     (every group in ci.yml; the Cloud SQL groups in the nightly);
//   - every job that starts the block (in the nightly, sql-ephemeral's)
//     needs node-images (tolerating its failure, as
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
		{"ci.yml", all, nil},
		// The dataflow and spark jobs' tests create Cloud SQL instances of
		// each engine's default version alone (dataflowjdbc2215_test.go's
		// POSTGRES_17, dataflowprovidedmodules2255_test.go's MYSQL_8_4),
		// which `cloudburrow prefetch` stores; a node that asked for any
		// other would be named UNPREFETCHED by the check.
		{"nightly-sql-ephemeral.yml", []string{"mysql", "postgres"}, []string{"sql-ephemeral"}},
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
	if !strings.Contains(string(sh), "KINDBLOCK_FETCH_NODE_IMAGES") || !strings.Contains(string(sh), "-fetch-artifacts") {
		t.Error("scripts/kind-egress-block.sh no longer passes KINDBLOCK_FETCH_NODE_IMAGES on as -fetch-artifacts")
	}
	action, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "node-images", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-store-only -on-demand \"$GROUP\"", "name: node-images-${{ inputs.group }}"} {
		if !strings.Contains(string(action), want) {
			t.Errorf(".github/actions/node-images/action.yml lost %q", want)
		}
	}
}
