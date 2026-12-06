package sparkproc

import (
	"regexp"
	"strings"
	"testing"
)

// A node image's tag is its Spark image's, Python build's and
// Dockerfile's hash; the Dockerfile installs the Python as python3.
func TestNodeTag(t *testing.T) {
	a := nodeTag("apache/spark@sha256:aa", "/m/cpython-3.10.22.tar.gz")
	if !regexp.MustCompile(`^cloudburrow/dataproc-node:[0-9a-f]{16}$`).MatchString(a) {
		t.Fatalf("nodeTag = %q", a)
	}
	if a == nodeTag("apache/spark@sha256:bb", "/m/cpython-3.10.22.tar.gz") || a == nodeTag("apache/spark@sha256:aa", "/m/cpython-3.11.17.tar.gz") {
		t.Fatal("nodeTag ignores the Spark image or the Python build")
	}
	df := string(nodeDockerfile)
	for _, want := range []string{"FROM ${BASE}", "COPY python.tar.gz", "ENV PATH=/opt/cloudburrow/python/bin:$PATH", `ln -sf "/opt/cloudburrow/python/bin/$b" "/usr/local/bin/$b"`, "USER spark"} {
		if !strings.Contains(df, want) {
			t.Errorf("node/Dockerfile lacks %q", want)
		}
	}
}
