package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// nodeLocalAPIsRunner is a kube-dns cluster with NodeLocal DNSCache on its
// pool node: gkeAPIsRunner's CoreDNS and relay Service, the node list,
// the kube-dns-upstream Service, and NodeLocal DNSCache's apply, which
// fails the first fail times and records each Corefile it applies.
type nodeLocalAPIsRunner struct {
	gkeAPIsRunner
	mu      sync.Mutex
	kind    string
	fail    int
	applied []string
}

func (r *nodeLocalAPIsRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, " get nodes "):
		return r.kind + "-default-pool-1\tus-central1-a\ttrue\t\n", nil
	case strings.Contains(joined, "get service "+nodeLocalUpstream):
		return "10.96.0.20", nil
	case strings.Contains(joined, "apply -f ") && strings.HasSuffix(joined, nodeLocalName+".json"):
		if r.fail > 0 {
			r.fail--
			return "", errors.New("exit status 1: error: no objects passed to apply")
		}
		b, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			return "", err
		}
		r.applied = append(r.applied, string(b))
	}
	return r.gkeAPIsRunner.Run(ctx, name, args...)
}

// TestSetGoogleAPIsNodeLocalRetry: a SetGoogleAPIs whose NodeLocal
// DNSCache apply failed is applied again by the next call, which the
// relay's reconcile makes, though the node DNS record already has the
// address; until then the record does not claim it (main run
// 49184785455, TestGKEUpgradeMasterThenNodePool: storage.googleapis.com
// NXDOMAIN from a pod of a cluster with the cache on by default).
func TestSetGoogleAPIsNodeLocalRetry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	kind := OwnerPrefix + "gke-relay"
	if err := os.MkdirAll(filepath.Join(dir, kind), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(NodeDNS{Project: "p1", View: "gke=" + kind, Target: "172.18.0.1:20053", NodeLocal: true, KubeDNS: "10.96.0.10", V: 2})
	if err := os.WriteFile(filepath.Join(dir, kind, "clouddns-node.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &nodeLocalAPIsRunner{gkeAPIsRunner: gkeAPIsRunner{recordRunner: recordRunner{corefile: kindCorefile136}, ip: "10.96.44.7"}, kind: kind, fail: 1}
	g := &GKE{Dir: dir, Runner: r}
	if _, err := g.SetGoogleAPIs(context.Background(), kind, "192.168.65.254", 24123); err == nil {
		t.Fatal("SetGoogleAPIs succeeded though NodeLocal DNSCache's apply failed")
	}
	if d, _ := g.nodeDNS(kind); d.GoogleAPIs != "" {
		t.Errorf("the record has the relay's address %q though the cache was not given it", d.GoogleAPIs)
	}
	ip, err := g.SetGoogleAPIs(context.Background(), kind, "192.168.65.254", 24123)
	if err != nil || ip != "10.96.44.7" {
		t.Fatalf("SetGoogleAPIs again: %q, %v", ip, err)
	}
	if len(r.applied) != 1 || !strings.Contains(r.applied[0], "IN A 10.96.44.7") {
		t.Fatalf("NodeLocal DNSCache's applied manifests %d, want one answering the relay's address: %q", len(r.applied), r.applied)
	}
	if d, _ := g.nodeDNS(kind); d.GoogleAPIs != "10.96.44.7" {
		t.Errorf("the record's relay address %q", d.GoogleAPIs)
	}
	// Called again with the address unchanged, it applies again: the
	// cache's manifest may have been replaced meanwhile.
	if _, err := g.SetGoogleAPIs(context.Background(), kind, "192.168.65.254", 24123); err != nil {
		t.Fatal(err)
	}
	if len(r.applied) != 2 || !strings.Contains(r.applied[1], "IN A 10.96.44.7") {
		t.Errorf("NodeLocal DNSCache not applied again: %d", len(r.applied))
	}
}

// TestNodeDNSWritersSerialized: SetNodeDNSTarget and SetGoogleAPIs, from
// GKE values of their own as Cloud DNS's and Kubernetes Engine's are,
// leave the record and the cache's last manifest with both the target and
// the relay's address, however they interleave.
func TestNodeDNSWritersSerialized(t *testing.T) {
	t.Parallel()
	for round := range 20 {
		dir := t.TempDir()
		kind := OwnerPrefix + "gke-serial"
		if err := os.MkdirAll(filepath.Join(dir, kind), 0o700); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(NodeDNS{Project: "p1", View: "gke=" + kind, Target: "172.18.0.1:20053", NodeLocal: true, KubeDNS: "10.96.0.10", V: 2})
		if err := os.WriteFile(filepath.Join(dir, kind, "clouddns-node.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		r := &nodeLocalAPIsRunner{gkeAPIsRunner: gkeAPIsRunner{recordRunner: recordRunner{corefile: kindCorefile136}, ip: "10.96.44.7"}, kind: kind}
		relay, dns := &GKE{Dir: dir, Runner: r}, &GKE{Dir: dir, Runner: r}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errs[0] = relay.SetGoogleAPIs(context.Background(), kind, "192.168.65.254", 24123)
		}()
		go func() {
			defer wg.Done()
			errs[1] = dns.SetNodeDNSTarget(context.Background(), kind, "172.18.0.1:20054")
		}()
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		d, _ := relay.nodeDNS(kind)
		if d.GoogleAPIs != "10.96.44.7" || d.Target != "172.18.0.1:20054" {
			t.Fatalf("round %d: record %+v", round, d)
		}
		last := r.applied[len(r.applied)-1]
		if !strings.Contains(last, "IN A 10.96.44.7") || !strings.Contains(last, "172.18.0.1:20054") {
			t.Fatalf("round %d: the cache's last manifest lacks the relay or the target:\n%s", round, last)
		}
	}
}
