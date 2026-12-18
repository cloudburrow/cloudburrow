package redisadmin

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
)

// ccNode is a fake cluster-mode node: its identity, the peers it knows,
// its slots, whom it replicates, and its ACL users.
type ccNode struct {
	server, addr, podIP string
	id                  string
	down                bool
	slots               bool
	knows               map[string]bool // node IDs, its own included
	replicates          string          // a primary's ID
	acl                 map[string][]any
	// ranges are the slots it holds (#3180), keys how many keys.
	ranges [][2]int
	keys   int
	// released are the slots this node was told no node holds (CLUSTER
	// DELSLOTSRANGE, #3194), by the ID of the node that held them.
	released map[string][][2]int
}

// ccNodes are fake cluster-mode nodes by address, a ClusterRuntime too,
// recording every command but a probe.
type ccNodes struct {
	mu    sync.Mutex
	byAdr map[string]*ccNode
	bySrv map[string]*ccNode
	ids   int
	sent  []string
	// failAdd fails that many CLUSTER ADDSLOTSRANGEs (#3180).
	failAdd int
	// failRepl fails that many CLUSTER REPLICATEs (#3180).
	failRepl int
	// uncovered are servers that say the cluster is ok with half the
	// slots assigned (#3188): what a node running with
	// cluster-require-full-coverage no says before it has learned who
	// serves every slot.
	uncovered map[string]bool
}

func newCCNodes() *ccNodes {
	return &ccNodes{byAdr: map[string]*ccNode{}, bySrv: map[string]*ccNode{}}
}

func (f *ccNodes) newID() string {
	f.ids++
	return fmt.Sprintf("id%02d", f.ids)
}

// add makes a node of server, formed: it knows ids, and has slots when
// primary.
func (f *ccNodes) add(server string, k int) *ccNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := &ccNode{server: server, addr: fmt.Sprintf("127.0.0.1:%d", 17000+k), podIP: fmt.Sprintf("10.0.0.%d", k), id: f.newID(),
		knows: map[string]bool{}, acl: map[string][]any{"default": {"on", "+@all"}}}
	n.knows[n.id] = true
	f.byAdr[n.addr], f.bySrv[server] = n, n
	return n
}

// restart starts servers again as a pod started again does: a new
// identity, no peers, no slots, the default user only.
func (f *ccNodes) restart(servers ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range servers {
		n := f.bySrv[s]
		n.down, n.id, n.slots, n.replicates, n.ranges, n.keys, n.released = false, f.newID(), false, "", nil, 0, nil
		n.knows = map[string]bool{n.id: true}
		n.acl = map[string][]any{"default": {"on", "+@all"}}
	}
}

func (f *ccNodes) setDown(down bool, servers ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range servers {
		f.bySrv[s].down = down
	}
}

func (f *ccNodes) node(server string) ccNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.bySrv[server]
}

func (f *ccNodes) sentTo(servers ...string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, line := range f.sent {
		for _, s := range servers {
			if strings.HasPrefix(line, s+" ") {
				out = append(out, line)
			}
		}
	}
	return out
}

func (f *ccNodes) StartClusterNode(_ context.Context, spec Spec) (string, string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.bySrv[spec.Server]
	if n == nil {
		return "", "", 0, fmt.Errorf("no node %s", spec.Server)
	}
	return n.addr, n.podIP, 7000, nil
}

func (f *ccNodes) Remove(context.Context, string) error { return nil }

type ccConn struct {
	f    *ccNodes
	addr string
}

func (c ccConn) Pipe(ctx context.Context, cmds [][]any) ([]any, error) {
	out := make([]any, len(cmds))
	for i, cmd := range cmds {
		v, err := c.Do(ctx, cmd...)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func (ccConn) Close() error { return nil }

func (c ccConn) Do(_ context.Context, args ...any) (any, error) {
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.byAdr[c.addr]
	if n == nil || n.down {
		return nil, errors.New("connection refused")
	}
	var words []string
	for _, a := range args {
		words = append(words, fmt.Sprint(a))
	}
	cmd := strings.ToUpper(strings.Join(words[:min(2, len(words))], " "))
	if cmd != "PING" && cmd != "CLUSTER MYID" && cmd != "CLUSTER INFO" && cmd != "ROLE" && cmd != "CLUSTER SHARDS" {
		f.sent = append(f.sent, n.server+" "+strings.Join(words, " "))
	}
	switch {
	case cmd == "PING":
		return "PONG", nil
	case cmd == "CLUSTER MYID":
		return n.id, nil
	case cmd == "CLUSTER INFO":
		state, assigned := "fail", 0
		if f.formed(n) {
			state, assigned = "ok", totalSlots
		}
		if f.uncovered[n.server] {
			state, assigned = "ok", totalSlots/2
		}
		// Valkey's minority partition (#3194): fewer than a majority of
		// the primaries holding slots, as n sees them, answer.
		if state == "ok" {
			size, reachable := 0, 0
			for _, o := range f.byAdr {
				if !n.knows[o.id] || o.replicates != "" || len(n.seen(o)) == 0 {
					continue
				}
				size++
				if !o.down {
					reachable++
				}
			}
			if size > 0 && reachable < size/2+1 {
				state = "fail"
			}
			for _, rs := range n.released {
				for _, rg := range rs {
					assigned -= rg[1] - rg[0] + 1
				}
			}
		}
		return fmt.Sprintf("cluster_state:%s\r\ncluster_slots_assigned:%d\r\ncluster_slots_ok:%d\r\ncluster_slots_pfail:0\r\ncluster_slots_fail:0\r\ncluster_known_nodes:%d\r\n",
			state, assigned, assigned, len(n.knows)), nil
	case cmd == "ROLE":
		if n.replicates != "" {
			return []any{"slave", "10.0.0.1", int64(7000), "connected", int64(0)}, nil
		}
		return []any{"master", int64(0), []any{}}, nil
	case cmd == "CLUSTER RESET":
		if n.keys > 0 && n.replicates == "" {
			return nil, errors.New("ERR CLUSTER RESET can't be called with master nodes containing keys")
		}
		n.id, n.slots, n.replicates, n.ranges, n.released = f.newID(), false, "", nil, nil
		n.knows = map[string]bool{n.id: true}
	case cmd == "CLUSTER DELSLOTSRANGE":
		// Valkey's: every slot of the range is released, whichever node
		// holds it; a range with a slot no node holds is refused (#3194).
		lo, _ := toInt(words[2])
		hi, _ := toInt(words[3])
		got := map[string][][2]int{}
		covered := 0
		for _, o := range f.byAdr {
			if !n.knows[o.id] {
				continue
			}
			for _, rg := range n.seen(o) {
				if a, b := max(lo, rg[0]), min(hi, rg[1]); a <= b {
					if o == n {
						return nil, errors.New("ERR the fake releases only another node's slots")
					}
					got[o.id] = append(got[o.id], [2]int{a, b})
					covered += b - a + 1
				}
			}
		}
		if covered != hi-lo+1 {
			return nil, fmt.Errorf("ERR Slot in %d-%d is already unassigned", lo, hi)
		}
		if n.released == nil {
			n.released = map[string][][2]int{}
		}
		for id, rs := range got {
			n.released[id] = append(n.released[id], rs...)
		}
	case cmd == "CLUSTER ADDSLOTSRANGE":
		if f.failAdd > 0 {
			f.failAdd--
			return nil, errors.New("ERR injected")
		}
		lo, _ := toInt(words[2])
		hi, _ := toInt(words[3])
		// A slot the node or a node it knows holds is busy (#3184).
		for _, o := range f.byAdr {
			if o != n && !n.knows[o.id] {
				continue
			}
			for _, rg := range o.ranges {
				if rg[0] <= hi && lo <= rg[1] {
					return nil, fmt.Errorf("ERR Slot %d is already busy", max(lo, rg[0]))
				}
			}
		}
		n.slots, n.ranges = true, append(n.ranges, [2]int{lo, hi})
	case cmd == "CLUSTER FAILOVER":
		// TAKEOVER (#3194's tests): the replica takes its primary's slots.
		for _, o := range f.byAdr {
			if o.id == n.replicates {
				n.ranges, n.slots, o.ranges, o.slots = o.ranges, true, nil, false
				o.replicates = n.id
			}
		}
		n.replicates = ""
	case cmd == "CLUSTER FORGET":
		delete(n.knows, words[2])
		delete(n.released, words[2])
	case cmd == "CLUSTER SHARDS":
		var out []any
		for _, o := range f.byAdr {
			if !n.knows[o.id] || o.replicates != "" || len(n.seen(o)) == 0 {
				continue
			}
			var slots []any
			for _, rg := range n.seen(o) {
				slots = append(slots, int64(rg[0]), int64(rg[1]))
			}
			out = append(out, []any{"slots", slots, "nodes", []any{[]any{"id", o.id, "role", "master"}}})
		}
		return out, nil
	case cmd == "CLUSTER MEET":
		for _, o := range f.byAdr {
			if o.podIP == words[2] && !o.down {
				for id := range o.knows {
					n.knows[id] = true
				}
				for id := range n.knows {
					o.knows[id] = true
				}
				// Gossip: the others learn of every node too.
				for _, x := range f.byAdr {
					if x.knows[n.id] || x.knows[o.id] {
						for id := range n.knows {
							x.knows[id] = true
						}
					}
				}
			}
		}
	case cmd == "CLUSTER NODES":
		var lines []string
		for id := range n.knows {
			flags := "master"
			if id == n.id {
				flags = "myself,master"
			}
			lines = append(lines, id+" 10.0.0.1:7000@17000 "+flags+" - 0 0 1 connected")
		}
		sort.Strings(lines)
		return strings.Join(lines, "\n"), nil
	case cmd == "CLUSTER REPLICATE":
		if f.failRepl > 0 {
			f.failRepl--
			return nil, errors.New("ERR injected")
		}
		// A primary with keys or slots is refused, as Valkey refuses it
		// (#3184).
		if n.replicates == "" && (n.keys > 0 || len(n.ranges) > 0) {
			return nil, errors.New("ERR To set a master the node must be empty and without assigned slots.")
		}
		n.replicates = words[2]
	case cmd == "INFO REPLICATION":
		if n.replicates != "" {
			return "role:slave\r\nmaster_link_status:up\r\n", nil
		}
		s := "role:master\r\n"
		k := 0
		for _, o := range f.byAdr {
			if o.replicates == n.id {
				s += fmt.Sprintf("slave%d:ip=x,port=1,state=online\r\n", k)
				k++
			}
		}
		return s, nil
	case cmd == "ACL USERS":
		var us []any
		for u := range n.acl {
			us = append(us, u)
		}
		return us, nil
	case cmd == "ACL SETUSER":
		n.acl[words[2]] = args[3:]
	case cmd == "ACL DELUSER":
		delete(n.acl, words[2])
	case cmd == "FLUSHALL":
		if refusesWrites(n.acl["default"]) {
			return nil, errors.New("NOPERM this user has no permissions to run the 'flushall' command")
		}
		n.keys = 0
	}
	return "OK", nil
}

// seen is the slots n sees o hold: o's own, less those n released.
func (n *ccNode) seen(o *ccNode) [][2]int {
	out := append([][2]int(nil), o.ranges...)
	for _, rel := range n.released[o.id] {
		var next [][2]int
		for _, rg := range out {
			if rel[1] < rg[0] || rg[1] < rel[0] {
				next = append(next, rg)
				continue
			}
			if rg[0] < rel[0] {
				next = append(next, [2]int{rg[0], rel[0] - 1})
			}
			if rel[1] < rg[1] {
				next = append(next, [2]int{rel[1] + 1, rg[1]})
			}
		}
		out = next
	}
	return out
}

// formed is whether n's cluster is formed: every node it knows knows the
// same nodes, there are more than one, and one holds slots.
func (f *ccNodes) formed(n *ccNode) bool {
	if len(n.knows) < 2 {
		return false
	}
	slots := false
	for _, o := range f.byAdr {
		if !n.knows[o.id] {
			continue
		}
		if len(o.knows) != len(n.knows) {
			return false
		}
		for id := range n.knows {
			if !o.knows[id] {
				return false
			}
		}
		slots = slots || o.slots
	}
	return slots
}

func refusesWrites(rule []any) bool {
	return len(rule) > 0 && fmt.Sprint(rule[len(rule)-1]) == "-@write"
}

// ccPair is a CLUSTER mode primary instance of one shard with a replica,
// and its secondary, each node a fake, the records made directly: their
// replication links are not run (the rejoin's link is rejoinLink).
type ccPair struct {
	f            *ccNodes
	s            *Server
	c            *clusters
	pname, sname string
	linked       chan string
}

const ccParent = "projects/test-project/locations/us-central1"

func newCCPair(t *testing.T) *ccPair {
	t.Helper()
	s, _ := newHA(t)
	f := newCCNodes()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := &clusters{valkey: true, rt: f, dial: func(addr, _, _ string) ClusterNode { return ccConn{f, addr} },
		api: s, now: s.now, bg: ctx, byName: map[string]*clusterRecord{}, busy: map[string]string{}}
	s.valkey = c
	d := &ccPair{f: f, s: s, c: c, pname: ccParent + "/instances/cc-p", sname: ccParent + "/instances/cc-s", linked: make(chan string, 8)}
	c.rejoinLink = func(_ context.Context, name string) error {
		d.linked <- name
		return nil
	}
	k := 1
	mk := func(name string, cir *cirConfig) *clusterRecord {
		base := ValkeyServerBase(name)
		p, r := f.add(base+"-0", k), f.add(base+"-1", k+1)
		k += 2
		f.mu.Lock()
		p.slots, r.replicates = true, p.id
		p.knows[r.id], r.knows[p.id] = true, true
		f.mu.Unlock()
		rec := &clusterRecord{Name: name, UID: newUID(), ShardCount: 1, ReplicaCount: 1, state: clusterpb.Cluster_ACTIVE,
			Valkey: &valkeyFields{Mode: "CLUSTER", NodeType: "SHARED_CORE_NANO", CIR: cir},
			Nodes: []*clusterNode{
				{Server: p.server, Shard: 0, Primary: true, addr: p.addr, podIP: p.podIP, port: 7000, id: p.id},
				{Server: r.server, Shard: 0, addr: r.addr, podIP: r.podIP, port: 7000, id: r.id},
			}}
		c.byName[name] = rec
		return rec
	}
	p := mk(d.pname, nil)
	sec := mk(d.sname, &cirConfig{Role: memorystorepb.CrossInstanceReplicationConfig_SECONDARY.String(),
		Primary: &remoteInstance{d.pname, ""}})
	p.setCIR(&cirConfig{Role: memorystorepb.CrossInstanceReplicationConfig_PRIMARY.String(),
		Secondaries: []remoteInstance{{sec.Name, sec.UID}}})
	sec.cir().Primary.UID = p.UID
	sec.setLinkPassword("link-pw")
	// The secondary's clients are refused writes, as linkSecondary left them.
	for _, n := range []string{sec.Nodes[0].Server, sec.Nodes[1].Server} {
		f.bySrv[n].acl = c.aclUsers(sec)
	}
	return d
}

func (d *ccPair) nodes(name string) []string {
	b := ValkeyServerBase(name)
	return []string{b + "-0", b + "-1"}
}

// update runs an update of name's replication to role with asked as its
// secondaries, and waits for its operation.
func (d *ccPair) update(t *testing.T, name, role string, asked ...string) error {
	t.Helper()
	d.c.mu.Lock()
	op, err := d.c.updateReplication(d.s, d.c.byName[name], role, asked)
	d.c.mu.Unlock()
	if err != nil {
		return err
	}
	waitFor(t, "the update to finish", func() bool { return opDone(t, d.s, op.GetName()).GetDone() })
	if e := opDone(t, d.s, op.GetName()).GetError(); e != nil {
		return fmt.Errorf("%s", e.GetMessage())
	}
	return nil
}

func (d *ccPair) cir(name string) cirConfig {
	d.c.mu.Lock()
	defer d.c.mu.Unlock()
	return *d.c.byName[name].cir()
}

func (d *ccPair) pending() bool {
	d.c.mu.Lock()
	defer d.c.mu.Unlock()
	return d.c.byName[d.pname].rejoinPending()
}

// TestClusterSwitchoverPrimaryInstanceDown3175 (#3175): in CLUSTER mode,
// with every node of the primary instance down, a switchover promotes the
// secondary at once (Google's "even if the primary instance isn't
// available"): its nodes take writes again, the API reports the former
// primary its secondary, and nothing reaches the down nodes. The
// cluster-mode health check leaves the marked former primary alone and no
// rejoin starts while it is down. Once its nodes start again, with new
// identities and no slots, the rejoin empties and resets them, forms them
// again with a secondary's users (writes refused), and links it.
func TestClusterSwitchoverPrimaryInstanceDown3175(t *testing.T) {
	d := newCCPair(t)
	logs := captureLog(t)
	pn, sn := d.nodes(d.pname), d.nodes(d.sname)
	d.f.setDown(true, pn...)
	start := time.Now()
	if err := d.update(t, d.sname, "PRIMARY", d.pname); err != nil {
		t.Fatalf("switchover with the primary instance down: %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the switchover took %v", took)
	}
	if c := d.cir(d.sname); c.Role != "PRIMARY" || len(c.Secondaries) != 1 || c.Secondaries[0].Name != d.pname {
		t.Errorf("the promoted instance: %+v", c)
	}
	if c := d.cir(d.pname); c.Role != "SECONDARY" || c.Primary.Name != d.sname || !c.Rejoin {
		t.Errorf("the former primary: %+v", c)
	}
	for _, s := range sn {
		if def := d.f.node(s).acl["default"]; refusesWrites(def) {
			t.Errorf("the promoted instance's node %s still refuses writes: %v", s, def)
		}
	}
	if sent := d.f.sentTo(pn...); len(sent) != 0 {
		t.Errorf("sent to the down nodes: %v", sent)
	}
	for _, want := range []string{"the former primary instance is unavailable", "switchover done without the unavailable former primary " + d.pname} {
		if !strings.Contains(logs(), want) {
			t.Errorf("the log does not say %q:\n%s", want, logs())
		}
	}
	names := d.c.clusterModeNames()
	for _, n := range names {
		if n == d.pname {
			t.Errorf("the health check repairs the former primary still to rejoin: %v", names)
		}
	}
	// Down: the cluster-mode loop's rejoin probes it and does nothing;
	// the CLUSTER_DISABLED loop's never looks at it.
	ctx := context.Background()
	d.c.rejoinHeld(ctx, true)
	d.c.rejoinHeld(ctx, false)
	waitFor(t, "the probe to end", func() bool {
		d.c.mu.Lock()
		defer d.c.mu.Unlock()
		return !d.c.rejoining[d.pname]
	})
	if !d.pending() || len(d.linked) != 0 {
		t.Fatal("the former primary rejoined while down")
	}

	d.f.restart(pn...)
	// Only once every node answers.
	d.f.setDown(true, pn[1])
	d.c.rejoinHeld(ctx, false)
	time.Sleep(100 * time.Millisecond)
	if !d.pending() || len(d.f.sentTo(pn...)) != 0 {
		t.Fatalf("the rejoin began with a node down: %v", d.f.sentTo(pn...))
	}
	d.f.setDown(false, pn[1])
	d.c.rejoinHeld(ctx, false)
	select {
	case name := <-d.linked:
		if name != d.pname {
			t.Errorf("linked %s", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the former primary was not linked:\n%s", logs())
	}
	waitFor(t, "the rejoin to end", func() bool { return !d.pending() })
	p0, p1 := d.f.node(pn[0]), d.f.node(pn[1])
	for _, n := range []ccNode{p0, p1} {
		sent := strings.Join(d.f.sentTo(n.server), "\n")
		for _, want := range []string{"FLUSHALL", "CLUSTER RESET HARD"} {
			if !strings.Contains(sent, n.server+" "+want) {
				t.Errorf("node %s was not sent %s:\n%s", n.server, want, sent)
			}
		}
		if !refusesWrites(n.acl["default"]) {
			t.Errorf("node %s of the rejoined former primary takes writes: %v", n.server, n.acl["default"])
		}
		if _, ok := n.acl[crrUser]; !ok {
			t.Errorf("node %s has no link user", n.server)
		}
	}
	if !p0.slots || p1.replicates != p0.id || len(p0.knows) != 2 {
		t.Errorf("the former primary was not formed again: primary %+v, replica %+v", p0, p1)
	}
	d.c.mu.Lock()
	rec := d.c.byName[d.pname]
	ids := []string{rec.Nodes[0].id, rec.Nodes[1].id}
	busy := len(d.c.busy)
	d.c.mu.Unlock()
	if ids[0] != p0.id || ids[1] != p1.id {
		t.Errorf("the record keeps node IDs %v, the nodes have %s and %s", ids, p0.id, p1.id)
	}
	if busy != 0 {
		t.Error("busy marks left after the rejoin")
	}
	for _, want := range []string{"forming the cluster again", d.pname + ": rejoined as a secondary of " + d.sname} {
		if !strings.Contains(logs(), want) {
			t.Errorf("the log does not say %q:\n%s", want, logs())
		}
	}
}

// TestClusterRejoinKeptIdentities3175: a former primary whose nodes were
// unreachable but never restarted (they kept their identities, and their
// cluster is formed) is linked without being formed again: nothing is
// emptied or reset.
func TestClusterRejoinKeptIdentities3175(t *testing.T) {
	d := newCCPair(t)
	pn := d.nodes(d.pname)
	d.f.setDown(true, pn...)
	if err := d.update(t, d.sname, "PRIMARY", d.pname); err != nil {
		t.Fatal(err)
	}
	d.f.setDown(false, pn...)
	d.c.rejoinHeld(context.Background(), false)
	select {
	case <-d.linked:
	case <-time.After(10 * time.Second):
		t.Fatal("the former primary was not linked")
	}
	waitFor(t, "the rejoin to end", func() bool { return !d.pending() })
	if sent := d.f.sentTo(pn...); len(sent) != 0 {
		t.Errorf("a formed former primary was sent %v", sent)
	}
}

// TestClusterSwitchoverPrimaryNodeUp3175: a primary instance of which a
// node answers is not unavailable: the switchover writes to its nodes, so
// it fails naming the one that is down, and the replication stays as it
// was, nothing marked.
func TestClusterSwitchoverPrimaryNodeUp3175(t *testing.T) {
	d := newCCPair(t)
	pn := d.nodes(d.pname)
	d.f.setDown(true, pn[0])
	err := d.update(t, d.sname, "PRIMARY", d.pname)
	if err == nil || !strings.Contains(err.Error(), pn[0]) {
		t.Fatalf("switchover with one node of the primary instance down: %v", err)
	}
	if d.pending() {
		t.Error("a former primary with a node serving is marked to rejoin")
	}
	if c := d.cir(d.pname); c.Role != "PRIMARY" {
		t.Errorf("the primary instance after the failed switchover: %+v", c)
	}
}

// TestClusterDetachUnavailableFormerPrimary3175: a former primary still to
// rejoin, detached while down, is detached without a write to its nodes.
func TestClusterDetachUnavailableFormerPrimary3175(t *testing.T) {
	d := newCCPair(t)
	logs := captureLog(t)
	pn := d.nodes(d.pname)
	d.f.setDown(true, pn...)
	if err := d.update(t, d.sname, "PRIMARY", d.pname); err != nil {
		t.Fatal(err)
	}
	if err := d.update(t, d.pname, "NONE"); err != nil {
		t.Fatalf("detach of the unavailable former primary: %v", err)
	}
	if !strings.Contains(logs(), "a former primary still to rejoin, is unavailable") {
		t.Errorf("the skipped detach is not logged:\n%s", logs())
	}
	if sent := d.f.sentTo(pn...); len(sent) != 0 {
		t.Errorf("sent to the down nodes: %v", sent)
	}
	d.c.mu.Lock()
	gone := d.c.byName[d.pname].cir() == nil
	secs := 0
	if x := d.c.byName[d.sname].cir(); x != nil {
		secs = len(x.Secondaries)
	}
	d.c.mu.Unlock()
	if !gone || secs != 0 {
		t.Errorf("after the detach: former primary's config gone %v, primary's secondaries %d", gone, secs)
	}
}
