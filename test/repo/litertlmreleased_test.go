package repo

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// releasedImage is one row of deploy/litert-lm/released-images.tsv: a
// release tag, the index digest of the litert-lm image it published (or
// "none"), the manifest of that image's Debian packages, and a note.
type releasedImage struct {
	tag, digest, manifest, note string
	line                        int
}

func readReleasedImages(t *testing.T) []releasedImage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "litert-lm", "released-images.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []releasedImage
	for i, l := range strings.Split(string(raw), "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) != 4 {
			t.Errorf("released-images.tsv line %d has %d columns, want 4: %q", i+1, len(f), l)
			continue
		}
		rows = append(rows, releasedImage{f[0], f[1], f[2], f[3], i + 1})
	}
	if len(rows) == 0 {
		t.Fatal("released-images.tsv lists no release")
	}
	return rows
}

// minorOf returns y of a v0.y.0 tag, or -1.
func minorOf(tag string) int {
	m := regexp.MustCompile(`^v0\.(\d+)\.0$`).FindStringSubmatch(tag)
	if m == nil {
		return -1
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// TestReleasedLiteRTLMImagesHaveSourceRecords: every litert-lm image released
// on the trixie-slim base, before the distroless one (#2742), is recorded in
// deploy/litert-lm/released-images.tsv with its digest and the manifest of
// its Debian packages, so litert-lm-released-sources.yml can publish its
// corresponding source. The record must run from v0.1.0 to the last release
// NOTICE says was built on the old base, with no release missing (each
// CHANGELOG release among them, too); a release that published no image
// says so and why.
func TestReleasedLiteRTLMImagesHaveSourceRecords(t *testing.T) {
	rows := readReleasedImages(t)

	notice, err := os.ReadFile(filepath.Join("..", "..", "NOTICE"))
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(notice)), " ")
	m := regexp.MustCompile(`Images published with (v0\.\d+\.0) and earlier`).FindStringSubmatch(flat)
	if m == nil {
		t.Fatal(`NOTICE no longer says "Images published with v0.N.0 and earlier": update this test with the boundary between the trixie-slim and distroless images`)
	}
	last := m[1]
	if !strings.Contains(flat, "From the first release after "+last+",") {
		t.Errorf("NOTICE's distroless boundary is not %s, the last trixie-slim release it names", last)
	}

	// v0.1.0 to the boundary, in order, each once.
	var tags []string
	for i, r := range rows {
		tags = append(tags, r.tag)
		if want := fmt.Sprintf("v0.%d.0", i+1); r.tag != want {
			t.Errorf("released-images.tsv line %d is %s, want %s: every release from v0.1.0 to %s, in order", r.line, r.tag, want, last)
		}
		switch {
		case r.digest == "none":
			if r.manifest != "-" {
				t.Errorf("released-images.tsv: %s published no image but names manifest %s", r.tag, r.manifest)
			}
		case regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(r.digest):
			if _, err := os.Stat(filepath.Join("..", "..", r.manifest)); err != nil || !strings.HasPrefix(r.manifest, "deploy/litert-lm/released/") {
				t.Errorf("released-images.tsv: %s's manifest %q is not a file under deploy/litert-lm/released/", r.tag, r.manifest)
			}
		default:
			t.Errorf("released-images.tsv: %s's image is %q, want sha256:<64 hex> or none", r.tag, r.digest)
		}
		if strings.TrimSpace(r.note) == "" {
			t.Errorf("released-images.tsv: %s has no note", r.tag)
		}
	}
	if len(rows) > 0 && rows[len(rows)-1].tag != last {
		t.Errorf("released-images.tsv ends at %s, but NOTICE says images up to %s were built on trixie-slim", rows[len(rows)-1].tag, last)
	}

	// Every release CHANGELOG records up to the boundary is in the list.
	changelog, err := os.ReadFile(filepath.Join("..", "..", "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, tag := range tags {
		listed[tag] = true
	}
	for _, h := range regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`).FindAllStringSubmatch(string(changelog), -1) {
		tag := "v" + h[1]
		if n := minorOf(tag); n >= 0 && n <= minorOf(last) && !listed[tag] {
			t.Errorf("CHANGELOG records release %s, which released-images.tsv does not list", tag)
		}
	}
}

// TestReleasedLiteRTLMManifests: each manifest a released image names lists
// that image's Debian packages as debian-sources.sh's PACKAGES.tsv does, on
// both platforms, with the GNU C Library and the GCC runtime among them; and
// debian-sources.sh --expect accepts dpkg databases made from it and refuses
// one with a package it does not list.
func TestReleasedLiteRTLMManifests(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range readReleasedImages(t) {
		if r.digest == "none" || seen[r.manifest] {
			continue
		}
		seen[r.manifest] = true
		t.Run(filepath.Base(r.manifest), func(t *testing.T) {
			path := filepath.Join("..", "..", r.manifest)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			type pkg struct{ name, arch, ver, src, srcver string }
			var pkgs []pkg
			archs := map[string]map[string]bool{}
			sources := map[string]bool{}
			var keys []string
			for i, l := range strings.Split(string(raw), "\n") {
				if l == "" || strings.HasPrefix(l, "#") {
					continue
				}
				f := strings.Split(l, "\t")
				if len(f) != 5 {
					t.Errorf("line %d has %d columns, want 5: %q", i+1, len(f), l)
					continue
				}
				for _, v := range f {
					if v == "" {
						t.Errorf("line %d has an empty column: %q", i+1, l)
					}
				}
				p := pkg{f[0], f[1], f[2], f[3], f[4]}
				pkgs = append(pkgs, p)
				if archs[p.name] == nil {
					archs[p.name] = map[string]bool{}
				}
				archs[p.name][p.arch] = true
				sources[p.src] = true
				keys = append(keys, l)
			}
			if !sort.StringsAreSorted(keys) {
				t.Error("the rows are not sorted, as debian-sources.sh's PACKAGES.tsv is")
			}
			for p, a := range archs {
				if !a["all"] && !(a["amd64"] && a["arm64"]) {
					t.Errorf("lists %s for %v, want amd64 and arm64 (or all)", p, a)
				}
			}
			for _, s := range []string{"glibc", "gcc-14", "bash", "coreutils", "dash"} {
				if !sources[s] {
					t.Errorf("lists no package built from %s, which every trixie-slim image holds", s)
				}
			}

			dir := t.TempDir()
			mk := func(name, extra string) []string {
				var dirs []string
				for _, a := range []string{"amd64", "arm64"} {
					var b strings.Builder
					for _, p := range pkgs {
						if p.arch != a && p.arch != "all" {
							continue
						}
						src := p.src
						if p.srcver != p.ver {
							src += " (" + p.srcver + ")"
						}
						fmt.Fprintf(&b, "Package: %s\nStatus: install ok installed\nSource: %s\nVersion: %s\nArchitecture: %s\n\n", p.name, src, p.ver, p.arch)
					}
					if extra != "" {
						fmt.Fprintf(&b, "Package: %s\nStatus: install ok installed\nVersion: 1.0\nArchitecture: %s\n", extra, a)
					}
					d := filepath.Join(dir, name, a)
					writeDebianFixture(t, filepath.Join(d, "status"), b.String())
					dirs = append(dirs, d)
				}
				return dirs
			}
			run := func(out string, dpkg []string) (string, error) {
				args := append([]string{filepath.Join("..", "..", ".github", "scripts", "debian-sources.sh"), "--list-only", "--expect", path, filepath.Join(dir, out)}, dpkg...)
				cmd := exec.Command("bash", args...)
				cmd.Env = append(os.Environ(), "DEBIAN_SNAPSHOT_URL=http://127.0.0.1:1", "RUNNER_TEMP="+dir)
				b, err := cmd.CombinedOutput()
				return string(b), err
			}
			if log, err := run("out-ok", mk("ok", "")); err != nil {
				t.Errorf("debian-sources.sh --expect over the manifest's own packages: %v\n%s", err, log)
			}
			if log, err := run("out-extra", mk("extra", "cloudburrow-extra")); err == nil || !strings.Contains(log, "are not") {
				t.Errorf("an image with a package the manifest does not list: err %v, output\n%s", err, log)
			}
		})
	}
}

// TestReleasedLiteRTLMSourcesWorkflow: litert-lm-released-sources.yml runs
// only by hand, publishes the images released-images.tsv lists (all of them
// by default), and checks each image against its own manifest with the same
// script and checks as release.yml's runtime-image-source job (#2742).
func TestReleasedLiteRTLMSourcesWorkflow(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	on, jobs := workflowJobs(t, "litert-lm-released-sources.yml")
	for _, trig := range []string{"push", "pull_request", "schedule", "workflow_run", "workflow_call"} {
		if regexp.MustCompile(`(?m)^  ` + trig + `:`).MatchString(on) {
			t.Errorf("litert-lm-released-sources.yml runs on %s: it pushes to ghcr.io and runs only when the maintainer starts it", trig)
		}
	}
	if !strings.Contains(on, "  workflow_dispatch:") {
		t.Error("litert-lm-released-sources.yml has no workflow_dispatch")
	}
	if !regexp.MustCompile(`(?m)^        default: all$`).MatchString(on) {
		t.Error("litert-lm-released-sources.yml's tags input does not default to all")
	}
	if !strings.Contains(jobs["plan"], `.github/scripts/litert-lm-released.sh "${TAGS}"`) {
		t.Error("litert-lm-released-sources.yml's plan job does not read the images from litert-lm-released.sh")
	}
	src := jobs["source"]
	for _, want := range []string{
		"needs: plan",
		"packages: write",
		"include: ${{ fromJSON(needs.plan.outputs.matrix) }}",
		`docker pull -q --platform "linux/${arch}" "${LOCAL_AI_IMAGE}@${DIGEST}"`,
		`docker cp -q "${id}:/var/lib/dpkg"`,
		`.github/scripts/debian-sources.sh --expect "${MANIFEST}" "$RUNNER_TEMP/debian-source" "$RUNNER_TEMP/dpkg/amd64" "$RUNNER_TEMP/dpkg/arm64"`,
		`"type=image,name=${LOCAL_AI_IMAGE}:${TAG}-source,push=true"`,
		`"com.cloudburrow.source-of=${LOCAL_AI_IMAGE}@${DIGEST}"`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("litert-lm-released-sources.yml's source job lacks %q", want)
		}
	}
	for _, bad := range []string{"continue-on-error", "|| true\n          for"} {
		if strings.Contains(src, bad) {
			t.Errorf("litert-lm-released-sources.yml's source job has %q", bad)
		}
	}
	for name, body := range jobs {
		m := regexp.MustCompile(`(?m)^    timeout-minutes: (\d+)$`).FindStringSubmatch(body)
		if m == nil {
			t.Errorf("litert-lm-released-sources.yml's %s job has no timeout-minutes", name)
		} else if n, _ := strconv.Atoi(m[1]); n > 15 {
			t.Errorf("litert-lm-released-sources.yml's %s job may run %d minutes, want 15 or less", name, n)
		}
	}

	// "all" is every released image the record lists, each with its own
	// digest and manifest; a tag the record lists with no image, or does
	// not list, fails.
	plan := func(tags string) (string, error) {
		cmd := exec.Command("bash", filepath.Join("..", "..", ".github", "scripts", "litert-lm-released.sh"), tags)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	out, err := plan("all")
	if err != nil {
		t.Fatalf("litert-lm-released.sh all: %v\n%s", err, out)
	}
	js, ok := strings.CutPrefix(strings.TrimSpace(out), "matrix=")
	if !ok {
		t.Fatalf("litert-lm-released.sh all printed %q, want matrix=<JSON>", out)
	}
	var got []struct{ Tag, Digest, Manifest string }
	if err := json.Unmarshal([]byte(js), &got); err != nil {
		t.Fatalf("litert-lm-released.sh all: %v\n%s", err, js)
	}
	var want []struct{ Tag, Digest, Manifest string }
	var none string
	for _, r := range readReleasedImages(t) {
		if r.digest == "none" {
			none = r.tag
			continue
		}
		want = append(want, struct{ Tag, Digest, Manifest string }{r.tag, r.digest, r.manifest})
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("litert-lm-released.sh all =\n%v\nwant every released image in released-images.tsv\n%v", got, want)
	}
	if len(want) > 1 {
		out, err := plan(want[1].Tag + "," + want[0].Tag)
		if err != nil || !strings.Contains(out, `"tag":"`+want[1].Tag+`"`) || !strings.Contains(out, `"tag":"`+want[0].Tag+`"`) {
			t.Errorf("litert-lm-released.sh %s,%s: err %v, output %s", want[1].Tag, want[0].Tag, err, out)
		}
	}
	if out, err := plan("v9.9.9"); err == nil || !strings.Contains(out, "v9.9.9 is not in") {
		t.Errorf("litert-lm-released.sh with an unknown tag: err %v, output %s", err, out)
	}
	if none != "" {
		if out, err := plan(none); err == nil || !strings.Contains(out, "has no published image") {
			t.Errorf("litert-lm-released.sh %s (no image): err %v, output %s", none, err, out)
		}
	}

	notice, err := os.ReadFile(filepath.Join("..", "..", "NOTICE"))
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(notice)), " ")
	for _, want := range []string{"deploy/litert-lm/released-images.tsv", "litert-lm-released-sources.yml", "ghcr.io/cloudburrow/litert-lm:<tag>-source"} {
		if !strings.Contains(flat, want) {
			t.Errorf("NOTICE does not mention %s", want)
		}
	}
}
