package redisadmin

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// tlsRetiringNodes is rotNodes that also retires nodes, recording whether
// it was handed a CertLoader.
type tlsRetiringNodes struct {
	rotNodes
	retired []string
	loads   []CertLoader
}

func (f *tlsRetiringNodes) Retire(_ context.Context, server, to string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = append(f.retired, "plain "+server+"->"+to)
	return nil
}

func (f *tlsRetiringNodes) RetireTLS(_ context.Context, server, to string, _ time.Duration, load CertLoader) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = append(f.retired, "tls "+server+"->"+to)
	f.loads = append(f.loads, load)
	return nil
}

// TestReplacedNodeDrainsWithCert3138 (#3138): a replaced node of a
// cluster with in-transit encryption is retired with a CertLoader, which
// gives a node of the cluster, as the cluster is when it is called, a new
// server certificate loaded at once (CONFIG SET, as a rotation does); a
// node the cluster no longer has is refused. A cluster without in-transit
// encryption is retired as before, with no certificate.
func TestReplacedNodeDrainsWithCert3138(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &tlsRetiringNodes{}
	c := &clusters{rt: f, bg: ctx, byName: map[string]*clusterRecord{},
		dial: func(addr, _, _ string) ClusterNode { return rotConn{&f.rotNodes, addr} }}
	ca, _, err := newCA("c")
	if err != nil {
		t.Fatal(err)
	}
	oldR := &clusterNode{Server: "n1", Shard: 0, addr: "a1"}
	primary := &clusterNode{Server: "n0", Shard: 0, Primary: true, addr: "a0"}
	newR := &clusterNode{Server: "n2", Shard: 0, addr: "a2"}
	r := &clusterRecord{Name: "projects/p/locations/us-central1/clusters/c", TransitCA: ca, Nodes: []*clusterNode{primary, newR}}
	c.byName[r.Name] = r
	snap := *r
	c.retireNode(&snap, oldR)
	if fmt.Sprint(f.retired) != "[tls n1->n2]" || len(f.loads) != 1 || f.loads[0] == nil {
		t.Fatalf("retired %v with %d loaders; want n1 retired to n2 with a CertLoader", f.retired, len(f.loads))
	}
	load := f.loads[0]
	if err := load(ctx, "n2"); err != nil {
		t.Fatalf("load n2: %v", err)
	}
	want := "a2[CONFIG SET tls-cert-file /tmp/tls/rotated-n2.crt tls-key-file /tmp/tls/rotated-n2.key]"
	if fmt.Sprint(f.staged) != "[n2]" || len(f.sent) != 1 || f.sent[0] != want {
		t.Errorf("staged %v, sent %v; want n2 staged and %s", f.staged, f.sent, want)
	}
	// The cluster as it is when the loader is called: a node added since
	// is loaded; the retired one is refused.
	n3 := &clusterNode{Server: "n3", Shard: 0, addr: "a3"}
	c.mu.Lock()
	r.Nodes = append(r.Nodes, n3)
	c.mu.Unlock()
	if err := load(ctx, "n3"); err != nil {
		t.Errorf("load n3, added since: %v", err)
	}
	if err := load(ctx, "n1"); err == nil {
		t.Errorf("load n1, which the cluster no longer has: no error")
	}
	delete(c.byName, r.Name)
	if err := load(ctx, "n2"); err == nil {
		t.Errorf("load n2 of a deleted cluster: no error")
	}

	// Without in-transit encryption: Retire, as before.
	f.retired = nil
	plain := &clusterRecord{Name: "projects/p/locations/us-central1/clusters/plain", Nodes: []*clusterNode{primary, newR}}
	c.retireNode(plain, oldR)
	if fmt.Sprint(f.retired) != "[plain n1->n2]" {
		t.Errorf("without in-transit encryption: retired %v, want [plain n1->n2]", f.retired)
	}
}
