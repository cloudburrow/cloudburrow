//go:build compat

package compat

import (
	"os"
	"path/filepath"
	"strings"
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
