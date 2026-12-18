package redisadmin

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// thirds and quarters are the layouts a create spreads over three and
// four shards.
var (
	thirds   = [][][2]int{{{0, 5460}}, {{5461, 10922}}, {{10923, 16383}}}
	quarters = [][][2]int{{{0, 4095}}, {{4096, 8191}}, {{8192, 12287}}, {{12288, 16383}}}
)

// downShards stops every node of shards and runs the checks failAfter+1
// times, as watchClusters does.
func (d *ccCluster) downShards(shards ...int) {
	for _, sh := range shards {
		d.f.setDown(true, d.servers[2*sh], d.servers[2*sh+1])
	}
	for i := 0; i < failAfter+1; i++ {
		d.check()
	}
}

// state is server's CLUSTER INFO cluster_state, and CLUSTER SHARDS'
// slots as it sees them.
func (d *ccCluster) state(t *testing.T, server string) (string, [][2]int) {
	t.Helper()
	n := d.f.node(server)
	cl := ccConn{d.f, n.addr}
	ctx := context.Background()
	st := known(ctx, cl, "cluster_state")
	r := &clusterRecord{}
	owned, err := d.c.ownedSlots(ctx, r, &clusterNode{addr: n.addr, Server: server})
	if err != nil {
		t.Fatal(err)
	}
	var all []int
	for _, s := range owned {
		all = append(all, s...)
	}
	return st, slotRuns(all)
}

// releases are the DELSLOTSRANGE lines sent, sorted.
func (d *ccCluster) releases() []string {
	var out []string
	for _, line := range d.f.sentTo(d.servers...) {
		if strings.Contains(line, "DELSLOTSRANGE") {
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out
}

// TestClusterMinorityTwoShards3194 (#3194): a CLUSTER mode instance of two
// shards with a replica each, both nodes of shard 0 down. Shard 1's nodes,
// a minority of the primaries holding slots (one of two), say the cluster
// is down (Valkey's minority partition); the checks have them release
// shard 0's slots, after which they say ok and see only shard 1's slots,
// so shard 1 serves ("each shard is designed to fail independently").
// Nothing is sent to shard 0's nodes, nothing is released before the
// shard is found failed, and the release is sent once. Shard 0's nodes
// started again rejoin with their slots (#3184), and every node sees every
// slot served again.
func TestClusterMinorityTwoShards3194(t *testing.T) {
	d := newCCCluster(t, "", even)
	logs := captureLog(t)
	d.check()
	before := d.shard1()
	d.f.setDown(true, d.servers[:2]...)
	for i := 0; i < failAfter-1; i++ {
		d.check()
	}
	if got := d.releases(); len(got) != 0 {
		t.Fatalf("released before shard 0 was found failed: %v", got)
	}
	if st, _ := d.state(t, d.servers[2]); st != "fail" {
		t.Fatalf("shard 1's primary says %q with shard 0 down; the fake's minority partition says fail", st)
	}
	for i := 0; i < 5; i++ {
		d.check()
	}
	want := []string{d.servers[2] + " CLUSTER DELSLOTSRANGE 0 8191", d.servers[3] + " CLUSTER DELSLOTSRANGE 0 8191"}
	if got := d.releases(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("released %v; want %v", got, want)
	}
	for _, s := range d.servers[2:] {
		st, slots := d.state(t, s)
		if st != "ok" || fmt.Sprint(slots) != "[[8192 16383]]" {
			t.Errorf("node %s of shard 1: cluster_state %q, sees slots %v; want ok, only shard 1's", s, st, slots)
		}
	}
	if sent := d.f.sentTo(d.servers[:2]...); len(sent) != 0 {
		t.Errorf("sent to shard 0's down nodes: %v", sent)
	}
	if !strings.Contains(logs(), "#3194") {
		t.Errorf("the release is not logged:\n%s", logs())
	}
	d.f.restart(d.servers[:2]...)
	d.heal(t, logs)
	d.undisturbed(t, before, want...)
	if got := d.releases(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("released %v by the rejoin; want only %v", got, want)
	}
}

// TestClusterMajorityKept3194: with three shards and shard 0 down, the
// other two are a majority and say ok: nothing is released, and their
// nodes keep shard 0's slots on its primary, so its keys answer MOVED to
// it (#3188).
func TestClusterMajorityKept3194(t *testing.T) {
	d := newCCCluster(t, "", thirds)
	d.check()
	d.downShards(0)
	for i := 0; i < 3; i++ {
		d.check()
	}
	if got := d.releases(); len(got) != 0 {
		t.Fatalf("released with a majority serving: %v", got)
	}
	for _, s := range d.servers[2:] {
		if st, slots := d.state(t, s); st != "ok" || fmt.Sprint(slots) != "[[0 16383]]" {
			t.Errorf("node %s: cluster_state %q, sees slots %v; want ok and every slot", s, st, slots)
		}
	}
}

// TestClusterHalfOrMoreDown3194: half the shards down (two of four), or
// more (two of three): the nodes still serving release every dark shard's
// slots and say ok, seeing only their own shards' slots.
func TestClusterHalfOrMoreDown3194(t *testing.T) {
	for _, tc := range []struct {
		what   string
		layout [][][2]int
		down   []int
		keep   string
	}{
		{"two of four", quarters, []int{0, 2}, "[[4096 8191] [12288 16383]]"},
		{"two of three", thirds, []int{1, 2}, "[[0 5460]]"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			d := newCCCluster(t, "", tc.layout)
			logs := captureLog(t)
			d.check()
			d.downShards(tc.down...)
			isDown := map[int]bool{}
			for _, sh := range tc.down {
				isDown[sh] = true
			}
			for k, s := range d.servers {
				if isDown[k/2] {
					if sent := d.f.sentTo(s); len(sent) != 0 {
						t.Errorf("sent to down node %s: %v", s, sent)
					}
					continue
				}
				if st, slots := d.state(t, s); st != "ok" || fmt.Sprint(slots) != tc.keep {
					t.Errorf("node %s: cluster_state %q, sees slots %v; want ok, %s\n%s", s, st, slots, tc.keep, logs())
				}
			}
		})
	}
}

// TestClusterPrimaryDownReplicaPromoted3194: a shard whose primary is down
// but whose replica answers is not dark: its replica is promoted (#1910)
// and nothing is released.
func TestClusterPrimaryDownReplicaPromoted3194(t *testing.T) {
	d := newCCCluster(t, "", even)
	logs := captureLog(t)
	d.check()
	d.f.setDown(true, d.servers[0])
	for i := 0; i < failAfter+3; i++ {
		d.check()
	}
	if got := d.releases(); len(got) != 0 {
		t.Errorf("released with shard 0's replica answering: %v", got)
	}
	if !d.sent(d.servers[1], "CLUSTER FAILOVER TAKEOVER") {
		t.Errorf("shard 0's replica was not promoted: %v\n%s", d.f.sentTo(d.servers...), logs())
	}
}

// TestMinorityDarkSlots3194: Valkey's majority, (size / 2) + 1 of the
// primaries holding slots, decides; a primary with no slots does not
// count.
func TestMinorityDarkSlots3194(t *testing.T) {
	r := func(lo, hi int) []int { return runSlots([][2]int{{lo, hi}}) }
	for _, tc := range []struct {
		what  string
		owned map[string][]int
		dark  map[string]bool
		want  string
	}{
		{"one of two dark", map[string][]int{"a": r(0, 2), "b": r(3, 5)}, map[string]bool{"a": true}, "[[0 2]]"},
		{"one of three dark", map[string][]int{"a": r(0, 2), "b": r(3, 5), "c": r(6, 8)}, map[string]bool{"a": true}, "[]"},
		{"two of three dark", map[string][]int{"a": r(0, 2), "b": r(3, 5), "c": r(6, 8)}, map[string]bool{"a": true, "c": true}, "[[0 2] [6 8]]"},
		{"two of four dark", map[string][]int{"a": r(0, 1), "b": r(2, 3), "c": r(4, 5), "d": r(6, 7)}, map[string]bool{"b": true, "d": true}, "[[2 3] [6 7]]"},
		{"one of four dark", map[string][]int{"a": r(0, 1), "b": r(2, 3), "c": r(4, 5), "d": r(6, 7)}, map[string]bool{"b": true}, "[]"},
		{"dark already released", map[string][]int{"a": nil, "b": r(3, 5)}, map[string]bool{"a": true}, "[]"},
		{"every primary dark", map[string][]int{"a": r(0, 2), "b": r(3, 5)}, map[string]bool{"a": true, "b": true}, "[]"},
		{"one shard", map[string][]int{"a": r(0, 5)}, map[string]bool{"a": true}, "[]"},
		{"none dark", map[string][]int{"a": r(0, 2), "b": r(3, 5)}, map[string]bool{}, "[]"},
	} {
		got := fmt.Sprint(slotRuns(minorityDarkSlots(tc.owned, tc.dark)))
		if got != tc.want {
			t.Errorf("%s: %s, want %s", tc.what, got, tc.want)
		}
	}
}

// TestClusterNodesKeepValkeyMinorityRule3194: nothing is set on the nodes
// to change Valkey's own rule: the nodes keep cluster-allow-reads-when-down
// at Valkey's default, and cluster-require-full-coverage no (#3188).
func TestClusterNodesKeepValkeyMinorityRule3194(t *testing.T) {
	cfg := (&clusterRecord{Valkey: &valkeyFields{Mode: "CLUSTER"}}).spec("srv").Configs
	if _, ok := cfg["cluster-allow-reads-when-down"]; ok || cfg["cluster-require-full-coverage"] != "no" {
		t.Errorf("configs %v", cfg)
	}
}
