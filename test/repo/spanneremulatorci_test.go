package repo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The patched Spanner emulator CI embeds (#2263, #2336): ci.yml's build job
// fetches the prebuilt linux/amd64 archive third_party/spanner-emulator/
// prebuilt.json pins with scripts/spanner-emulator-fetch.sh, the script
// release.yml's spanner-emulator jobs run, before make build, checks it and
// requires it. Only the script's status 3 (no build pinned for these
// patches) lets the job go on, with an error, and then the compat job fails,
// not skips, the test of it, which is off the compat-coverage never-run
// list. No workflow builds or caches the emulator for CI any more.
func TestCIEmbedsThePatchedSpannerEmulator(t *testing.T) {
	wf := filepath.Join("..", "..", ".github", "workflows")
	if _, err := os.Stat(filepath.Join(wf, "spanner-emulator.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("spanner-emulator.yml, the hours-long cache build, is still there (%v): ci.yml fetches the pinned prebuilt archive", err)
	}
	files, err := filepath.Glob(filepath.Join(wf, "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows: %v", err)
	}
	cacheKey := regexp.MustCompile(`(?m)^\s+key: .*spanner-emulator`)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if cacheKey.Match(raw) {
			t.Errorf("%s still caches a Spanner emulator build: CI and the release fetch only the pinned prebuilt archive", filepath.Base(f))
		}
	}

	_, ci := workflowJobs(t, "ci.yml")
	build := ci["build"]
	fetch := strings.Index(build, `sh scripts/spanner-emulator-fetch.sh -arch amd64 -out "$RUNNER_TEMP/spanner-emulator" || status=$?`)
	place := strings.Index(build, `cp spanner-emulator-*-linux-amd64.tar.gz "$GITHUB_WORKSPACE/internal/spannerimage/bin/"`)
	mk := strings.Index(build, "- run: make -o storage-binaries -o logging-agent-binaries build")
	if fetch < 0 || place < fetch || mk < place {
		t.Error("ci.yml's build job does not fetch the pinned Spanner emulator and put it in internal/spannerimage/bin before make build")
	}
	if fetch >= 0 && place > fetch {
		step := build[fetch:place]
		// Status 3 alone goes on, and says so as an error; any other
		// failure fails the job.
		m := regexp.MustCompile(`if \[ "\$status" = 3 \]; then\n\s+echo "::error title=Spanner emulator not pinned::[^"]*TestSpannerGraphOnThePatchedEmulator fails[^"]*spanner-emulator-publish\.yml[^"]*"\n\s+exit 0\n\s+fi\n\s+\[ "\$status" = 0 \] \|\| exit "\$status"\n`).FindString(step)
		if m == "" {
			t.Errorf("ci.yml's build job does not go on only on the fetch script's status 3, with an error naming the test and spanner-emulator-publish.yml, and fail on any other:\n%s", step)
		}
		if strings.Contains(step, "::warning") {
			t.Error("ci.yml's build job only warns about the Spanner emulator")
		}
	}
	if strings.Contains(build, "continue-on-error") {
		t.Error("ci.yml's build job has continue-on-error")
	}
	if !strings.Contains(build, "GH_TOKEN: ${{ github.token }}") {
		t.Error("ci.yml's build job gives the fetch script no GH_TOKEN for gh release download")
	}
	if !strings.Contains(build, "shasum -a 256 -c SHA256SUMS-amd64") ||
		!strings.Contains(build, "CLOUDBURROW_REQUIRE_SPANNER_BUILDS=amd64 go test -count=1 -run TestEmbeddedBuilds ./internal/spannerimage/") {
		t.Error("ci.yml's build job does not check the fetched Spanner emulator archive")
	}

	_, rel := workflowJobs(t, "release.yml")
	job := rel["spanner-emulator"]
	if !strings.Contains(job, `run: sh scripts/spanner-emulator-fetch.sh -arch "${{ matrix.arch }}" -out "$RUNNER_TEMP/spanner-emulator"`) {
		t.Error("release.yml's spanner-emulator job does not fetch with scripts/spanner-emulator-fetch.sh, failing on any status")
	}
	if strings.Contains(job, "status") || strings.Contains(job, "continue-on-error") || strings.Contains(job, "|| true") {
		t.Error("release.yml's spanner-emulator job tolerates a failed fetch")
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

// scripts/spanner-emulator-fetch.sh against a fake gh: it fetches and checks
// the pinned archive, answers 3 when no build is pinned for this checkout's
// patches (an empty sum, or another version), and 1, leaving no archive,
// when the release lacks it or its sum or contents differ from the pin.
func TestSpannerEmulatorFetch(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("bash", filepath.Join(repoRoot, "scripts", "spanner-emulator-binaries.sh"), "-version").Output()
	if err != nil {
		t.Fatalf("spanner-emulator-binaries.sh -version: %v", err)
	}
	version := strings.TrimSpace(string(out))
	tag := "spanner-emulator-" + version

	// A copy of the repository's parts the scripts read.
	root := t.TempDir()
	for _, p := range []string{"scripts/spanner-emulator-fetch.sh", "scripts/spanner-emulator-binaries.sh", "third_party/spanner-emulator/sources.json",
		".github/scripts/bounded.sh", ".github/scripts/gh-api.sh"} {
		copyFile(t, filepath.Join(repoRoot, p), filepath.Join(root, p))
	}
	patches := filepath.Join(repoRoot, "third_party", "spanner-emulator", "patches")
	if err := filepath.WalkDir(patches, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(repoRoot, p)
		copyFile(t, p, filepath.Join(root, rel))
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The releases the fake gh serves: <releases>/<tag>/<file>.
	releases := t.TempDir()
	archive := func(names ...string) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(zw)
		for _, n := range names {
			body := []byte("content of " + n)
			if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(body); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	good := archive("emulator_main", "gateway_main", "licenses.txt.gz")
	extra := archive("emulator_main", "gateway_main", "licenses.txt.gz", "other")
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	publish := func(tag, arch string, body []byte) {
		dir := filepath.Join(releases, tag)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "spanner-emulator-"+version+"-linux-"+arch+".tar.gz"), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	// With $FAKE_RELEASES/.limited, the next download says "release not
	// found", as gh did of a release that was there when the rate limit
	// refused its lookup (main run 49109352314), and rate_limit gives the
	// core resource spent until 2 s from then; otherwise none is spent.
	gh := `#!/bin/sh
if [ "$1 $2" = "api rate_limit" ]; then
  if [ -f "$FAKE_RELEASES/.reset" ]; then
    printf '{"resources":{"core":{"remaining":0,"reset":%s}}}' "$(cat "$FAKE_RELEASES/.reset")" | jq -r "$4"
  else
    printf '{"resources":{"core":{"remaining":10,"reset":0}}}' | jq -r "$4"
  fi
  exit 0
fi
# gh release download <tag> --repo <repo> --pattern <file>
[ "$1 $2" = "release download" ] || { echo "fake gh: $*" >&2; exit 2; }
echo "$*" >>"$FAKE_RELEASES/.calls"
if [ -f "$FAKE_RELEASES/.limited" ]; then
  rm -f "$FAKE_RELEASES/.limited"
  echo $(($(date +%s) + 2)) >"$FAKE_RELEASES/.reset"
  echo "release not found" >&2
  exit 1
fi
rm -f "$FAKE_RELEASES/.reset"
[ "$4 $5" = "--repo cloudburrow/cloudburrow" ] || { echo "fake gh: repo $5" >&2; exit 2; }
f="$FAKE_RELEASES/$3/$7"
[ -f "$f" ] || { echo "release not found or no asset $7" >&2; exit 1; }
cp "$f" .
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}

	pin := func(v string, sums map[string]string) {
		raw, err := json.Marshal(map[string]any{"version": v, "release": "spanner-emulator-" + v, "sha256": sums})
		if err != nil {
			t.Fatal(err)
		}
		copyBytes(t, raw, filepath.Join(root, "third_party", "spanner-emulator", "prebuilt.json"))
	}
	run := func(arch string) (int, string, string) {
		t.Helper()
		dir := t.TempDir()
		cmd := exec.Command("sh", filepath.Join(root, "scripts", "spanner-emulator-fetch.sh"), "-arch", arch, "-out", dir)
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"FAKE_RELEASES="+releases, "GITHUB_REPOSITORY=cloudburrow/cloudburrow")
		b, err := cmd.CombinedOutput()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, string(b), dir
	}
	expect := func(name, arch string, wantCode int, wantOut string) string {
		t.Helper()
		code, got, dir := run(arch)
		if code != wantCode || !strings.Contains(got, wantOut) {
			t.Errorf("%s: status %d, want %d with %q:\n%s", name, code, wantCode, wantOut, got)
		}
		if wantCode != 0 {
			if _, err := os.Stat(filepath.Join(dir, "spanner-emulator-"+version+"-linux-"+arch+".tar.gz")); err == nil {
				t.Errorf("%s: failed but left the archive behind", name)
			}
		}
		return dir
	}

	publish(tag, "amd64", good)
	publish(tag, "arm64", extra)

	pin(version, map[string]string{"amd64": "", "arm64": ""})
	expect("an empty sum", "amd64", 3, "::error title=Spanner emulator not pinned::third_party/spanner-emulator/prebuilt.json pins no SHA-256 for linux/amd64")

	pin("1.5.58-cb.000000000000", map[string]string{"amd64": sum(good), "arm64": sum(extra)})
	expect("another version's pin", "amd64", 3, "but this checkout's patches are "+version+": run spanner-emulator-publish.yml")

	pin(version, map[string]string{"amd64": sum(good), "arm64": sum(extra)})
	dir := expect("the pinned archive", "amd64", 0, "OK")
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS-amd64"))
	if err != nil || string(sums) != sum(good)+"  spanner-emulator-"+version+"-linux-amd64.tar.gz\n" {
		t.Errorf("SHA256SUMS-amd64 is %q (%v), want the pinned sum of the archive", sums, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "spanner-emulator-"+version+"-linux-amd64.tar.gz")); err != nil || !bytes.Equal(b, good) {
		t.Errorf("the fetched archive is not the release's (%v)", err)
	}
	// A "release not found" while the rate limit is spent is no answer:
	// the download is asked again after the reset, and the archive comes.
	if err := os.WriteFile(filepath.Join(releases, ".limited"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(releases, ".calls"))
	start := time.Now()
	_, limitedOut, _ := run("amd64")
	expect("the pinned archive after a rate-limited lookup", "amd64", 0, "OK")
	if calls, _ := os.ReadFile(filepath.Join(releases, ".calls")); strings.Count(string(calls), "release download") != 3 {
		t.Errorf("a rate-limited lookup then a plain fetch made %d downloads, want 2 then 1:\n%s\n%s", strings.Count(string(calls), "release download"), calls, limitedOut)
	}
	if took := time.Since(start); took < 2*time.Second || !strings.Contains(limitedOut, "waiting ") || !strings.Contains(limitedOut, "GitHub's rate limit") {
		t.Errorf("a rate-limited \"release not found\" was not waited out (%s):\n%s", took, limitedOut)
	}

	expect("an archive with more than the build", "arm64", 1, "holds emulator_main gateway_main licenses.txt.gz other, want emulator_main gateway_main licenses.txt.gz")

	pin(version, map[string]string{"amd64": strings.Repeat("0", 64), "arm64": sum(extra)})
	expect("a sum other than the pin", "amd64", 1, "::error title=Spanner emulator sum mismatch::")

	if err := os.Remove(filepath.Join(releases, tag, "spanner-emulator-"+version+"-linux-arm64.tar.gz")); err != nil {
		t.Fatal(err)
	}
	expect("an archive missing from the release", "arm64", 1, "::error title=Spanner emulator missing::spanner-emulator-"+version+"-linux-arm64.tar.gz is not in the release "+tag)

	expect("no architecture", "", 2, "-arch amd64 or -arch arm64 is required")
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	copyBytes(t, b, to)
}

func copyBytes(t *testing.T, b []byte, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o755); err != nil {
		t.Fatal(err)
	}
}
