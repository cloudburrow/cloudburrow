package redisadmin

import (
	"fmt"
	"strings"
	"testing"
)

// restartShard0 starts shard 0's primary and replica again, shard 1's
// nodes kept: new identities, no peers, no slots; with keys, each loaded
// keys from its files and took claimed, the slots of those keys, as Valkey
// does at a start (#3184).
func (d *ccCluster) restartShard0(keys bool, claimed [][2]int) {
	d.f.restart(d.servers[:2]...)
	if !keys {
		return
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	for _, s := range d.servers[:2] {
		n := d.f.bySrv[s]
		n.keys, n.ranges, n.slots = 3, append([][2]int(nil), claimed...), true
	}
}

// shard1 is shard 1's nodes as they are.
func (d *ccCluster) shard1() []ccNode {
	return []ccNode{d.f.node(d.servers[2]), d.f.node(d.servers[3])}
}

// undisturbed fails t when shard 1's nodes are not as before: the same
// IDs, keys and slots, nothing sent to them but the forgetting of shard
// 0's old identities, the meeting of its new ones, reads, and also (the
// lines also allows: #3194's releases of shard 0's slots).
func (d *ccCluster) undisturbed(t *testing.T, before []ccNode, also ...string) {
	t.Helper()
	for k, got := range d.shard1() {
		b := before[k]
		if got.id != b.id || got.keys != b.keys || fmt.Sprint(got.ranges) != fmt.Sprint(b.ranges) || got.replicates != b.replicates {
			t.Errorf("shard 1 node %s disturbed: id %s keys %d slots %v replicates %q; before id %s keys %d slots %v replicates %q",
				got.server, got.id, got.keys, got.ranges, got.replicates, b.id, b.keys, b.ranges, b.replicates)
		}
		allowed := map[string]bool{}
		for _, line := range also {
			allowed[line] = true
		}
		for _, line := range d.f.sentTo(got.server) {
			if allowed[line] {
				continue
			}
			cmd := strings.Fields(strings.TrimPrefix(line, got.server+" "))
			ok := len(cmd) >= 2 && (cmd[0] == "CLUSTER" && (cmd[1] == "FORGET" || cmd[1] == "MEET" || cmd[1] == "NODES") ||
				cmd[0] == "INFO" && cmd[1] == "replication")
			if !ok {
				t.Errorf("shard 1 node %s was sent %s", got.server, line)
			}
		}
	}
}

// TestClusterOneShardRestartNoPersistence3184 (#3184): both nodes of
// shard 0 of a CLUSTER mode instance without persistence started again,
// shard 1 healthy. They rejoin through a node of shard 1 (not through each
// other: neither knows the cluster), shard 0's primary serves its slots
// again, empty, its replica replicates it, and shard 1 is not disturbed.
func TestClusterOneShardRestartNoPersistence3184(t *testing.T) {
	d := newCCCluster(t, "", even)
	logs := captureLog(t)
	d.check()
	before := d.shard1()
	d.restartShard0(false, nil)
	d.heal(t, logs)
	d.undisturbed(t, before)
	if !d.sent(d.servers[2], "CLUSTER MEET") {
		t.Errorf("shard 0's nodes did not rejoin through shard 1's primary: %v", d.f.sentTo(d.servers...))
	}
	if d.sent(d.servers[1], "CLUSTER MEET") || d.sent(d.servers[0], "CLUSTER MEET") {
		t.Errorf("a node that started again was used to rejoin through")
	}
	if p, r := d.f.node(d.servers[0]), d.f.node(d.servers[1]); p.keys != 0 || r.keys != 0 {
		t.Errorf("shard 0 keys %d, %d without persistence", p.keys, r.keys)
	}
	if !strings.Contains(logs(), "started again and rejoined the cluster") {
		t.Errorf("the rejoin is not logged:\n%s", logs())
	}
	// Healthy again: the checks find nothing to repair.
	n := len(d.f.sentTo(d.servers...))
	d.check()
	if after := d.f.sentTo(d.servers...); len(after) != n {
		t.Errorf("a check of the healed cluster sent %v", after[n:])
	}
}

// TestClusterOneShardRestartPersistence3184: with RDB or AOF, shard 0's
// primary keeps what it loaded and the slots it took for those keys (no
// FLUSHALL, no reset, no ADDSLOTSRANGE of a slot it holds, which Valkey
// refuses "already busy") and is given the rest of its shard's; its
// replica, which loaded keys and took slots too, is emptied and reset
// before CLUSTER REPLICATE, which refuses a node with keys or slots.
func TestClusterOneShardRestartPersistence3184(t *testing.T) {
	for _, mode := range []string{"RDB", "AOF"} {
		t.Run(mode, func(t *testing.T) {
			d := newCCCluster(t, `{"mode":"`+mode+`"}`, even)
			logs := captureLog(t)
			d.check()
			before := d.shard1()
			d.restartShard0(true, [][2]int{{5, 9}, {300, 300}})
			d.heal(t, logs)
			d.undisturbed(t, before)
			p, r := d.f.node(d.servers[0]), d.f.node(d.servers[1])
			if d.sent(p.server, "FLUSHALL") || d.sent(p.server, "CLUSTER RESET") || p.keys != 3 {
				t.Errorf("primary %s emptied or reset (keys %d):\n%v", p.server, p.keys, d.f.sentTo(p.server))
			}
			if !d.sent(r.server, "FLUSHALL") || !d.sent(r.server, "CLUSTER RESET HARD") || r.keys != 0 {
				t.Errorf("replica %s not emptied and reset (keys %d)", r.server, r.keys)
			}
		})
	}
}

// TestClusterOneShardRestartRecordedLayout3184: shard 0's slots come from
// the recorded layout (a migration's, not the even spread) when no node
// that kept its identity can tell which slots its old identity had.
func TestClusterOneShardRestartRecordedLayout3184(t *testing.T) {
	layout := [][][2]int{{{0, 99}, {8192, 16383}}, {{100, 8191}}}
	d := newCCCluster(t, "", layout)
	logs := captureLog(t)
	d.check()
	before := d.shard1()
	d.restartShard0(false, nil)
	d.heal(t, logs)
	d.undisturbed(t, before)
}

// TestClusterOneShardRestartWaits3184: while shard 0's replica has not
// started again, nothing is sent to its primary, which has; once it has,
// the shard rejoins. Meanwhile shard 1's nodes are only told, once, to
// release shard 0's slots, so they keep serving theirs (two shards, one
// down: a minority, #3194).
func TestClusterOneShardRestartWaits3184(t *testing.T) {
	d := newCCCluster(t, "", even)
	logs := captureLog(t)
	d.check()
	before := d.shard1()
	d.f.setDown(true, d.servers[:2]...)
	for i := 0; i < failAfter+1; i++ {
		d.check()
	}
	d.f.restart(d.servers[0])
	d.f.setDown(true, d.servers[1])
	for i := 0; i < 3; i++ {
		d.check()
	}
	released := []string{d.servers[2] + " CLUSTER DELSLOTSRANGE 0 8191", d.servers[3] + " CLUSTER DELSLOTSRANGE 0 8191"}
	if sent := d.f.sentTo(d.servers...); fmt.Sprint(sent) != fmt.Sprint(released) {
		t.Fatalf("sent while a node is down: %v; want only %v", sent, released)
	}
	d.f.restart(d.servers[1])
	d.heal(t, logs)
	d.undisturbed(t, before, released...)
}

// TestClusterOneShardRestartRetried3184: a rejoin that fails half way
// leaves the record's identities as they were, so the next check finds
// the nodes started again and the rejoin is tried again from the start;
// the primary that kept its keys forgets the peers the failed attempt
// introduced but the cluster's.
func TestClusterOneShardRestartRetried3184(t *testing.T) {
	d := newCCCluster(t, `{"mode":"AOF"}`, even)
	logs := captureLog(t)
	d.check()
	before := d.shard1()
	d.c.mu.Lock()
	oldIDs := []string{d.c.byName[d.name].Nodes[0].id, d.c.byName[d.name].Nodes[1].id}
	d.c.mu.Unlock()
	d.restartShard0(true, [][2]int{{1, 1}})
	d.f.mu.Lock()
	d.f.failRepl = 1
	d.f.mu.Unlock()
	d.check()
	d.c.mu.Lock()
	kept := []string{d.c.byName[d.name].Nodes[0].id, d.c.byName[d.name].Nodes[1].id}
	d.c.mu.Unlock()
	if fmt.Sprint(kept) != fmt.Sprint(oldIDs) {
		t.Fatalf("a failed rejoin changed the record's identities: %v, were %v", kept, oldIDs)
	}
	if !strings.Contains(logs(), "trying again") {
		t.Fatalf("the failed attempt is not logged:\n%s", logs())
	}
	d.heal(t, logs)
	d.undisturbed(t, before)
	if p := d.f.node(d.servers[0]); p.keys != 3 {
		t.Errorf("primary keys %d after a retried rejoin, want 3", p.keys)
	}
}

// TestClusterReplicaRestartPersistence3184: a replica alone started again,
// having loaded keys and taken their slots from its files: it is emptied
// and reset before it replicates its shard's primary, which keeps serving.
func TestClusterReplicaRestartPersistence3184(t *testing.T) {
	d := newCCCluster(t, `{"mode":"RDB"}`, even)
	logs := captureLog(t)
	d.check()
	p0 := d.f.node(d.servers[0])
	d.f.restart(d.servers[1])
	d.f.mu.Lock()
	n := d.f.bySrv[d.servers[1]]
	n.keys, n.ranges, n.slots = 3, [][2]int{{7, 7}}, true
	d.f.mu.Unlock()
	d.heal(t, logs)
	if p := d.f.node(d.servers[0]); p.id != p0.id || p.keys != p0.keys || d.sent(p.server, "FLUSHALL") {
		t.Errorf("shard 0's primary disturbed: %+v", p)
	}
	if r := d.f.node(d.servers[1]); !d.sent(r.server, "CLUSTER RESET HARD") || r.keys != 0 {
		t.Errorf("replica not emptied and reset: keys %d", r.keys)
	}
}
