package repo

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Each release publishes the Debian source of every package in the
// ghcr.io/cloudburrow/litert-lm image beside it (#2718): the image ships
// Debian's GNU C Library, GCC runtime and other GPL and LGPL binaries, and
// distributing them carries the duty to offer their source. This fails when
// release.yml drops the job, stops publish from waiting on it, or stops
// pointing the image at it, and when NOTICE stops saying where it is.
func TestReleasePublishesTheRuntimeImageDebianSource(t *testing.T) {
	_, rel := workflowJobs(t, "release.yml")
	job, ok := rel["runtime-image-source"]
	if !ok {
		t.Fatal("release.yml has no runtime-image-source job: the runtime image's Debian source is not published (#2718)")
	}
	for _, want := range []string{
		"needs: runtime-image-publish",
		"packages: write",
		`docker cp -q "${id}:/var/lib/dpkg"`,
		`.github/scripts/debian-sources.sh --expect deploy/litert-lm/runtime-packages.tsv "$RUNNER_TEMP/debian-source" "$RUNNER_TEMP/dpkg/amd64" "$RUNNER_TEMP/dpkg/arm64"`,
		`"type=image,name=${LOCAL_AI_IMAGE}:${RELEASE_TAG}-source,push=true"`,
		`"com.cloudburrow.source-of=${LOCAL_AI_IMAGE}@${DIGEST}"`,
	} {
		if !strings.Contains(job, want) {
			t.Errorf("release.yml's runtime-image-source job lacks %q", want)
		}
	}
	for _, bad := range []string{"continue-on-error", "|| true"} {
		if strings.Contains(job, bad) {
			t.Errorf("release.yml's runtime-image-source job has %q: a release must not publish without its source", bad)
		}
	}
	m := regexp.MustCompile(`(?m)^    timeout-minutes: (\d+)$`).FindStringSubmatch(job)
	if m == nil {
		t.Fatal("release.yml's runtime-image-source job has no timeout-minutes")
	}
	if n, _ := strconv.Atoi(m[1]); n > 15 {
		t.Errorf("release.yml's runtime-image-source job may run %d minutes, want 15 or less", n)
	}
	needs := regexp.MustCompile(`(?m)^    needs: \[(.*)\]$`).FindStringSubmatch(rel["publish"])
	if needs == nil || !strings.Contains(", "+needs[1]+",", " runtime-image-source,") {
		t.Error("release.yml's publish job does not wait on runtime-image-source: a release could publish without its image's source")
	}
	for _, j := range []string{"runtime-image", "runtime-image-publish"} {
		if !strings.Contains(rel[j], "com.cloudburrow.debian-source=${LOCAL_AI_IMAGE}:${RELEASE_TAG}-source") {
			t.Errorf("release.yml's %s job does not label the image with where its Debian source is", j)
		}
	}

	notice, err := os.ReadFile(filepath.Join("..", "..", "NOTICE"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(strings.Fields(string(notice)), " "), "ghcr.io/cloudburrow/litert-lm:<release tag>-source") {
		t.Error("NOTICE does not say where the runtime image's Debian source is published")
	}
}

// debian-sources.sh reads both dpkg database layouts, takes a binNMU's
// source version from its Source field, fetches each source package once,
// and checks every file against snapshot.debian.org's SHA-1 and the .dsc's
// SHA-256, against a fake snapshot.debian.org.
func TestDebianSourcesFetchesAndChecks(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	type file struct{ name, body string }
	pkgs := map[string][]file{} // "<source>/<version>" -> files
	add := func(src, ver, tarName, tarBody string, corruptDsc bool) {
		sum := sha256.Sum256([]byte(tarBody))
		s := hex.EncodeToString(sum[:])
		if corruptDsc {
			s = strings.Repeat("0", 64)
		}
		dsc := fmt.Sprintf("Format: 3.0 (native)\nSource: %s\nChecksums-Sha256:\n %s %d %s\n", src, s, len(tarBody), tarName)
		base := strings.SplitN(ver, ":", 2)
		pkgs[src+"/"+ver] = []file{{src + "_" + base[len(base)-1] + ".dsc", dsc}, {tarName, tarBody}}
	}
	add("glibc", "2.41-12", "glibc_2.41.orig.tar.xz", "glibc source", false)
	add("zlib", "1:1.3-1", "zlib_1.3.orig.tar.gz", "zlib source", false)
	add("netbase", "6.5", "netbase_6.5.tar.xz", "netbase source", false)
	add("bad", "1.0", "bad_1.0.tar.xz", "bad source", true)
	// A tag2upload source: snapshot.debian.org also lists the git tarball
	// the archive keeps beside it, which the .dsc does not name (#2742).
	add("debianutils", "5.23.2", "debianutils_5.23.2.tar.xz", "debianutils source", false)
	pkgs["debianutils/5.23.2"] = append(pkgs["debianutils/5.23.2"], file{"debianutils_5.23.2.git.tar.xz", "debianutils git"})
	// Any other file the .dsc does not name fails.
	add("stray", "1.0", "stray_1.0.tar.xz", "stray source", false)
	pkgs["stray/1.0"] = append(pkgs["stray/1.0"], file{"other_2.0.tar.xz", "other source"})

	blobs := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := strings.CutPrefix(r.URL.Path, "/file/"); ok {
			if b, ok := blobs[h]; ok {
				fmt.Fprint(w, b)
				return
			}
		}
		if rest, ok := strings.CutPrefix(r.URL.Path, "/mr/package/"); ok {
			if key, ok := strings.CutSuffix(rest, "/srcfiles"); ok {
				if files, ok := pkgs[key]; ok {
					info := map[string][]map[string]string{}
					for _, f := range files {
						h := sha1.Sum([]byte(f.body))
						hs := hex.EncodeToString(h[:])
						blobs[hs] = f.body
						info[hs] = []map[string]string{{"name": f.name}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"fileinfo": info})
					return
				}
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	// amd64: a Debian base's status file, with a removed package.
	amd := filepath.Join(dir, "amd64")
	writeDebianFixture(t, filepath.Join(amd, "status"), "Package: libc6\nStatus: install ok installed\nSource: glibc\nVersion: 2.41-12\nArchitecture: amd64\n\n"+
		"Package: gone\nStatus: deinstall ok config-files\nVersion: 9\nArchitecture: amd64\n\n"+
		"Package: debianutils\nStatus: install ok installed\nVersion: 5.23.2\nArchitecture: amd64\n\n"+
		"Package: netbase\nStatus: install ok installed\nVersion: 6.5\nArchitecture: all\n")
	// arm64: distroless's status.d, one stanza a file, no blank line; a
	// binNMU (+b1) whose source version is in its Source field.
	arm := filepath.Join(dir, "arm64")
	writeDebianFixture(t, filepath.Join(arm, "status.d", "libc6"), "Package: libc6\nSource: glibc\nVersion: 2.41-12\nArchitecture: arm64\n")
	writeDebianFixture(t, filepath.Join(arm, "status.d", "libc6.md5sums"), "0123  lib/x\n")
	writeDebianFixture(t, filepath.Join(arm, "status.d", "zlib1g"), "Package: zlib1g\nSource: zlib (1:1.3-1)\nVersion: 1:1.3-1+b1\nArchitecture: arm64\n")

	run := func(out string, dpkg ...string) (string, error) {
		cmd := exec.Command("bash", append([]string{filepath.Join("..", "..", ".github", "scripts", "debian-sources.sh"), out}, dpkg...)...)
		cmd.Env = append(os.Environ(), "DEBIAN_SNAPSHOT_URL="+srv.URL, "FETCH_URL_RETRY_WAIT=0", "RUNNER_TEMP="+dir)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	out := filepath.Join(dir, "out")
	if log, err := run(out, amd, arm); err != nil {
		t.Fatalf("debian-sources.sh: %v\n%s", err, log)
	}
	tsv, err := os.ReadFile(filepath.Join(out, "PACKAGES.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	wantTSV := "debianutils\tamd64\t5.23.2\tdebianutils\t5.23.2\n" +
		"libc6\tamd64\t2.41-12\tglibc\t2.41-12\n" +
		"libc6\tarm64\t2.41-12\tglibc\t2.41-12\n" +
		"netbase\tall\t6.5\tnetbase\t6.5\n" +
		"zlib1g\tarm64\t1:1.3-1+b1\tzlib\t1:1.3-1\n"
	if string(tsv) != wantTSV {
		t.Errorf("PACKAGES.tsv =\n%s\nwant\n%s", tsv, wantTSV)
	}
	for _, f := range []string{"debianutils_5.23.2/debianutils_5.23.2.git.tar.xz", "glibc_2.41-12/glibc_2.41.orig.tar.xz", "glibc_2.41-12/glibc_2.41-12.dsc", "zlib_1.3-1/zlib_1.3.orig.tar.gz", "netbase_6.5/netbase_6.5.tar.xz"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Errorf("no %s: %v", f, err)
		}
	}
	sums, _ := os.ReadFile(filepath.Join(out, "SHA256SUMS"))
	if n := strings.Count(string(sums), "\n"); n != 10 { // 9 source files and PACKAGES.tsv
		t.Errorf("SHA256SUMS has %d lines, want 10:\n%s", n, sums)
	}
	if strings.Contains(string(sums), "srcfiles") || strings.Contains(string(sums), ".part") {
		t.Errorf("SHA256SUMS lists a working file:\n%s", sums)
	}

	// A file that does not match its .dsc fails the run, naming the package.
	badDpkg := filepath.Join(dir, "bad")
	writeDebianFixture(t, filepath.Join(badDpkg, "status.d", "bad"), "Package: bad\nVersion: 1.0\nArchitecture: all\n")
	if log, err := run(filepath.Join(dir, "out-bad"), badDpkg); err == nil || !strings.Contains(log, "bad_1.0.tar.xz does not match") {
		t.Errorf("a tarball not matching its .dsc: err %v, output\n%s", err, log)
	}
	// A file the .dsc does not name, other than a tag2upload git tarball,
	// fails the run.
	strayDpkg := filepath.Join(dir, "stray")
	writeDebianFixture(t, filepath.Join(strayDpkg, "status.d", "stray"), "Package: stray\nVersion: 1.0\nArchitecture: all\n")
	if log, err := run(filepath.Join(dir, "out-stray"), strayDpkg); err == nil || !strings.Contains(log, "lists other_2.0.tar.xz, which stray_1.0.dsc does not name") {
		t.Errorf("a listed file the .dsc does not name: err %v, output\n%s", err, log)
	}
	// A package snapshot.debian.org does not know fails the run.
	unknown := filepath.Join(dir, "unknown")
	writeDebianFixture(t, filepath.Join(unknown, "status.d", "x"), "Package: x\nVersion: 1\nArchitecture: all\n")
	if log, err := run(filepath.Join(dir, "out-unknown"), unknown); err == nil || !strings.Contains(log, "lists no source for x 1") {
		t.Errorf("a package with no source: err %v, output\n%s", err, log)
	}
}

func writeDebianFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runtimeStageImage is the image deploy/litert-lm/Dockerfile's published
// image is built on: the final stage must be FROM the stage named runtime,
// and that stage FROM a digest-pinned gcr.io/distroless/cc-debian13 (#2718).
// It also fails when the final stage needs a shell, which distroless lacks.
func runtimeStageImage(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "litert-lm", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	// Join continuation lines, drop comments.
	var lines []string
	cur := ""
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		if c, ok := strings.CutSuffix(l, "\\"); ok {
			cur += c + " "
			continue
		}
		if s := strings.TrimSpace(cur + l); s != "" {
			lines = append(lines, s)
		}
		cur = ""
	}
	from := regexp.MustCompile(`^FROM (\S+)(?: AS (\S+))?$`)
	stages := map[string]string{}
	last, lastAt := "", -1
	for i, l := range lines {
		if m := from.FindStringSubmatch(l); m != nil {
			if m[2] != "" {
				stages[m[2]] = m[1]
			}
			last, lastAt = m[1], i
		}
	}
	if last != "runtime" {
		t.Fatalf("deploy/litert-lm/Dockerfile's final stage is FROM %q, want FROM runtime: the published image must be built on the distroless runtime stage", last)
	}
	img := stages["runtime"]
	if !regexp.MustCompile(`^gcr\.io/distroless/cc-debian13@sha256:[0-9a-f]{64}$`).MatchString(img) {
		t.Fatalf("deploy/litert-lm/Dockerfile's runtime stage is FROM %q, want gcr.io/distroless/cc-debian13 pinned by digest", img)
	}
	entry := false
	for _, l := range lines[lastAt+1:] {
		ins := strings.Fields(l)[0]
		switch strings.ToUpper(ins) {
		case "RUN", "SHELL", "HEALTHCHECK", "ONBUILD":
			t.Errorf("deploy/litert-lm/Dockerfile's final stage has %s: distroless has no shell to run it (%q)", ins, l)
		case "CMD", "ENTRYPOINT":
			if !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(l, ins)), "[") {
				t.Errorf("deploy/litert-lm/Dockerfile's final stage has a shell-form %s, which needs /bin/sh: %q", ins, l)
			}
			entry = entry || ins == "ENTRYPOINT"
		}
	}
	if !entry {
		t.Error("deploy/litert-lm/Dockerfile's final stage has no ENTRYPOINT")
	}
	return img
}

// TestRuntimeImageIsDigestPinnedDistroless: the published litert-lm image's
// base is Google's distroless cc-debian13, pinned by digest, with nothing
// in the final stage that needs a shell (#2718).
func TestRuntimeImageIsDigestPinnedDistroless(t *testing.T) {
	runtimeStageImage(t)
}

// TestRuntimeImageSourceCoversEveryGPLPackage: deploy/litert-lm/
// runtime-packages.tsv lists the Debian packages of the image's base, read
// from that base's own package metadata, and marks the GPL and LGPL ones. It
// must name the Dockerfile's base, mark every package whose licences name a
// GPL-family licence, and give each a source package; and the release must
// refuse an image holding any package it does not list, which this checks
// by running debian-sources.sh over dpkg databases made from the manifest.
// The release fetches the source of every listed package, so every GPL and
// LGPL package in the image has its source published.
func TestRuntimeImageSourceCoversEveryGPLPackage(t *testing.T) {
	img := runtimeStageImage(t)
	path := filepath.Join("..", "..", "deploy", "litert-lm", "runtime-packages.tsv")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\n# base\t"+img+"\n") {
		t.Errorf("runtime-packages.tsv does not record the Dockerfile's runtime base %s: regenerate it from that image's /var/lib/dpkg/status.d", img)
	}
	type row struct{ pkg, arch, ver, src, srcver, family, licences string }
	var rows []row
	gplSources := map[string]bool{}
	archs := map[string]map[string]bool{} // package -> architectures
	for i, l := range strings.Split(string(raw), "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) != 7 {
			t.Errorf("runtime-packages.tsv line %d has %d columns, want 7: %q", i+1, len(f), l)
			continue
		}
		r := row{f[0], f[1], f[2], f[3], f[4], f[5], f[6]}
		for _, v := range f {
			if v == "" {
				t.Errorf("runtime-packages.tsv line %d has an empty column: %q", i+1, l)
			}
		}
		gpl := regexp.MustCompile(`\b(L?GPL|AGPL)`).MatchString(r.licences)
		switch {
		case r.family != "gpl" && r.family != "other":
			t.Errorf("runtime-packages.tsv: %s's family is %q, want gpl or other", r.pkg, r.family)
		case gpl && r.family != "gpl":
			t.Errorf("runtime-packages.tsv: %s is under %s but not marked gpl", r.pkg, r.licences)
		case !gpl && r.family == "gpl":
			t.Errorf("runtime-packages.tsv: %s is marked gpl but its licences (%s) name no GPL-family licence", r.pkg, r.licences)
		}
		if r.family == "gpl" {
			gplSources[r.src+" "+r.srcver] = true
		}
		if archs[r.pkg] == nil {
			archs[r.pkg] = map[string]bool{}
		}
		archs[r.pkg][r.arch] = true
		rows = append(rows, r)
	}
	// The packages the maintainer's decision names must be there, marked.
	for _, src := range []string{"glibc", "gcc-14"} {
		found := false
		for k := range gplSources {
			found = found || strings.HasPrefix(k, src+" ")
		}
		if !found {
			t.Errorf("runtime-packages.tsv marks no %s package gpl", src)
		}
	}
	// Both published platforms are listed for each architecture-specific package.
	for p, a := range archs {
		if !a["all"] && !(a["amd64"] && a["arm64"]) {
			t.Errorf("runtime-packages.tsv lists %s for %v, want amd64 and arm64 (or all)", p, a)
		}
	}

	// The release checks the image against the manifest; so does the image build.
	_, rel := workflowJobs(t, "release.yml")
	if !strings.Contains(rel["runtime-image-source"], "debian-sources.sh --expect deploy/litert-lm/runtime-packages.tsv ") {
		t.Error("release.yml's runtime-image-source job does not check the image against runtime-packages.tsv")
	}
	_, img2 := workflowJobs(t, "litert-lm-image.yml")
	if !strings.Contains(img2["image"], "debian-sources.sh --list-only --expect") {
		t.Error("litert-lm-image.yml does not check the image it builds against runtime-packages.tsv")
	}
	notice, err := os.ReadFile(filepath.Join("..", "..", "NOTICE"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(notice), "deploy/litert-lm/runtime-packages.tsv") {
		t.Error("NOTICE does not point at deploy/litert-lm/runtime-packages.tsv")
	}

	// dpkg databases made from the manifest pass --expect; one with a package
	// the manifest does not list, or a different version, fails it.
	dir := t.TempDir()
	mk := func(name string, extra string, bump string) []string {
		var dirs []string
		for _, a := range []string{"amd64", "arm64"} {
			d := filepath.Join(dir, name, a)
			for _, r := range rows {
				if r.arch != a && r.arch != "all" {
					continue
				}
				ver := r.ver
				if r.pkg == bump {
					ver += "+cb1"
				}
				src := r.src
				if r.srcver != r.ver {
					src += " (" + r.srcver + ")"
				}
				writeDebianFixture(t, filepath.Join(d, "status.d", r.pkg), fmt.Sprintf("Package: %s\nSource: %s\nVersion: %s\nArchitecture: %s\n", r.pkg, src, ver, r.arch))
			}
			if extra != "" {
				writeDebianFixture(t, filepath.Join(d, "status.d", extra), fmt.Sprintf("Package: %s\nVersion: 1.0\nArchitecture: %s\n", extra, a))
			}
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
	if log, err := run("out-ok", mk("ok", "", "")); err != nil {
		t.Errorf("debian-sources.sh --expect over the manifest's own packages: %v\n%s", err, log)
	}
	if log, err := run("out-extra", mk("extra", "bash", "")); err == nil || !strings.Contains(log, "are not") {
		t.Errorf("an image with a package the manifest does not list: err %v, output\n%s", err, log)
	}
	if log, err := run("out-bump", mk("bump", "", "libc6")); err == nil || !strings.Contains(log, "are not") {
		t.Errorf("an image with another libc6 version: err %v, output\n%s", err, log)
	}
}
