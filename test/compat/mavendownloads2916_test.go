//go:build compat

package compat

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mavenDownloadsArgs are the docker build arguments that give a fixture
// image a compat test builds itself (testdata/relayclients,
// testdata/pkgtools) its Maven downloads (#2916): CI's compat parts that
// run such a test fetch them once a pin (.github/actions/maven-downloads,
// an earlier main run's artifact, each file checked against the fixture's
// maven-checksums.sha256) into MAVEN_DOWNLOADS_<NAME>, and the Dockerfile's
// maven-downloads stage, empty otherwise, mounts them, so its Maven fetches
// nothing from Maven Central. Main run 49209574142 lost the relayclients
// build to Maven Central in all three of its tries. Without the variable
// (a developer's run, or a part whose fetch came up empty) there are no
// arguments, and the build fetches from Maven Central as before, Maven's
// trusted checksums checking every file either way.
func mavenDownloadsArgs(name string) []string {
	dir := os.Getenv("MAVEN_DOWNLOADS_" + strings.ToUpper(name))
	if dir == "" {
		return nil
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		setupLogf("MAVEN_DOWNLOADS_%s (%s) is no directory: the %s build fetches from Maven Central", strings.ToUpper(name), dir, name)
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	setupLogf("the %s build takes its Maven downloads from %s", name, abs)
	return []string{"--build-context", "maven-downloads=" + abs}
}

// mavenDownloadsMount are the docker run arguments that give a Maven run
// of a fixture (mavenCopyDependencies) its Maven downloads (#2918), as
// mavenDownloadsArgs gives a fixture's build its context: the directory
// in MAVEN_DOWNLOADS_<NAME>, which the nightly's dataflow parts fill once
// a pin (.github/actions/maven-downloads, an earlier main run's artifact),
// mounted read-only at /downloads. Without the variable there are none,
// and Maven fetches from Maven Central as before.
func mavenDownloadsMount(name string) []string {
	dir := os.Getenv("MAVEN_DOWNLOADS_" + strings.ToUpper(name))
	if dir == "" {
		return nil
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		setupLogf("MAVEN_DOWNLOADS_%s (%s) is no directory: the %s Maven run fetches from Maven Central", strings.ToUpper(name), dir, name)
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	setupLogf("the %s Maven run takes its Maven downloads from %s", name, abs)
	return []string{"-v", abs + ":/downloads:ro"}
}

// mavenCopyDependencies copies the fixture testdata/<name> (a pom.xml,
// its maven.config and maven-checksums.sha256) into a new directory, and
// there, in beamJavaBuildImage, resolves the pom's dependencies into
// deps/ (Maven's dependency plugin, copy-dependencies, runtime scope);
// then runs then (a shell command, in /w, or ""). It answers the
// directory, with the local repository gone.
//
// The local repository (/w/m2) is seeded from the fixture's Maven
// downloads (mavenDownloadsMount, read-only), and Maven's resolver checks
// every jar and POM it reads, seeded or fetched, against
// maven-checksums.sha256: the maven.config, copied to /w/.mvn, turns its
// trusted-checksums post-processor on and makes it fail on any artifact
// the list lacks (test-image.sh maven-lock <name> rewrites the list). No
// -q: Maven logs each transfer, so a refusal names its HTTP status, and
// the test logs how many files came from Maven Central (none, when the
// downloads were complete) (#2918: the nightly's Dataflow Java tests
// resolved Apache Beam's jars from Maven Central every night).
func mavenCopyDependencies(t *testing.T, ctx context.Context, name, then string) string {
	t.Helper()
	work := t.TempDir()
	src := filepath.Join(moduleRoot(t), "testdata", name)
	if err := os.CopyFS(work, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	script := "set -e; mkdir -p /w/m2 /w/.mvn /w/trusted && cp /w/maven.config /w/.mvn/maven.config" +
		" && cp /w/maven-checksums.sha256 /w/trusted/checksums.sha256" +
		" && if [ -d /downloads/m2 ]; then cp -R /downloads/m2/. /w/m2/; fi" +
		" && mvn -B -Dmaven.repo.local=/w/m2 -Daether.connector.connectTimeout=20000 -Daether.connector.requestTimeout=30000" +
		" org.apache.maven.plugins:maven-dependency-plugin:3.8.1:copy-dependencies -DoutputDirectory=/w/deps -DincludeScope=runtime" +
		" && rm -rf /w/m2 /w/.mvn /w/trusted"
	if then != "" {
		script += " && " + then
	}
	script += " && chmod -R a+rwX /w"
	args := append([]string{"run", "--rm", "--pull=never", "-v", work + ":/w", "-w", "/w"}, mavenDownloadsMount(name)...)
	args = append(args, "--entrypoint", "sh", beamJavaBuildImage(ctx, t), "-c", script)
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("resolve testdata/%s with Maven: %v\n%s", name, err, out)
	}
	t.Logf("testdata/%s: %d files from Maven Central", name, strings.Count(string(out), "Downloaded from "))
	return work
}
