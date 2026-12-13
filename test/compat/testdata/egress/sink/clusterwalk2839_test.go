//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// #2839: a name already under cluster.local is not asked of the cluster's
// DNS again with the domain appended, so a cluster DNS that sends what it
// does not answer back to the sink cannot make each question a longer one.
func TestClusterKnowsDoesNotWalkTheClusterDomain2839(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "config.yaml")
	// An address that answers nothing: were it asked, the wait shows.
	if err := os.WriteFile(conf, []byte("clusterDNS:\n- 192.0.2.53\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := clusterFrom
	clusterFrom = conf
	t.Cleanup(func() { clusterFrom = old })
	for _, n := range []string{"6115738478124811212.4022383186584096102.svc.cluster.local", "a.b.cluster.local", "cluster.local"} {
		if clusterKnows(n) {
			t.Errorf("clusterKnows(%q) = true", n)
		}
	}
	clusterMu.Lock()
	n := len(clusterKnown)
	clusterMu.Unlock()
	if n != 0 {
		t.Errorf("%d names remembered", n)
	}
}
