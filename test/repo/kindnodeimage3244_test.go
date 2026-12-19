package repo

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// Main run 50421065300's on-demand node images (workloads) needed one
// registry.k8s.io image, started a throwaway kind cluster for it, and
// `kind create cluster` pulled the pinned node image (about 1 GB) from
// Docker Hub itself, for the step's whole 4 minutes (#3244). The node image
// is now stored once a run by the kind-node-image job, an earlier main
// run's copy of the same digest when there is one, and every node-images
// job loads it before any throwaway cluster and refuses to start one
// without it (docs/ci.md, "The kind node image, once a run").

// actionSteps splits the node-images action into its steps, comment lines
// dropped.
func nodeImagesActionSteps(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "node-images", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, l := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			kept = append(kept, l)
		}
	}
	return strings.Split(strings.Join(kept, "\n"), "\n    - ")[1:]
}

func TestNodeImagesJobsNeverLetKindPullTheNodeImage(t *testing.T) {
	steps := nodeImagesActionSteps(t)
	const need = "if: steps.need.outputs.missing != '0'"
	firstStore, download, load, needAt := -1, -1, -1, -1
	stores := 0
	for i, st := range steps {
		if strings.Contains(st, "kind create") || regexp.MustCompile(`docker pull[^\n]*kindest`).MatchString(st) {
			t.Errorf("the node-images action starts a cluster or pulls the node image itself:\n%s", st)
		}
		for _, line := range strings.Split(st, "\n") {
			if !strings.Contains(line, "tools/sampleimage -store-only") {
				continue
			}
			stores++
			if firstStore < 0 {
				firstStore = i
			}
			// -no-node-pull: sampleimage refuses a throwaway cluster
			// unless Docker holds the pinned node image already.
			if !strings.Contains(line, " -no-node-pull ") {
				t.Errorf("the node-images action runs tools/sampleimage -store-only without -no-node-pull, so kind may pull the node image from Docker Hub:\n  %s", strings.TrimSpace(line))
			}
		}
		switch {
		case strings.Contains(st, "-list -missing"):
			needAt = i
			if !strings.Contains(st, "id: need") || !strings.Contains(st, `-list -missing -cache "$RUNNER_TEMP/node-images"`) || strings.Contains(st, "-registry") {
				t.Errorf("the node-images action's need step does not list every image of the group the cache lacks:\n%s", st)
			}
		case strings.Contains(st, "actions/download-artifact@"):
			download = i
			for _, w := range []string{need, "name: ${{ steps.key.outputs.kind-node-image }}", "path: ${{ runner.temp }}/kind-node-image"} {
				if !strings.Contains(st, w) {
					t.Errorf("the node-images action's node image download lacks %q:\n%s", w, st)
				}
			}
		case strings.Contains(st, "kind-node-image.sh load"):
			load = i
			if !strings.Contains(st, need) || !strings.Contains(st, `.github/scripts/kind-node-image.sh load "$RUNNER_TEMP/kind-node-image"`) {
				t.Errorf("the node-images action does not load the run's kind node image when a pull step needs a cluster:\n%s", st)
			}
		case strings.Contains(st, "id: key"):
			if !strings.Contains(st, `echo "kind-node-image=$(.github/scripts/kind-node-image.sh name)"`) {
				t.Errorf("the node-images action's key step does not name the run's kind node image artifact:\n%s", st)
			}
		}
	}
	if stores < 2 {
		t.Fatalf("the node-images action runs tools/sampleimage -store-only %d time(s); want its Docker Hub and other steps", stores)
	}
	if needAt < 0 || download < 0 || load < 0 || !(needAt < download && download < load && load < firstStore) {
		t.Errorf("the node-images action finds what is missing (step %d), downloads (%d) and loads (%d) the kind node image before its first pull (%d): want them in that order",
			needAt, download, load, firstStore)
	}

	// Each workflow's node-images jobs need the kind-node-image job, run
	// whatever its result, and may read an earlier main run's artifacts.
	for _, wf := range []string{"ci.yml", nightlySQLWorkflow} {
		_, jobs := workflowJobs(t, wf)
		kn, ok := jobs["kind-node-image"]
		if !ok {
			t.Errorf("%s has no kind-node-image job", wf)
			continue
		}
		for _, w := range []string{
			"timeout-minutes: 15", "actions: read",
			`run: echo "name=$(.github/scripts/kind-node-image.sh name)" >> "$GITHUB_OUTPUT"`,
			`.github/scripts/fetch-artifact.sh --from-main "$dir" "$NAME" && .github/scripts/kind-node-image.sh check "$dir"`,
			`.github/scripts/bounded.sh -m 300 -t 2 "the kind node image ($ref)" -- docker pull -q "$ref"`,
			`go run ./tools/sampleimage -node-image -store-only -cache "$RUNNER_TEMP/kind-node-image"`,
			`.github/scripts/kind-node-image.sh check "$RUNNER_TEMP/kind-node-image"`,
			"name: ${{ steps.name.outputs.name }}",
			"retention-days: ${{ github.ref == 'refs/heads/main' && 4 || 1 }}",
		} {
			if !strings.Contains(kn, w) {
				t.Errorf("%s's kind-node-image job lacks %q", wf, w)
			}
		}
		n := 0
		for name, body := range jobs {
			if !strings.Contains(body, "uses: ./.github/actions/node-images") {
				continue
			}
			n++
			if !regexp.MustCompile(`(?m)^    needs: \[[^\]]*\bkind-node-image\b`).MatchString(body) {
				t.Errorf("%s's %s job runs the node-images action without needing kind-node-image, whose artifact it loads", wf, name)
			}
			if !strings.Contains(body, "!cancelled()") {
				t.Errorf("%s's %s job is skipped when kind-node-image fails; a group that needs no cluster needs no node image", wf, name)
			}
			if !strings.Contains(body, "actions: read") {
				t.Errorf("%s's %s job lacks actions: read, for a group's carried copy (fetch-artifact.sh --from-main)", wf, name)
			}
		}
		if n == 0 {
			t.Errorf("%s has no job that runs the node-images action", wf)
		}
		// The instance-images jobs put it in the state directory's cache,
		// checked, so prefetch does not pull it.
		ii := jobs["instance-images"]
		if !regexp.MustCompile(`(?m)^    needs: \[[^\]]*\bkind-node-image\b`).MatchString(ii) ||
			!strings.Contains(ii, `.github/scripts/kind-node-image.sh check "$RUNNER_TEMP/cb/cache"`) {
			t.Errorf("%s's instance-images job does not put the run's kind node image, checked, in its prefetch cache", wf)
		}
	}
	_, ci := workflowJobs(t, "ci.yml")
	if it := ci["integration"]; !strings.Contains(it, `.github/scripts/kind-node-image.sh load "$RUNNER_TEMP/kind-node-image"`) {
		t.Error("ci.yml's integration job does not load the run's kind node image before its clusters")
	}
}

// kind-node-image.sh names the image config.DefaultNodeImage pins, keeps it
// where tools/sampleimage -node-image and `cloudburrow prefetch` keep it,
// and refuses an archive that does not hold that digest.
func TestKindNodeImageScriptFollowsThePin(t *testing.T) {
	script := filepath.Join("..", "..", ".github", "scripts", "kind-node-image.sh")
	run := func(args ...string) (string, error) {
		var out, errb bytes.Buffer
		cmd := exec.Command("bash", append([]string{script}, args...)...)
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		return strings.TrimSpace(out.String()), err
	}
	ref, err := run("ref")
	if err != nil || ref != config.DefaultNodeImage {
		t.Fatalf("kind-node-image.sh ref = %q, %v; want %q", ref, err, config.DefaultNodeImage)
	}
	_, digest, _ := strings.Cut(config.DefaultNodeImage, "@sha256:")
	if name, _ := run("name"); name != "kind-node-image-"+digest {
		t.Errorf("kind-node-image.sh name = %q, want kind-node-image-%s", name, digest)
	}
	dir := t.TempDir()
	a := prefetch.Artifact{Kind: prefetch.HostImage, Ref: config.DefaultNodeImage}
	if got, _ := run("path", dir); got != (prefetch.Cache{Dir: dir}).Path(a) {
		t.Errorf("kind-node-image.sh path = %q; prefetch keeps the node image at %q", got, (prefetch.Cache{Dir: dir}).Path(a))
	}

	if _, err := run("check", dir); err == nil {
		t.Error("kind-node-image.sh check passed with no archive")
	}
	// An archive whose index names the pin but whose blob is not it, and
	// one whose index points at another digest.
	name := prefetch.CanonicalName(config.DefaultNodeImage)
	for what, files := range map[string][][2]string{
		"a blob that does not hash to the digest": {
			{"index.json", `{"manifests":[{"digest":"sha256:` + digest + `","annotations":{"io.containerd.image.name":"` + name + `"}}]}`},
			{"blobs/sha256/" + digest, "not the pinned index"},
		},
		"another digest": {
			{"index.json", `{"manifests":[{"digest":"sha256:` + strings.Repeat("0", 64) + `","annotations":{"io.containerd.image.name":"` + name + `"}}]}`},
			{"blobs/sha256/" + strings.Repeat("0", 64), "x"},
		},
	} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, f := range files {
			if err := tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o644, Size: int64(len(f[1]))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(f[1])); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		p := (prefetch.Cache{Dir: dir}).Path(a)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := run("check", dir); err == nil {
			t.Errorf("kind-node-image.sh check passed an archive with %s", what)
		}
	}
}
