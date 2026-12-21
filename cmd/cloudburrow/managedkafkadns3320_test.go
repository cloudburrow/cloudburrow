package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
)

// fakeCoreDNS3320 is the instance's CoreDNS as kubectl sees it: its
// ConfigMap's Corefile, read in the time a loaded runner's get takes.
type fakeCoreDNS3320 struct {
	mu       sync.Mutex
	corefile string
	restarts int
}

func (f *fakeCoreDNS3320) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := strings.Join(args, " ")
	switch {
	case name != "kubectl":
	case strings.Contains(cmd, "get configmap coredns -o json"):
		f.mu.Lock()
		cur := f.corefile
		f.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		b, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": cur}})
		return string(b), nil
	case strings.Contains(cmd, "patch configmap coredns --type merge -p "):
		var p struct {
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal([]byte(args[len(args)-1]), &p); err != nil {
			return "", err
		}
		f.mu.Lock()
		f.corefile = p.Data["Corefile"]
		f.mu.Unlock()
		return "", nil
	case strings.Contains(cmd, "patch deployment coredns"):
		f.mu.Lock()
		f.restarts++
		f.mu.Unlock()
		return "", nil
	case strings.Contains(cmd, "annotate pods"), strings.Contains(cmd, "rollout status deployment coredns"):
		return "", nil
	}
	return "", fmt.Errorf("unexpected %s %s", name, cmd)
}

// TestManagedKafkaDNSRulesKeepEndpointBlocks3320: the first cluster's
// ensureDNS and Cloud DNS's loop write the instance's CoreDNS at the same
// moment (main run 50801867341, managedkafka 8/12: the bootstrap name
// "resolves to 10.96.52.121 on the VM"). Both edits are kept: the Kafka
// and Cloud SQL rules, and the endpoint names' own blocks, which ask
// Cloud DNS, so a VM on the cluster's subnet gets the subnet's address.
func TestManagedKafkaDNSRulesKeepEndpointBlocks3320(t *testing.T) {
	const kind = ".:53 {\n    errors\n    health {\n       lameduck 5s\n    }\n    ready\n    kubernetes cluster.local in-addr.arpa ip6.arpa {\n       pods insecure\n       fallthrough in-addr.arpa ip6.arpa\n       ttl 30\n    }\n    prometheus :9153\n    forward . /etc/resolv.conf {\n       max_concurrent 1000\n    }\n    cache 30\n    loop\n    reload\n    loadbalance\n}\n"
	const domain = "vm-1.us-central1.managedkafka.p1.cloud.goog."
	hosts := []string{"bootstrap." + domain, "broker-0." + domain}
	for i := range 20 {
		dir := t.TempDir()
		f := &fakeCoreDNS3320{corefile: kind}
		p := &managedKafkaProvisioner{cfg: config.Config{Name: "w1", StateDir: dir}, dnsRunner: f}
		p.cfg.Cluster.Namespace = "cloudburrow"
		fwd := cluster.InstanceDNSForward("10.96.0.20:53", hosts, managedKafkaDNSDomain)
		var wg sync.WaitGroup
		var derr error
		wg.Add(2)
		go func() { defer wg.Done(); p.ensureDNS(context.Background()) }()
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				time.Sleep(time.Millisecond)
			}
			derr = cluster.SetDNSForwards(context.Background(), f, filepath.Join(dir, "w1", "kubeconfig"), fwd)
		}()
		wg.Wait()
		if derr != nil || !p.dnsReady() {
			t.Fatalf("round %d: SetDNSForwards: %v; ensureDNS done: %v", i, derr, p.dnsReady())
		}
		f.mu.Lock()
		got := f.corefile
		f.mu.Unlock()
		for _, r := range []string{managedKafkaDNSRule("cloudburrow"), cloudSQLDNSRule("cloudburrow")} {
			if !strings.Contains(got, r) {
				t.Fatalf("round %d: Cloud DNS's write dropped %q:\n%s", i, r, got)
			}
		}
		for _, h := range hosts {
			if !strings.Contains(got, "\n"+strings.TrimSuffix(h, ".")+":53 {") {
				t.Fatalf("round %d: ensureDNS dropped %s's block, so the Kafka rule answers a VM the Service's cluster IP:\n%s", i, h, got)
			}
		}
	}
}
