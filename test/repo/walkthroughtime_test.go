package repo

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/terminal"
)

// shardFunc is one function of scripts/remote-compute-shard.sh, from its
// "name() {" line to its closing "}".
func shardFunc(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "remote-compute-shard.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, "\n"+name+"() {\n")
	if i < 0 {
		t.Fatalf("remote-compute-shard.sh has no %s()", name)
	}
	s = s[i+1:]
	j := strings.Index(s, "\n}\n")
	if j < 0 {
		t.Fatalf("remote-compute-shard.sh's %s() has no end", name)
	}
	return s[:j+3]
}

// runShardFunc runs body in bash with the named function of
// remote-compute-shard.sh defined, and root set to the repository, as the
// script runs it.
func runShardFunc(t *testing.T, name, body string) (string, error) {
	t.Helper()
	script := "set -euo pipefail\nroot=" + strconv.Quote(repoRoot(t)) + "\n" + shardFunc(t, name) + body + "\n"
	out, err := exec.Command("bash", "-c", script).CombinedOutput()
	return string(out), err
}

// TestWalkThroughInstanceCacheLeavesOutTheTerminalImage: the walk-through
// instance's offline cache is the shared one (WALK_CACHE) less the console
// terminal's image, which up imports into the node in the background
// whenever its cache has it, and which each of the walk-through's moves
// then carried (about 4 GB in the node): its first move took 4.5 to 7.5
// minutes against 3 before, and remotehosts 2/6 to 4/6 ran out of their
// parts' time (main runs 49052439799 to 49089741994). The rest of the cache
// is there, linked, not copied; the shared cache is left as it was; and a
// phase run again in the same directory makes the cache afresh.
func TestWalkThroughInstanceCacheLeavesOutTheTerminalImage(t *testing.T) {
	src := filepath.Join(t.TempDir(), "cache")
	c := prefetch.Cache{Dir: src, Arch: "amd64"}
	term := c.Path(prefetch.TerminalArtifact(terminal.Image))
	// The pubsub backend's Cloud SDK image is another digest of the same
	// repository: it stays.
	other := c.Path(prefetch.Artifact{Kind: prefetch.NodeImage, Ref: "gcr.io/google.com/cloudsdktool/google-cloud-cli@sha256:3294e8a543de846703594a8a89bfe009e0e9ffbdd2e495d00133f3de14cabcc0"})
	node := c.Path(prefetch.Artifact{Kind: prefetch.HostImage, Ref: "kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed"})
	manifest := filepath.Join(src, "manifests", "0123456789ab-serving-core.yaml")
	for _, f := range []string{term, other, node, manifest} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(filepath.Base(f)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dst := filepath.Join(t.TempDir(), "walk-state", "cache")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	// What the script left before: cache/ a link to the shared cache.
	if err := os.Symlink(src, dst); err != nil {
		t.Fatal(err)
	}
	check := func(run string) {
		t.Helper()
		out, err := runShardFunc(t, "walk_cache", fmt.Sprintf("walk_cache %q %q", src, dst))
		if err != nil {
			t.Fatalf("%s: walk_cache: %v\n%s", run, err, out)
		}
		if !strings.Contains(out, "leaves out the console terminal image") {
			t.Errorf("%s: walk_cache does not say it left the terminal image out: %q", run, out)
		}
		if fi, err := os.Lstat(dst); err != nil || !fi.IsDir() {
			t.Fatalf("%s: the instance's cache is not a directory of its own: %v", run, err)
		}
		dc := prefetch.Cache{Dir: dst, Arch: "amd64"}
		if dc.Has(prefetch.TerminalArtifact(terminal.Image)) {
			t.Errorf("%s: the instance's cache has the console terminal image", run)
		}
		for _, f := range []string{other, node, manifest} {
			rel, _ := filepath.Rel(src, f)
			b, err := os.ReadFile(filepath.Join(dst, rel))
			if err != nil || string(b) != filepath.Base(f) {
				t.Errorf("%s: the instance's cache lacks %s: %v", run, rel, err)
			}
		}
		for _, f := range []string{term, other, node, manifest} {
			if _, err := os.Stat(f); err != nil {
				t.Errorf("%s: the shared cache lost %s: %v", run, f, err)
			}
		}
	}
	check("first run")
	// A run again in the same directory: an earlier run's file there goes.
	stale := filepath.Join(dst, "images", "linux-amd64", "stale.tar")
	if err := os.WriteFile(stale, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	check("second run")
	if _, err := os.Stat(stale); err == nil {
		t.Error("an earlier run's file is still in the instance's cache")
	}
}

// TestWalkThroughTimeoutIsTakenOnceItsInstanceIsUp: each walk-through
// phase's go test -timeout is what is left of the part's deadline
// (WALK_DEADLINE) once its instance is up, less 60 s for its checks and
// cleanup (24 s in main run 49123174743; 90 s cut its move short). ci.yml took it (WALK_TIMEOUT=$(left)) before the phase's
// prefetch, up and sample images, 2 to 3 minutes, so the test's own end,
// which names the move's steps, came after the step's deadline and the
// watchdog stopped the phase instead (main run 49089741994, remotehosts
// 2/6 to 4/6). With under 60 s left the phase fails without starting it.
func TestWalkThroughTimeoutIsTakenOnceItsInstanceIsUp(t *testing.T) {
	now := time.Now().Unix()
	out, err := runShardFunc(t, "walk_timeout", fmt.Sprintf("walk_timeout %d", now+400))
	if err != nil {
		t.Fatalf("walk_timeout: %v\n%s", err, out)
	}
	s, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(out), "s"))
	if err != nil || s < 330 || s > 340 {
		t.Errorf("walk_timeout 400 s before the deadline = %q, want about 340s", out)
	}
	if out, err := runShardFunc(t, "walk_timeout", fmt.Sprintf("walk_timeout %d", now+110)); err == nil {
		t.Errorf("walk_timeout 110 s before the deadline = %q, want a failure (under 60 s for the test)", out)
	}

	b, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "remote-compute-shard.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)
	walk := script[strings.Index(script, "  walkthrough)\n"):]
	walk = walk[:strings.Index(walk, "\n  cleanup)\n")]
	i, j, k := strings.Index(walk, `"$cli" up --detach`), strings.Index(walk, "go run ./tools/sampleimage"), strings.Index(walk, `timeout=$(walk_timeout "$WALK_DEADLINE")`)
	if i < 0 || j < 0 || k < 0 || k < i || k < j {
		t.Error("the walk-through does not take its test's timeout from WALK_DEADLINE after up and the sample images")
	}
	if strings.Contains(walk, "${WALK_TIMEOUT:-120m}\" -test") || strings.Contains(walk, "-timeout \"${WALK_TIMEOUT") {
		t.Error("the walk-through's test still runs with WALK_TIMEOUT rather than the timeout it takes")
	}
	ci := readWorkflow(t, "ci.yml")
	if strings.Contains(ci, "WALK_TIMEOUT=") || !strings.Contains(ci, "WALK_DEADLINE=${PART_DEADLINE:-$JOB_DEADLINE}") {
		t.Error("ci.yml's walk-through phases do not pass the part's deadline as WALK_DEADLINE")
	}
}

// TestWalkThroughCarriesAServiceOnACloudRunInstance: the phase that
// carries a Cloud Run service across clouds runs on an instance that
// serves Cloud Run alone (#2958). With the default services, each of its
// two moves carried their images in the node's volume (2.3 GiB, the
// Pub/Sub backend's Cloud SDK image the largest) at about two minutes a
// copy, and the phase ran past its part's 15 minutes (main runs
// 49135698956, 49301631734 and 49362052346). The phase's prefetch and up
// both take the services; the other phases keep up's default services, so
// TestByocWalkThroughMovesAcrossClouds still carries a default instance
// from one VM to the other.
func TestWalkThroughCarriesAServiceOnACloudRunInstance(t *testing.T) {
	for test, want := range map[string]string{
		"TestByocWalkThroughCarriesAServiceAcrossClouds": "--services " + string(config.ServiceRun),
		"TestByocFirstRunWalkThrough":                    "",
		"TestByocWalkThroughMovesAcrossClouds":           "",
		"TestByocWalkThroughOnTheAzureVM":                "",
	} {
		out, err := runShardFunc(t, "walk_up_flags", fmt.Sprintf("walk_up_flags %q", test))
		if err != nil {
			t.Fatalf("walk_up_flags %s: %v\n%s", test, err, out)
		}
		if got := strings.TrimSpace(out); got != want {
			t.Errorf("walk_up_flags %s = %q, want %q", test, got, want)
		}
	}
	// The services are known to the CLI.
	cfg := config.Default()
	cfg.Services = []config.Service{config.ServiceRun}
	if err := cfg.Validate(); err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			if strings.Contains(line, "services") {
				t.Errorf("up --services %s is refused: %s", config.ServiceRun, line)
			}
		}
	}

	b, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "remote-compute-shard.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)
	walk := script[strings.Index(script, "  walkthrough)\n"):]
	walk = walk[:strings.Index(walk, "\n  cleanup)\n")]
	if !strings.Contains(walk, `read -r -a WALK_SERVICES <<< "$(walk_up_flags "$test")"`) {
		t.Error("the walk-through does not take its instance's services from walk_up_flags")
	}
	const services = `${WALK_SERVICES[@]+"${WALK_SERVICES[@]}"}`
	for _, cmd := range []string{`"$cli" prefetch --name`, `"$cli" up --detach`} {
		i := strings.Index(walk, cmd)
		if i < 0 {
			t.Fatalf("the walk-through has no %s", cmd)
		}
		line := walk[i:]
		line = line[:strings.Index(line, "\n")]
		if !strings.Contains(line, services) {
			t.Errorf("the walk-through's %s does not pass the phase's services: %s", cmd, line)
		}
	}
}
