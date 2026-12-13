//go:build compat

package compat

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// expectSiteHost lists a test's on-premises site host, host, as its own
// destination for the kind nodes' egress block, when it is on
// (CLOUDBURROW_TEST_KIND_EGRESS), from now until the test ends: "to HOST
// FROM UNTIL" in the block's expected file, which `kindblock check` then
// prints as EXPECTED rather than BLOCKED (#2787). The #2443 sites' LANs
// are public on purpose (11.0.73.0/24, 11.0.74.0/24: outside GKE's
// non-masquerade and Cloud Run's private-ranges-only destinations), and a
// test dials the host before the tunnel's routes reach its pod, and under
// PRIVATE_RANGES_ONLY, where Google sends the packet to the internet: the
// block refuses those attempts, which are the test's own. The host only,
// for the test's own window; kindblock ignores a Google address.
func expectSiteHost(t *testing.T, host string) {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv(envKindEgress))
	if dir == "" {
		return
	}
	since := time.Now().Unix()
	t.Cleanup(func() {
		f, err := os.OpenFile(filepath.Join(dir, "expected"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Errorf("the egress block's expected file: %v", err)
			return
		}
		defer f.Close()
		// A second's margin each side: the sink stamps its lines as tail
		// copies them.
		fmt.Fprintf(f, "to %s %d %d\n", host, since-1, time.Now().Unix()+1)
	})
}
