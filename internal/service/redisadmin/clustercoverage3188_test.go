package redisadmin

import (
	"context"
	"testing"
	"time"
)

// TestClusterNodesNotFullCoverage3188 (#3188): a cluster-mode node, a
// Memorystore for Valkey CLUSTER mode instance's and a Redis cluster's,
// runs with cluster-require-full-coverage no, so a shard with no serving
// node leaves the others serving ("each shard is designed to fail
// independently"); whatever the user's configs. A CLUSTER_DISABLED
// instance's nodes run without cluster mode.
func TestClusterNodesNotFullCoverage3188(t *testing.T) {
	for _, tc := range []struct {
		what string
		r    *clusterRecord
		want string
	}{
		{"valkey cluster", &clusterRecord{Valkey: &valkeyFields{Mode: "CLUSTER"}}, "no"},
		{"valkey cluster with configs", &clusterRecord{Valkey: &valkeyFields{Mode: "CLUSTER"},
			RedisConfigs: map[string]string{"maxmemory-policy": "allkeys-lru"}}, "no"},
		{"redis cluster", &clusterRecord{}, "no"},
		{"redis cluster with persistence and TLS", &clusterRecord{TransitCA: "ca"}, "no"},
		{"valkey cluster disabled", &clusterRecord{Valkey: &valkeyFields{Mode: "CLUSTER_DISABLED"}}, ""},
	} {
		cfg := tc.r.spec("srv").Configs
		if got := cfg["cluster-require-full-coverage"]; got != tc.want {
			t.Errorf("%s: cluster-require-full-coverage %q, want %q", tc.what, got, tc.want)
		}
		if _, ok := cfg["cluster-allow-reads-when-down"]; ok {
			t.Errorf("%s: cluster-allow-reads-when-down set (%q); Valkey's default (no) applies", tc.what, cfg["cluster-allow-reads-when-down"])
		}
		if tc.want != "" && cfg["cluster-enabled"] != "yes" {
			t.Errorf("%s: cluster-enabled %q", tc.what, cfg["cluster-enabled"])
		}
	}
}

// TestClusterCoverageNotUserSettable3188: neither coverage setting is a
// configuration Memorystore lets a user set (supported-instance-
// configurations, Valkey's and Redis Cluster's), so both are refused.
func TestClusterCoverageNotUserSettable3188(t *testing.T) {
	for _, k := range []string{"cluster-require-full-coverage", "cluster-allow-reads-when-down"} {
		if err := checkValkeyConfigs(map[string]string{k: "yes"}); err == nil {
			t.Errorf("engine_configs %s accepted", k)
		}
		if err := checkClusterConfigs(map[string]string{k: "yes"}); err == nil {
			t.Errorf("redis_configs %s accepted", k)
		}
	}
}

// TestInfoCovered3188: a node says every slot is served when the cluster
// is ok, every slot assigned and none on a failed node; cluster_state:ok
// alone (which a node without full coverage says with a shard down, or
// before it learned who serves every slot) is not enough.
func TestInfoCovered3188(t *testing.T) {
	info := func(state, assigned, fail string) string {
		return "cluster_state:" + state + "\r\ncluster_slots_assigned:" + assigned + "\r\ncluster_slots_ok:" + assigned +
			"\r\ncluster_slots_pfail:0\r\ncluster_slots_fail:" + fail + "\r\ncluster_known_nodes:6\r\n"
	}
	for _, tc := range []struct {
		info string
		want bool
	}{
		{info("ok", "16384", "0"), true},
		{info("ok", "10923", "0"), false},    // a slot range not yet learned
		{info("ok", "16384", "5461"), false}, // a shard down
		{info("fail", "16384", "0"), false},  // a minority partition
		{info("fail", "0", "0"), false},      // a node alone, reset
		{"cluster_state:ok\r\n", false},
		{"", false},
	} {
		if got := infoCovered(tc.info); got != tc.want {
			t.Errorf("infoCovered(%q) = %v, want %v", tc.info, got, tc.want)
		}
	}
}

// TestSettleWaitsForEverySlot3188: settle, which a create, a scaling, a
// failover's and a rejoin's steps wait on, does not end while a node says
// ok without seeing every slot served; it ends once it does.
func TestSettleWaitsForEverySlot3188(t *testing.T) {
	d := newCCCluster(t, "", even)
	d.f.mu.Lock()
	d.f.uncovered = map[string]bool{d.servers[3]: true}
	d.f.mu.Unlock()
	d.c.mu.Lock()
	r := d.c.byName[d.name]
	d.c.mu.Unlock()
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { done <- d.c.settle(ctx, r, r.Nodes) }()
	select {
	case err := <-done:
		t.Fatalf("settle ended (%v) while node %s sees half the slots served", err, d.servers[3])
	case <-time.After(time.Second):
	}
	d.f.mu.Lock()
	d.f.uncovered = nil
	d.f.mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("settle did not end once every node sees every slot served")
	}
}

// TestClusterRejoinUncoveredFormedAgain3188: a cluster-mode former primary
// whose nodes kept their identities, but one of which does not see every
// slot served, is formed again before it is linked, as one whose cluster
// says fail was with cluster-require-full-coverage yes (#3175).
func TestClusterRejoinUncoveredFormedAgain3188(t *testing.T) {
	d := newCCPair(t)
	pn := d.nodes(d.pname)
	d.f.setDown(true, pn...)
	if err := d.update(t, d.sname, "PRIMARY", d.pname); err != nil {
		t.Fatal(err)
	}
	d.f.mu.Lock()
	d.f.uncovered = map[string]bool{pn[1]: true}
	d.f.mu.Unlock()
	d.f.setDown(false, pn...)
	logs := captureLog(t)
	go func() {
		// Every slot served once the cluster is formed again.
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if len(d.f.sentTo(pn[1])) > 0 {
				d.f.mu.Lock()
				d.f.uncovered = nil
				d.f.mu.Unlock()
				return
			}
		}
	}()
	d.c.rejoinHeld(context.Background(), false)
	select {
	case <-d.linked:
	case <-time.After(10 * time.Second):
		t.Fatalf("the former primary was not linked:\n%s", logs())
	}
	waitFor(t, "the rejoin to end", func() bool { return !d.pending() })
	reset := false
	for _, line := range d.f.sentTo(pn...) {
		if line == pn[1]+" CLUSTER RESET HARD" {
			reset = true
		}
	}
	if !reset {
		t.Errorf("a former primary with a node not seeing every slot served was not formed again: %v\n%s", d.f.sentTo(pn...), logs())
	}
}
