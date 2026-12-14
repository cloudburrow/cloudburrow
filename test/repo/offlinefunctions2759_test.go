package repo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOfflineWorkflowDeploysFunctionsOnAMD64_2759 (#2759): Go, Node.js and
// Python functions built from source and deployed under `up --offline` are
// proven only on amd64 nodes (Google's builder makes linux/amd64 images
// alone), which the maintainers' arm64 hosts do not have. offline.yml's
// functions job proves it every night on amd64 runners; this keeps the job,
// and each of its checks, from dropping out unnoticed.
func TestOfflineWorkflowDeploysFunctionsOnAMD64_2759(t *testing.T) {
	on, jobs := workflowJobs(t, "offline.yml")
	body, ok := jobs["functions"]
	if !ok {
		t.Fatal("offline.yml has no functions job")
	}
	for _, w := range []string{
		"runs-on: ubuntu-latest",
		"needs: [cli, compat-binary]",
		// Prefetched with the buildpacks group, then offline behind the
		// block, with no cache of the block's own.
		`./bin/cloudburrow prefetch "${CB[@]}" --on-demand=buildpacks`,
		`scripts/kind-egress-block.sh start "$RUNNER_TEMP/kindblock" cloudburrow-ci` + "\n",
		`./bin/cloudburrow up --offline --detach`,
		// The nodes are amd64, so the test deploys rather than only builds.
		`grep -vqx amd64 arch.txt`,
		// The test, gated, and every language required to pass deployed.
		`CLOUDBURROW_TEST_FUNCTIONS=1 test_bin "$COMPAT_TEST" test/compat`,
		`-run '^TestFunctionsSubmitBuildRuntimes2696$'`,
		"TestFunctionsSubmitBuildRuntimes2696/go TestFunctionsSubmitBuildRuntimes2696/nodejs TestFunctionsSubmitBuildRuntimes2696/python",
		`grep -q 'built; not deployed' functions.log`,
		// Docker pulled nothing from off the machine.
		`docker events --filter type=image`,
		`grep -vE '^pull (127\.0\.0\.1|localhost):[0-9]+/'`,
		// The block's check, with nothing tried off the machine.
		`scripts/kind-egress-block.sh check "$RUNNER_TEMP/kindblock" cloudburrow-ci | tee kindblock-check.log`,
		`grep -E '^(GOOGLE|BLOCKED|LOCALNAME|UNPREFETCHED) ' kindblock-check.log || grep -F registry.k8s.io kindblock-check.log`,
	} {
		if !strings.Contains(body, w) {
			t.Errorf("offline.yml's functions job does not contain %q", w)
		}
	}
	// No image cache handed to the block: everything comes from up's own
	// offline cache.
	if strings.Contains(body, "kind-egress-block.sh start \"$RUNNER_TEMP/kindblock\" cloudburrow-ci \"") {
		t.Error("offline.yml's functions job gives the egress block an image cache; offline, the nodes must get every image from up's cache")
	}
	// Nightly: offline.yml's schedule runs it on main.
	if !strings.Contains(on, "schedule:") {
		t.Error("offline.yml no longer runs on a schedule, so nothing proves the offline amd64 deploys")
	}
	// The test still deploys where the nodes run the builder's platform.
	raw, err := os.ReadFile(filepath.Join("..", "..", "test", "compat", "runbuildsruntimes2696_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, lang := range []string{`"go"`, `"nodejs"`, `"python"`} {
		if !strings.Contains(src, lang) {
			t.Errorf("TestFunctionsSubmitBuildRuntimes2696 no longer builds %s", lang)
		}
	}
	if !strings.Contains(src, "svc := deployFunction(ctx, t, h, rc, id, imageURI)") || !strings.Contains(src, `t.Logf("built; not deployed:`) {
		t.Error("buildRuntimeSource no longer deploys on the builder's platform, or no longer logs \"built; not deployed\" elsewhere, which offline.yml's functions job relies on")
	}
}
