package redisadmin

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
)

// ccCluster is a CLUSTER mode instance of two shards (one for each range
// list of its layout) with a replica each, its nodes fakes
// (switchoverdown3175_test.go), formed with layout.
type ccCluster struct {
	f    *ccNodes
	c    *clusters
	name string
	hs   map[string]*nodeHealth
	// servers are shard 0's primary and replica, then shard 1's.
	servers []string
}

func newCCCluster(t *testing.T, persistence string, layout [][][2]int) *ccCluster {
	t.Helper()
	s, _ := newHA(t)
	f := newCCNodes()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := &clusters{valkey: true, rt: f, dial: func(addr, _, _ string) ClusterNode { return ccConn{f, addr} },
		api: s, now: s.now, bg: ctx, byName: map[string]*clusterRecord{}, busy: map[string]string{}}
	s.valkey = c
	name := ccParent + "/instances/cc-r"
	base := ValkeyServerBase(name)
	rec := &clusterRecord{Name: name, UID: newUID(), ShardCount: int32(len(layout)), ReplicaCount: 1, state: clusterpb.Cluster_ACTIVE,
		Valkey: &valkeyFields{Mode: "CLUSTER", NodeType: "SHARED_CORE_NANO", Persistence: persistence}}
	d := &ccCluster{f: f, c: c, name: name, hs: map[string]*nodeHealth{}}
	var all []*ccNode
	for k := 0; k < 2*len(layout); k++ {
		server := fmt.Sprintf("%s-%d", base, k)
		n := f.add(server, k+1)
		all = append(all, n)
		d.servers = append(d.servers, server)
		rec.Nodes = append(rec.Nodes, &clusterNode{Server: server, Shard: k / 2, Primary: k%2 == 0, addr: n.addr, podIP: n.podIP, port: 7000, id: n.id})
	}
	f.mu.Lock()
	for _, n := range all {
		for _, o := range all {
			n.knows[o.id] = true
		}
	}
	for sh := range layout {
		p, r := all[2*sh], all[2*sh+1]
		p.slots, p.ranges, p.keys = true, append([][2]int(nil), layout[sh]...), 5
		r.replicates, r.keys = p.id, 5
	}
	f.mu.Unlock()
	c.byName[name] = rec
	return d
}

// even is the layout a create spreads.
var even = [][][2]int{{{0, 8191}}, {{8192, 16383}}}

// check runs the health check once, and its repair when due, as
// watchClusters does.
func (d *ccCluster) check() {
	ctx := context.Background()
	if d.c.checkCluster(ctx, d.name, d.hs, 10*time.Millisecond) {
		d.c.repairCluster(ctx, d.name, d.hs)
	}
}

// heal runs the checks until the cluster is formed as before, or fails.
func (d *ccCluster) heal(t *testing.T, logs func() string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		d.check()
		if d.formedAsBefore() == "" && !d.c.isReforming(d.name) {
			return
		}
	}
	t.Fatalf("the cluster was not formed again: %s\n%s", d.formedAsBefore(), logs())
}

// formedAsBefore is what about the nodes is not a formed cluster of the
// record's roles, IDs and slot layout, "" for nothing.
func (d *ccCluster) formedAsBefore() string {
	d.c.mu.Lock()
	rec := d.c.byName[d.name]
	layout := rec.slotLayout()
	var nodes []clusterNode
	for _, n := range rec.Nodes {
		nodes = append(nodes, *n)
	}
	d.c.mu.Unlock()
	var problems []string
	ids := map[int]string{}
	for _, n := range nodes {
		if n.Primary {
			ids[n.Shard] = n.id
		}
	}
	for _, n := range nodes {
		got := d.f.node(n.Server)
		if got.id != n.id {
			problems = append(problems, fmt.Sprintf("%s: id %s, kept %s", n.Server, got.id, n.id))
		}
		if len(got.knows) != len(nodes) {
			problems = append(problems, fmt.Sprintf("%s knows %d nodes", n.Server, len(got.knows)))
		}
		if len(got.released) != 0 {
			problems = append(problems, fmt.Sprintf("%s sees slots released %v", n.Server, got.released))
		}
		if n.Primary {
			if want := fmt.Sprint(layout[n.Shard]); fmt.Sprint(slotRuns(runSlots(got.ranges))) != want || got.replicates != "" {
				problems = append(problems, fmt.Sprintf("primary %s: slots %v, want %s; replicates %q", n.Server, got.ranges, want, got.replicates))
			}
		} else if got.replicates != ids[n.Shard] || len(got.ranges) != 0 {
			problems = append(problems, fmt.Sprintf("replica %s replicates %q, want %q; slots %v", n.Server, got.replicates, ids[n.Shard], got.ranges))
		}
	}
	return strings.Join(problems, "; ")
}

// restartAll starts every node again: new identities, no peers, no
// slots; with keys, each primary loaded keys from its files and took
// claimed, the slots of those keys, as Valkey does at a start.
func (d *ccCluster) restartAll(keys bool, claimed [][][2]int) {
	d.f.restart(d.servers...)
	if !keys {
		return
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	for k, s := range d.servers {
		n := d.f.bySrv[s]
		n.keys = 3
		if k%2 == 0 {
			n.ranges = append([][2]int(nil), claimed[k/2]...)
			n.slots = true
		} else {
			// A replica loads its own files too, and takes their slots.
			n.ranges = append([][2]int(nil), claimed[k/2]...)
			n.slots = true
		}
	}
}

func (d *ccCluster) sent(server, cmd string) bool {
	for _, line := range d.f.sentTo(server) {
		if strings.HasPrefix(line, server+" "+cmd) {
			return true
		}
	}
	return false
}

// TestClusterAllNodesRestartNoPersistence3180 (#3180): every node of a
// CLUSTER mode instance without persistence started again, with new
// identities and no slots. Nothing can rejoin through a node that kept its
// identity, so the health check forms the cluster again: every node is
// emptied and reset, the primaries hold their shards' slots as before, the
// replicas replicate them, and the record keeps the new IDs.
func TestClusterAllNodesRestartNoPersistence3180(t *testing.T) {
	d := newCCCluster(t, "", even)
	logs := captureLog(t)
	d.check()
	d.restartAll(false, nil)
	d.heal(t, logs)
	for _, s := range d.servers {
		for _, cmd := range []string{"FLUSHALL", "CLUSTER RESET HARD"} {
			if !d.sent(s, cmd) {
				t.Errorf("node %s was not sent %s", s, cmd)
			}
		}
		if n := d.f.node(s); n.keys != 0 {
			t.Errorf("node %s kept %d keys without persistence", s, n.keys)
		}
	}
	for _, want := range []string{"every node started again with a new identity", "formed again after every node started again"} {
		if !strings.Contains(logs(), want) {
			t.Errorf("the log does not say %q:\n%s", want, logs())
		}
	}
	d.c.mu.Lock()
	busy := len(d.c.busy)
	d.c.mu.Unlock()
	if busy != 0 {
		t.Error("busy marks left after the repair")
	}
	// Healthy again: the checks find nothing to repair.
	before := len(d.f.sentTo(d.servers...))
	d.check()
	if after := d.f.sentTo(d.servers...); len(after) != before {
		t.Errorf("a check of the formed cluster sent %v", after[before:])
	}
}

// TestClusterAllNodesRestartPersistence3180: with RDB or AOF persistence,
// each shard's primary keeps what it loaded from its files: it is neither
// emptied nor reset, keeps the slots it took for its keys, and is given
// the rest of its shard's; the replicas, which loaded and took slots too,
// are emptied and reset, and replicate it.
func TestClusterAllNodesRestartPersistence3180(t *testing.T) {
	for _, mode := range []string{"RDB", "AOF"} {
		t.Run(mode, func(t *testing.T) {
			d := newCCCluster(t, `{"mode":"`+mode+`"}`, even)
			logs := captureLog(t)
			d.check()
			d.restartAll(true, [][][2]int{{{5, 9}, {300, 300}}, {{9000, 9010}}})
			d.heal(t, logs)
			for k, s := range d.servers {
				n := d.f.node(s)
				if k%2 == 0 {
					if d.sent(s, "FLUSHALL") || d.sent(s, "CLUSTER RESET") || n.keys != 3 {
						t.Errorf("primary %s: emptied or reset (keys %d):\n%v", s, n.keys, d.f.sentTo(s))
					}
					for _, line := range d.f.sentTo(s) {
						if strings.Contains(line, "ADDSLOTSRANGE 5 ") || strings.Contains(line, "ADDSLOTSRANGE 9000 ") {
							t.Errorf("primary %s was given a slot it took itself: %s", s, line)
						}
					}
				} else if !d.sent(s, "FLUSHALL") || !d.sent(s, "CLUSTER RESET HARD") || n.keys != 0 {
					t.Errorf("replica %s not emptied and reset (keys %d)", s, n.keys)
				}
			}
		})
	}
}

// TestClusterAllNodesRestartWaitsForEveryNode3180: while a node has not
// started again, nothing is sent to the nodes that have; once it has, the
// cluster is formed again.
func TestClusterAllNodesRestartWaitsForEveryNode3180(t *testing.T) {
	d := newCCCluster(t, "", even)
	logs := captureLog(t)
	d.check()
	d.f.setDown(true, d.servers...)
	for i := 0; i < failAfter+1; i++ {
		d.check()
	}
	d.f.restart(d.servers[:3]...)
	d.f.setDown(true, d.servers[3])
	for i := 0; i < 3; i++ {
		d.check()
	}
	if sent := d.f.sentTo(d.servers...); len(sent) != 0 {
		t.Fatalf("sent while a node is down: %v", sent)
	}
	d.f.restart(d.servers[3])
	d.heal(t, logs)
}

// TestClusterAllNodesRestartRecordedLayout3180: the health check records
// the slot layout of a healthy cluster, as a migration placed it (not the
// even spread), and the cluster is formed again with it.
func TestClusterAllNodesRestartRecordedLayout3180(t *testing.T) {
	layout := [][][2]int{{{0, 99}, {8192, 16383}}, {{100, 8191}}}
	d := newCCCluster(t, "", layout)
	logs := captureLog(t)
	d.check()
	d.c.mu.Lock()
	got := fmt.Sprint(d.c.byName[d.name].SlotLayout)
	d.c.mu.Unlock()
	if got != fmt.Sprint(layout) {
		t.Fatalf("recorded layout %s, want %v", got, layout)
	}
	d.restartAll(false, nil)
	d.heal(t, logs)
}

// TestClusterAllNodesRestartRetried3180: a reform that fails half way is
// tried again at the next check, although the nodes then answer with the
// IDs the record took: the primaries that keep their keys forget the
// peers the failed attempt introduced.
func TestClusterAllNodesRestartRetried3180(t *testing.T) {
	d := newCCCluster(t, `{"mode":"RDB"}`, even)
	logs := captureLog(t)
	d.check()
	d.restartAll(true, [][][2]int{{{1, 1}}, {{10000, 10000}}})
	d.f.mu.Lock()
	d.f.failRepl = 1
	d.f.mu.Unlock()
	d.check()
	if !d.c.isReforming(d.name) {
		t.Fatalf("a failed reform is not to be tried again:\n%s", logs())
	}
	d.heal(t, logs)
	if !strings.Contains(logs(), "trying again") {
		t.Errorf("the failed attempt is not logged:\n%s", logs())
	}
	for _, s := range []string{d.servers[0], d.servers[2]} {
		if !d.sent(s, "CLUSTER FORGET") {
			t.Errorf("primary %s did not forget the failed attempt's peers", s)
		}
	}
}

// TestClusterDetachedWhileDownRestart3180: a CLUSTER mode former primary
// detached while still down after a switchover that found it unavailable
// (#3175) is checked again; its nodes coming back with new identities are
// formed again, writes allowed, keeping what they loaded with persistence
// and emptied without.
func TestClusterDetachedWhileDownRestart3180(t *testing.T) {
	for _, persistence := range []string{"", `{"mode":"AOF"}`} {
		t.Run(fmt.Sprintf("persistence=%q", persistence), func(t *testing.T) {
			d := newCCPair(t)
			logs := captureLog(t)
			d.c.mu.Lock()
			d.c.byName[d.pname].Valkey.Persistence = persistence
			d.c.mu.Unlock()
			pn := d.nodes(d.pname)
			d.f.setDown(true, pn...)
			if err := d.update(t, d.sname, "PRIMARY", d.pname); err != nil {
				t.Fatal(err)
			}
			if err := d.update(t, d.pname, "NONE"); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, n := range d.c.clusterModeNames() {
				found = found || n == d.pname
			}
			if !found {
				t.Fatal("the detached former primary is not checked")
			}
			d.f.restart(pn...)
			d.f.mu.Lock()
			for _, s := range pn {
				d.f.bySrv[s].keys, d.f.bySrv[s].ranges, d.f.bySrv[s].slots = 4, [][2]int{{0, 50}}, true
			}
			d.f.mu.Unlock()
			hs := map[string]*nodeHealth{}
			ctx := context.Background()
			formed := func() bool {
				p, r := d.f.node(pn[0]), d.f.node(pn[1])
				return fmt.Sprint(slotRuns(runSlots(p.ranges))) == "[[0 16383]]" && r.replicates == p.id && len(p.knows) == 2 && !d.c.isReforming(d.pname)
			}
			for end := time.Now().Add(10 * time.Second); !formed(); {
				if time.Now().After(end) {
					t.Fatalf("not formed again: %+v %+v\n%s", d.f.node(pn[0]), d.f.node(pn[1]), logs())
				}
				if d.c.checkCluster(ctx, d.pname, hs, 10*time.Millisecond) {
					d.c.repairCluster(ctx, d.pname, hs)
				}
			}
			p, r := d.f.node(pn[0]), d.f.node(pn[1])
			wantKeys := 0
			if persistence != "" {
				wantKeys = 4
			}
			if p.keys != wantKeys || r.keys != 0 {
				t.Errorf("keys: primary %d (want %d), replica %d (want 0)", p.keys, wantKeys, r.keys)
			}
			for _, n := range []ccNode{p, r} {
				if refusesWrites(n.acl["default"]) {
					t.Errorf("node %s of the detached instance refuses writes: %v", n.server, n.acl["default"])
				}
			}
		})
	}
}
