package repo

import (
	"regexp"
	"strings"
	"testing"
)

// The patched Spanner emulator CI embeds (#2263): spanner-emulator.yml and
// release.yml save its linux/amd64 build under one cache key and path, and
// ci.yml's build job restores exactly those before make build, checks the
// archive and requires it; the compat job then fails, not skips, the test of
// it, which is off the compat-coverage never-run list.
func TestCIEmbedsThePatchedSpannerEmulator(t *testing.T) {
	const (
		path = "path: ${{ runner.temp }}/spanner-emulator-linux-amd64\n"
		key  = "key: spanner-emulator-linux-amd64-${{ hashFiles('third_party/spanner-emulator/sources.json', " +
			"'third_party/spanner-emulator/Dockerfile.tail', 'third_party/spanner-emulator/patches/**', " +
			"'scripts/spanner-emulator-binaries.sh') }}\n"
	)
	// Each cache step's path and key, in the order the job has them.
	caches := func(body, action string) [][2]string {
		var got [][2]string
		re := regexp.MustCompile(`uses: actions/cache/` + action + `@[0-9a-f]{40} # v[0-9.]+\n\s+with:\n((?:\s+[a-z-]+: .*\n)+)`)
		for _, m := range re.FindAllStringSubmatch(body, -1) {
			var p, k string
			for _, line := range strings.Split(m[1], "\n") {
				line = strings.TrimSpace(line)
				switch {
				case strings.HasPrefix(line, "path: "):
					p = line + "\n"
				case strings.HasPrefix(line, "key: "):
					k = line + "\n"
				}
			}
			if strings.Contains(k, "spanner-emulator") {
				got = append(got, [2]string{p, k})
			}
		}
		return got
	}
	check := func(where string, got [][2]string) {
		t.Helper()
		if len(got) != 1 {
			t.Errorf("%s has %d Spanner emulator cache steps, want 1", where, len(got))
			return
		}
		if got[0][0] != path || got[0][1] != key {
			t.Errorf("%s caches %q under %q, want %q under %q", where, got[0][0], got[0][1], path, key)
		}
	}

	_, sp := workflowJobs(t, "spanner-emulator.yml")
	check("spanner-emulator.yml's restore", caches(sp["emulator"], "restore"))
	check("spanner-emulator.yml's save", caches(sp["emulator"], "save"))
	if !strings.Contains(sp["emulator"], `bash scripts/spanner-emulator-binaries.sh -arch amd64 -out "$RUNNER_TEMP/spanner-emulator-linux-amd64"`) {
		t.Error("spanner-emulator.yml does not build the amd64 archive into the cached path")
	}
	_, rel := workflowJobs(t, "release.yml")
	check("release.yml's spanner-emulator save", caches(rel["spanner-emulator"], "save"))

	_, ci := workflowJobs(t, "ci.yml")
	build := ci["build"]
	check("ci.yml's build restore", caches(build, "restore"))
	restore := strings.Index(build, "spanner-emulator-linux-amd64")
	place := strings.Index(build, `cp spanner-emulator-*-linux-amd64.tar.gz "$GITHUB_WORKSPACE/internal/spannerimage/bin/"`)
	mk := strings.Index(build, "- run: make build")
	if restore < 0 || place < restore || mk < place {
		t.Error("ci.yml's build job does not restore the Spanner emulator and put it in internal/spannerimage/bin before make build")
	}
	if !strings.Contains(build, "shasum -a 256 -c SHA256SUMS-amd64") ||
		!strings.Contains(build, "CLOUDBURROW_REQUIRE_SPANNER_BUILDS=amd64 go test -count=1 -run TestEmbeddedBuilds ./internal/spannerimage/") {
		t.Error("ci.yml's build job does not check the restored Spanner emulator archive")
	}
	if !strings.Contains(ci["compat"], `CLOUDBURROW_REQUIRE_PATCHED_SPANNER: "1"`) {
		t.Error("ci.yml's compat job does not set CLOUDBURROW_REQUIRE_PATCHED_SPANNER, so the patched-emulator test can skip")
	}
	m := regexp.MustCompile(`(?m)^\s+never='([^']*)'`).FindStringSubmatch(ci["compat-coverage"])
	if m == nil {
		t.Fatal("ci.yml's compat-coverage has no never-run list")
	}
	if strings.Contains(m[1], "SpannerGraphOnThePatchedEmulator") {
		t.Error("TestSpannerGraphOnThePatchedEmulator is still on compat-coverage's never-run list")
	}
}
