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
		`.github/scripts/debian-sources.sh "$RUNNER_TEMP/debian-source" "$RUNNER_TEMP/dpkg/amd64" "$RUNNER_TEMP/dpkg/arm64"`,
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
	wantTSV := "libc6\tamd64\t2.41-12\tglibc\t2.41-12\n" +
		"libc6\tarm64\t2.41-12\tglibc\t2.41-12\n" +
		"netbase\tall\t6.5\tnetbase\t6.5\n" +
		"zlib1g\tarm64\t1:1.3-1+b1\tzlib\t1:1.3-1\n"
	if string(tsv) != wantTSV {
		t.Errorf("PACKAGES.tsv =\n%s\nwant\n%s", tsv, wantTSV)
	}
	for _, f := range []string{"glibc_2.41-12/glibc_2.41.orig.tar.xz", "glibc_2.41-12/glibc_2.41-12.dsc", "zlib_1.3-1/zlib_1.3.orig.tar.gz", "netbase_6.5/netbase_6.5.tar.xz"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Errorf("no %s: %v", f, err)
		}
	}
	sums, _ := os.ReadFile(filepath.Join(out, "SHA256SUMS"))
	if n := strings.Count(string(sums), "\n"); n != 7 { // 6 source files and PACKAGES.tsv
		t.Errorf("SHA256SUMS has %d lines, want 7:\n%s", n, sums)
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
