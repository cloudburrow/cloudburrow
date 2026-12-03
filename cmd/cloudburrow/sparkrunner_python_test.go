package main

import (
	"regexp"
	"testing"
)

// Each Dataproc cluster image version's nodes run the Python Google's
// image version page lists (#2490): 2.1 3.10, 2.2 and 2.3 3.11, 3.0 3.12,
// pinned by SHA-256 for both architectures.
func TestSparkClustersPython(t *testing.T) {
	want := map[string]string{"2.1": "3.10", "2.2": "3.11", "2.3": "3.11", "3.0": "3.12"}
	sum := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for v, py := range want {
		rt, ok := sparkClusters[v]
		if !ok || rt.python == nil {
			t.Fatalf("image version %s has no Python", v)
		}
		if rt.python.version != py {
			t.Errorf("image version %s: Python %s, want %s", v, rt.python.version, py)
		}
		for _, arch := range []string{"amd64", "arm64"} {
			if !regexp.MustCompile(`^cpython-`+regexp.QuoteMeta(py)+`\.\d+\+\d+-`).MatchString(rt.python.files[arch]) || !sum.MatchString(rt.python.sha256[arch]) {
				t.Errorf("image version %s: %s pin %q %q", v, arch, rt.python.files[arch], rt.python.sha256[arch])
			}
		}
	}
	if len(sparkClusters) != len(want) {
		t.Errorf("sparkClusters has %d image versions, want %d", len(sparkClusters), len(want))
	}
	// The Serverless runtimes run the Spark image's own Python.
	for v, rt := range sparkRuntimes {
		if rt.python != nil {
			t.Errorf("runtime %s has a node Python", v)
		}
	}
}
