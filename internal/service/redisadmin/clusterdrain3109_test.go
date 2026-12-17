package redisadmin

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// retiringNodes is a ClusterRuntime and NodeRetirer that records what is
// retired, and to where, and what is removed.
type retiringNodes struct {
	mu      sync.Mutex
	retired []string // "server->to drain"
	removed []string
}

func (f *retiringNodes) StartClusterNode(context.Context, Spec) (string, string, int, error) {
	return "", "", 0, fmt.Errorf("no node runs here")
}

func (f *retiringNodes) Remove(_ context.Context, server string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, server)
	return nil
}

func (f *retiringNodes) Retire(_ context.Context, server, to string, drain time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = append(f.retired, fmt.Sprintf("%s->%s %s", server, to, drain))
	return nil
}

// TestReplacedNodeDrains3109 (#3109): a cluster-mode node replaced by a
// maintenance or node type change is retired, its address leading for
// clusterDrain to a replica of its shard (the node that replaced it when
// that is one) or, with none, to the shard's primary, as Memorystore keeps
// a replaced node "around for a certain drain period" redirecting to the
// primary; a CLUSTER_DISABLED instance's replaced node, reached only
// through the instance's endpoints, is removed at once, as is any node
// without a NodeRetirer runtime.
func TestReplacedNodeDrains3109(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rt := &retiringNodes{}
	c := &clusters{rt: rt, bg: ctx}
	node := func(server string, shard int, primary bool) *clusterNode {
		return &clusterNode{Server: server, Shard: shard, Primary: primary, addr: "127.0.0.1:1" + server[len(server)-1:]}
	}

	// One shard, a replica: the old replica goes first, replaced by a new
	// replica; then the old primary, failed over to its replacement.
	oldR, oldP := node("n1", 0, false), node("n0", 0, true)
	other := node("n9", 1, true)
	newR := node("n2", 0, false)
	snap := &clusterRecord{Nodes: []*clusterNode{oldP, other, newR}}
	c.retireNode(snap, oldR)
	newP := node("n3", 0, true)
	snap.Nodes = []*clusterNode{other, newR, newP}
	c.retireNode(snap, oldP)
	// No replica: the old primary leads to the new primary.
	solo, soloNew := node("s0", 0, false), node("s1", 0, true)
	c.retireNode(&clusterRecord{Nodes: []*clusterNode{soloNew}}, solo)
	want := []string{"n1->n2 " + clusterDrain.String(), "n0->n2 " + clusterDrain.String(), "s0->s1 " + clusterDrain.String()}
	if fmt.Sprint(rt.retired) != fmt.Sprint(want) || len(rt.removed) != 0 {
		t.Errorf("retired %v, removed %v; want retired %v, nothing removed", rt.retired, rt.removed, want)
	}

	// CLUSTER_DISABLED: removed at once.
	rt.retired, rt.removed = nil, nil
	sd := &clusterRecord{Valkey: &valkeyFields{Mode: "CLUSTER_DISABLED"}, Nodes: []*clusterNode{newP}}
	c.retireNode(sd, oldP)
	if len(rt.retired) != 0 || fmt.Sprint(rt.removed) != "[n0]" {
		t.Errorf("CLUSTER_DISABLED: retired %v, removed %v; want n0 removed", rt.retired, rt.removed)
	}

	// A runtime that cannot retire: removed at once.
	g := &gatedNodes{started: map[string]int64{}}
	c.rt = g
	c.retireNode(&clusterRecord{Nodes: []*clusterNode{newR, newP}}, oldP)
	if fmt.Sprint(g.removed) != "[n0]" {
		t.Errorf("without a NodeRetirer: removed %v, want [n0]", g.removed)
	}
}
