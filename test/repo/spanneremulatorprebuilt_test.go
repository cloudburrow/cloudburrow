package repo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/spannerimage"
)

// The release embeds a prebuilt, pinned Spanner emulator (#2332):
// spanner-emulator-publish.yml builds it once per version and publishes it
// as the release spanner-emulator-<version>; release.yml only downloads the
// archive prebuilt.json names, checks the pinned SHA-256 and the version,
// and never builds it, within 15 minutes.
func TestReleaseFetchesThePinnedSpannerEmulator(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "third_party", "spanner-emulator", "prebuilt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pin struct {
		Version string            `json:"version"`
		Release string            `json:"release"`
		SHA256  map[string]string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &pin); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^` + regexp.QuoteMeta(spannerimage.Upstream) + `-cb\.[0-9a-f]{12}$`).MatchString(pin.Version) {
		t.Errorf("prebuilt.json pins version %q, want %s-cb.<patch hash>", pin.Version, spannerimage.Upstream)
	}
	if pin.Release != "spanner-emulator-"+pin.Version {
		t.Errorf("prebuilt.json names the release %q, want spanner-emulator-%s", pin.Release, pin.Version)
	}
	for _, arch := range spannerimage.Arches {
		sum, ok := pin.SHA256[arch]
		if !ok || (sum != "" && !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(sum)) {
			t.Errorf("prebuilt.json's sha256.%s is %q, want a SHA-256 (or empty, none pinned yet)", arch, sum)
		}
	}
	if len(pin.SHA256) != len(spannerimage.Arches) {
		t.Errorf("prebuilt.json pins %d architectures, want %v", len(pin.SHA256), spannerimage.Arches)
	}

	_, rel := workflowJobs(t, "release.yml")
	job := rel["spanner-emulator"]
	// The job runs scripts/spanner-emulator-fetch.sh, which ci.yml's build
	// job runs too (#2336); the checks are the script's.
	if !strings.Contains(job, `sh scripts/spanner-emulator-fetch.sh -arch "${{ matrix.arch }}" -out "$RUNNER_TEMP/spanner-emulator"`) ||
		!strings.Contains(job, "name: spanner-emulator-linux-${{ matrix.arch }}") {
		t.Error("release.yml's spanner-emulator job does not fetch each architecture with scripts/spanner-emulator-fetch.sh and hand it on")
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "spanner-emulator-fetch.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"third_party/spanner-emulator/prebuilt.json",
		`"$root/scripts/spanner-emulator-binaries.sh" -version`,
		// The release's plain download URL, not gh and the REST API
		// (main run 49198198654; restapibudget_test.go).
		`/releases/download/$tag/$archive`,
		`sha256 -c "SHA256SUMS-$arch"`,
	} {
		if !strings.Contains(string(script), want) {
			t.Errorf("scripts/spanner-emulator-fetch.sh lacks %q", want)
		}
	}
	for _, bad := range []string{"spanner-emulator-binaries.sh -arch", `spanner-emulator-binaries.sh" -arch`, "docker buildx", "actions/cache", "continue-on-error"} {
		if strings.Contains(job, bad) || strings.Contains(string(script), bad) {
			t.Errorf("release.yml's spanner-emulator job or its script has %q: it must only download and check the pinned build", bad)
		}
	}
	m := regexp.MustCompile(`(?m)^    timeout-minutes: (\d+)$`).FindStringSubmatch(job)
	if m == nil {
		t.Fatal("release.yml's spanner-emulator job has no timeout-minutes")
	}
	if n, _ := strconv.Atoi(m[1]); n > 15 {
		t.Errorf("release.yml's spanner-emulator job may run %d minutes, want 15 or less", n)
	}
	// The build jobs still check every archive against its sum and the
	// patches checked out.
	if !strings.Contains(rel["build"], "CLOUDBURROW_REQUIRE_SPANNER_BUILDS=1 go test -count=1 -run TestEmbeddedBuilds ./internal/spannerimage/") {
		t.Error("release.yml's build job no longer checks the embedded Spanner emulator archives")
	}

	on, pub := workflowJobs(t, "spanner-emulator-publish.yml")
	if strings.TrimSpace(on) != "workflow_dispatch:" {
		t.Errorf("spanner-emulator-publish.yml runs on %q, want workflow_dispatch only", on)
	}
	if !strings.Contains(pub["build"], `bash scripts/spanner-emulator-binaries.sh -arch "${{ matrix.arch }}"`) {
		t.Error("spanner-emulator-publish.yml does not build each architecture with scripts/spanner-emulator-binaries.sh")
	}
	for _, want := range []string{`gh release create "$TAG"`, "--prerelease --latest=false", "SHA256SUMS prebuilt.json", "LICENSES-spanner-emulator-linux-amd64.txt"} {
		if !strings.Contains(pub["publish"], want) {
			t.Errorf("spanner-emulator-publish.yml's publish job lacks %q", want)
		}
	}
	if !strings.Contains(pub["plan"], "a published build is never replaced") {
		t.Error("spanner-emulator-publish.yml does not refuse a version already published")
	}
}
