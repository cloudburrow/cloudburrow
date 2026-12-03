package dataproc

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
)

// syncingNodes is a cluster whose event logs are on a remote compute host
// (#2209): it counts SyncHistory.
type syncingNodes struct {
	fakeNodes
	mu    sync.Mutex
	syncs int
}

func (n *syncingNodes) SyncHistory(context.Context) error {
	n.mu.Lock()
	n.syncs++
	n.mu.Unlock()
	return nil
}

func (n *syncingNodes) count() int { n.mu.Lock(); defer n.mu.Unlock(); return n.syncs }

// TestCopyToPHSReachesARemoteHistoryServer2209: a batch's event log copied
// into a Persistent History Server's directory here is sent on to that
// cluster's volume on a remote compute host (SyncHistory), so its History
// Server, which runs there, lists it; a cluster that is not remote (no
// SyncHistory) is written as before.
func TestCopyToPHSReachesARemoteHistoryServer2209(t *testing.T) {
	s, _, _ := newClusterServer(t)
	batches := t.TempDir()
	s.opts.HistoryDir = batches
	const uuid = "0123abcd-0000-0000-0000-000000000001"
	log := `{"Event":"SparkListenerEnvironmentUpdate","Spark Properties":{"spark.cloudburrow.workload":"` + appID(uuid) + `"}}` + "\n"
	if err := os.WriteFile(filepath.Join(batches, "local-17"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	const phs = "projects/p/regions/us-central1/clusters/phs"
	nodes := &syncingNodes{fakeNodes: fakeNodes{dir: t.TempDir()}}
	s.mu.Lock()
	s.nodes[phs] = nodes
	s.clusters[phs] = &dataprocpb.Cluster{ProjectId: "p", ClusterName: "phs"}
	s.mu.Unlock()

	s.copyToPHS("//dataproc.googleapis.com/"+phs, uuid)
	if b, err := os.ReadFile(filepath.Join(nodes.dir, "local-17")); err != nil || string(b) != log {
		t.Fatalf("the PHS's directory here has %q, %v", b, err)
	}
	if nodes.count() != 1 {
		t.Fatalf("SyncHistory ran %d times after the copy, want 1", nodes.count())
	}

	// A cluster on this machine's Docker has no SyncHistory: the copy is
	// all there is.
	plain := &fakeNodes{dir: t.TempDir()}
	s.mu.Lock()
	s.nodes[phs] = plain
	s.mu.Unlock()
	s.copyToPHS(phs, uuid)
	if _, err := os.Stat(filepath.Join(plain.dir, "local-17")); err != nil {
		t.Fatal(err)
	}
}
