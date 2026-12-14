package repo

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/spannerimage"
)

// make build fetches the pinned patched Spanner emulator, or fails naming
// the command that does (#2392): a build without it ran Google's stock
// emulator, silently. make build-onnx and make install do the same; in
// GitHub Actions the default is optional, since ci.yml's build job and
// release.yml put the archive in place themselves (and check it), and the
// other workflows' instances run without it.
func TestMakeBuildEnsuresTheSpannerEmulator(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	mk := string(raw)
	for _, target := range []string{"build", "build-onnx", "install"} {
		m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(target) + `:([^\n]*)$`).FindStringSubmatch(mk)
		if m == nil || !strings.Contains(" "+m[1]+" ", " spanner-emulator ") {
			t.Errorf("make %s does not depend on spanner-emulator: %q", target, m)
		}
	}
	for _, want := range []string{
		"SPANNER_EMULATOR ?= $(if $(GITHUB_ACTIONS),optional,fetch)",
		"SPANNER_REPO     ?= cloudburrow/cloudburrow",
		"\tsh scripts/spanner-emulator-ensure.sh -arch \"$(SPANNER_ARCH)\" -mode $(SPANNER_EMULATOR) -repo $(SPANNER_REPO)\n",
	} {
		if !strings.Contains(mk, want) {
			t.Errorf("the Makefile lacks %q", want)
		}
	}
	// What make runs, by mode: fetch on a developer's machine, optional
	// in GitHub Actions or when asked.
	if _, err := exec.LookPath("make"); err == nil {
		for _, c := range []struct {
			env  []string
			args []string
			mode string
		}{
			{env: []string{"GITHUB_ACTIONS="}, mode: "fetch"},
			{env: []string{"GITHUB_ACTIONS=true"}, mode: "optional"},
			{env: []string{"GITHUB_ACTIONS="}, args: []string{"SPANNER_EMULATOR=optional"}, mode: "optional"},
		} {
			// --no-print-directory: under an outer make (CI's unit-test
			// parts) a nested make prints "Entering directory" lines.
			cmd := exec.Command("make", append([]string{"--no-print-directory", "-n", "spanner-emulator", "SPANNER_ARCH=arm64"}, c.args...)...)
			cmd.Dir = filepath.Join("..", "..")
			cmd.Env = append(os.Environ(), c.env...)
			out, err := cmd.CombinedOutput()
			want := `sh scripts/spanner-emulator-ensure.sh -arch "arm64" -mode ` + c.mode + " -repo cloudburrow/cloudburrow"
			if err != nil || strings.TrimSpace(string(out)) != want {
				t.Errorf("%v make -n spanner-emulator %v = %v\n%s\nwant %s", c.env, c.args, err, out, want)
			}
		}
	}

	// ci.yml's build job puts the pinned amd64 archive in place, checked,
	// before its make build, as it did before #2392.
	_, ci := workflowJobs(t, "ci.yml")
	build := ci["build"]
	fetch := strings.Index(build, `sh scripts/spanner-emulator-fetch.sh -arch amd64 -out "$RUNNER_TEMP/spanner-emulator"`)
	if fetch < 0 || !strings.Contains(build, "CLOUDBURROW_REQUIRE_SPANNER_BUILDS=amd64 go test") ||
		strings.Index(build, "- run: make -o storage-binaries -o logging-agent-binaries build") < fetch {
		t.Error("ci.yml's build job no longer fetches and checks the Spanner emulator before make build")
	}
}

// ensure runs scripts/spanner-emulator-ensure.sh with a gh on PATH that
// fails every call, and the release downloads pointed at a closed local
// port (SPANNER_RELEASE_BASE), so no test reaches GitHub.
func ensure(t *testing.T, out string, args ...string) (string, int) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho \"gh: offline in tests\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{filepath.Join("..", "..", "scripts", "spanner-emulator-ensure.sh"), "-out", out}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GITHUB_REPOSITORY=",
		"SPANNER_RELEASE_BASE=http://127.0.0.1:1")
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return b.String(), ee.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.String(), 0
}

// The script make build runs: an archive in place is used; without one,
// -mode fetch runs the fetch script and, when it fails, exits 1 with the
// exact fetch command and how to build without it, and -mode optional
// warns with the same command and goes on.
func TestSpannerEmulatorEnsure(t *testing.T) {
	name := "spanner-emulator-" + spannerimage.Version + "-linux-arm64.tar.gz"
	fetch := "sh scripts/spanner-emulator-fetch.sh -arch arm64 -repo cloudburrow/cloudburrow"

	present := t.TempDir()
	if err := os.WriteFile(filepath.Join(present, name), []byte("archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := ensure(t, present, "-arch", "arm64", "-mode", "fetch"); code != 0 ||
		!strings.Contains(out, "embedding the patched Spanner emulator "+spannerimage.Version+" (linux/arm64, internal/spannerimage/bin/"+name+")") {
		t.Errorf("in place: exit %d\n%s", code, out)
	}

	missing := t.TempDir()
	out, code := ensure(t, missing, "-arch", "arm64", "-mode", "fetch")
	if code != 1 {
		t.Errorf("missing, fetch failing: exit %d, want 1\n%s", code, out)
	}
	for _, want := range []string{"error: make build: the patched Spanner emulator internal/spannerimage/bin/" + name,
		"fetching it failed", "    " + fetch + "\n", "make build SPANNER_EMULATOR=optional", "make spanner-binaries"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing, fetch failing: the output lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(missing, name)); err == nil {
		t.Error("a failed fetch left an archive behind")
	}

	out, code = ensure(t, missing, "-arch", "arm64", "-mode", "optional")
	if code != 0 || !strings.Contains(out, "warning: spanner: internal/spannerimage/bin/"+name+" is not in place") ||
		!strings.Contains(out, "Google's stock emulator") || !strings.Contains(out, "    "+fetch+"\n") {
		t.Errorf("missing, optional: exit %d\n%s", code, out)
	}

	if out, code := ensure(t, missing, "-arch", "arm64", "-mode", "maybe"); code != 2 {
		t.Errorf("a bad mode: exit %d\n%s", code, out)
	}
}
