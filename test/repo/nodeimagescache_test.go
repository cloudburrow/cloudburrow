package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The node-images action keeps each group's Docker Hub images in the
// Actions cache, keyed by their pins, so a run whose pins are unchanged
// asks Docker Hub for nothing (main run 47412096122: the postgres group's
// anonymous pulls got toomanyrequests and failed the run). A group with
// other registries' images is carried whole from main run to main run as
// an artifact named by the sha256 of its full pinned list (#3244: the
// workloads group's NFS server was pulled every run, in a cluster whose
// node image kind pulled too); the Actions cache has no room for it. The key is the
// sha256 of the group's Docker Hub images as tools/sampleimage lists them,
// every digest of components.OnDemandNodeImages and test/sampleimage that
// decides the content; a hit pulls none of them; a miss restores the
// group's newest older entry, prunes it to the pins and pulls only the new
// ones; only ci.yml on main saves; and hit or miss the parts get the group
// as the run's node-images-<group> artifact.
func TestNodeImagesAreCachedByTheirPins(t *testing.T) {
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
	action := strings.Join(kept, "\n")
	steps := map[string]string{}
	var order []string
	for _, st := range strings.Split(action, "\n    - ")[1:] {
		name := ""
		switch {
		case strings.Contains(st, "-registry docker.io -list"):
			name = "key"
		case strings.Contains(st, "fetch-artifact.sh --from-main"):
			name = "carried"
		case strings.Contains(st, "actions/cache/restore@"):
			name = "restore"
		case strings.Contains(st, "-list -missing"):
			name = "need"
		case strings.Contains(st, "actions/download-artifact@"):
			name = "download"
		case strings.Contains(st, "kind-node-image.sh load"):
			name = "load"
		case strings.Contains(st, "-store-only -prune") && strings.Contains(st, "-registry docker.io"):
			name = "hub"
		case strings.Contains(st, "actions/cache/save@"):
			name = "save"
		case strings.Contains(st, "go run ./tools/sampleimage -store-only -no-node-pull -on-demand"):
			name = "other"
		case strings.Contains(st, "actions/upload-artifact@") && strings.Contains(st, "steps.key.outputs.carried"):
			name = "carry"
		case strings.Contains(st, "actions/upload-artifact@"):
			name = "upload"
		}
		if name != "" {
			steps[name] = st
			order = append(order, name)
		}
	}
	want := []string{"key", "carried", "restore", "need", "download", "load", "hub", "save", "other", "upload", "carry"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("the node-images action's steps are %v; want %v in that order", order, want)
	}

	// The key: the group's Docker Hub images by digest, hashed whole; the
	// version prefix changes with the archives' format.
	key := steps["key"]
	for _, w := range []string{
		"id: key",
		`go run ./tools/sampleimage -on-demand "$GROUP" -registry docker.io -list > "$RUNNER_TEMP/node-images-hub.txt"`,
		`echo "prefix=node-images-v1-$GROUP-$RUNNER_OS-$RUNNER_ARCH-"`,
		`echo "key=node-images-v1-$GROUP-$RUNNER_OS-$RUNNER_ARCH-$(sha256sum < "$RUNNER_TEMP/node-images-hub.txt" | cut -c1-64)"`,
		`echo "count=`,
		// The full pinned list, every registry's, names the carried copy.
		`go run ./tools/sampleimage -on-demand "$GROUP" -list > "$RUNNER_TEMP/node-images-all.txt"`,
		`echo "carried=node-images-main-$GROUP-$RUNNER_OS-$RUNNER_ARCH-$(sha256sum < "$RUNNER_TEMP/node-images-all.txt" | cut -c1-64)"`,
		`echo "others=`,
	} {
		if !strings.Contains(key, w) {
			t.Errorf("the node-images action's key step lacks %q:\n%s", w, key)
		}
	}
	const path = "path: ${{ runner.temp }}/node-images\n"
	const some = "steps.key.outputs.count != '0'"
	// A group with other registries' images first takes main's copy of
	// the whole group, under its full pinned list (#3244).
	carried := steps["carried"]
	for _, w := range []string{"id: carried", "steps.key.outputs.others != '0'", "GH_TOKEN: ${{ github.token }}", "NAME: ${{ steps.key.outputs.carried }}",
		`.github/scripts/fetch-artifact.sh --from-main "$RUNNER_TEMP/node-images" "$NAME"`, `echo "found=true" >> "$GITHUB_OUTPUT"`} {
		if !strings.Contains(carried, w) {
			t.Errorf("the node-images action's carried step lacks %q:\n%s", w, carried)
		}
	}
	restore := steps["restore"]
	for _, w := range []string{"id: cache", path, "key: ${{ steps.key.outputs.key }}", "restore-keys: ${{ steps.key.outputs.prefix }}", some} {
		if !strings.Contains(restore, w) {
			t.Errorf("the node-images action's restore lacks %q:\n%s", w, restore)
		}
	}
	// A restored older entry is pruned to the pins, and the misses pulled.
	hub := steps["hub"]
	for _, w := range []string{"id: hub", some, `-on-demand "$GROUP" -registry docker.io -cache "$RUNNER_TEMP/node-images"`} {
		if !strings.Contains(hub, w) {
			t.Errorf("the node-images action's Docker Hub step lacks %q:\n%s", w, hub)
		}
	}
	// Saved only when the caller asks (ci.yml on main), on a miss, after
	// the Docker Hub images are all there, under the key it missed, and
	// before the other registries' images join the directory.
	save := steps["save"]
	for _, w := range []string{
		"inputs.save == 'true'", some, "steps.cache.outputs.cache-hit != 'true'", "steps.hub.outcome == 'success'",
		"steps.carried.outputs.found != 'true'", path, "key: ${{ steps.key.outputs.key }}",
	} {
		if !strings.Contains(save, w) {
			t.Errorf("the node-images action's save lacks %q:\n%s", w, save)
		}
	}
	// The whole group goes to the next main runs, from main only, once per
	// full pinned list, and only after its other images are all there.
	carry := steps["carry"]
	for _, w := range []string{
		"inputs.save == 'true'", "steps.key.outputs.others != '0'", "steps.carried.outputs.found != 'true'", "steps.other.outcome == 'success'",
		"name: ${{ steps.key.outputs.carried }}", path, "retention-days: 4",
	} {
		if !strings.Contains(carry, w) {
			t.Errorf("the node-images action's carry lacks %q:\n%s", w, carry)
		}
	}
	if !regexp.MustCompile(`(?m)^  save:\n(?:    [^\n]*\n)*?    default: "false"$`).MatchString(action) {
		t.Error("the node-images action's save input does not default to false")
	}
	up := steps["upload"]
	if strings.Contains(up, "if:") || !strings.Contains(up, "name: node-images-${{ inputs.group }}") || !strings.Contains(up, path) {
		t.Errorf("the node-images action does not upload the whole group, restored or pulled, as node-images-<group>:\n%s", up)
	}

	// The two pulls fit the job's 15 minutes with its setup and upload.
	var total time.Duration
	for _, name := range []string{"hub", "other"} {
		m := regexp.MustCompile(`-timeout (\S+)`).FindStringSubmatch(steps[name])
		if m == nil {
			t.Fatalf("the node-images action's %s step has no -timeout", name)
		}
		d, err := time.ParseDuration(m[1])
		if err != nil {
			t.Fatal(err)
		}
		total += d
	}
	if total > 12*time.Minute {
		t.Errorf("the node-images action's pulls may take %s, leaving its 15-minute job under 3 minutes", total)
	}

	// ci.yml saves from main only; the nightly never saves.
	_, ci := workflowJobs(t, "ci.yml")
	if !strings.Contains(ci["node-images"], "uses: ./.github/actions/node-images\n        with:\n          group: ${{ matrix.group }}\n          save: ${{ github.ref == 'refs/heads/main' }}\n") {
		t.Errorf("ci.yml's node-images job does not pass save: ${{ github.ref == 'refs/heads/main' }}:\n%s", ci["node-images"])
	}
	_, nightly := workflowJobs(t, nightlySQLWorkflow)
	if j := nightly["node-images"]; !strings.Contains(j, "uses: ./.github/actions/node-images") || strings.Contains(j, "save:") {
		t.Errorf("%s's node-images job saves the cache (or no longer uses the action); only ci.yml's saves", nightlySQLWorkflow)
	}
}
