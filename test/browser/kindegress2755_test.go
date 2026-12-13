//go:build browser

package browser

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// unpullableImage is the image the Kubernetes Engine pages' tests give a
// Deployment whose pods never need to run: example.invalid's registry,
// RFC 6761's invalid name, which no registry answers.
const unpullableImage = "example.invalid/web"

// expectUnpullableLookup lists the node's lookup of unpullableImage's
// registry as the test's own for the kind nodes' egress block, when it is
// on (CLOUDBURROW_TEST_KIND_EGRESS): the kubelet's pull asks the node's
// resolver, not the cluster's DNS, as a GKE node asks its metadata
// server, and `kindblock check` prints it as EXPECTED rather than
// BLOCKED (#2755; main run 49052439799: served 100, storage 118).
func expectUnpullableLookup(t *testing.T) {
	t.Helper()
	dir := os.Getenv("CLOUDBURROW_TEST_KIND_EGRESS")
	if dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "expected"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("the egress block's expected file: %v", err)
	}
	defer f.Close()
	fmt.Fprintln(f, "name example.invalid")
}
