package cluster

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// #3320: Managed Service for Apache Kafka's first cluster adds its rules
// to the instance's CoreDNS (cmd/cloudburrow's ensureDNS) at the moment
// Cloud DNS's loop gives it that cluster's endpoint names' blocks
// (SetDNSForwards with InstanceDNSForward). The rules were written with a
// get and patch of their own, which dropped the blocks when they landed
// in between, and Cloud DNS's loop never wrote them again: a VM on the
// cluster's subnet got the cloudburrow-host Service's cluster IP for the
// bootstrap name (main run 50801867341, managedkafka 8/12: "resolves to
// 10.96.52.121 on the VM"). Through AddCoreDNSRules both edits are kept,
// whichever goes first, each name keeps its block, which asks Cloud DNS
// with the VM's address, and CoreDNS's pods run the newest Corefile.
func TestKafkaRulesKeepCloudDNSEndpointBlocks3320(t *testing.T) {
	t.Parallel()
	const domain = "vm-1.us-central1.managedkafka.p1.cloud.goog."
	hosts := []string{"bootstrap." + domain, "broker-0." + domain, "broker-1." + domain, "broker-2." + domain}
	fwd := InstanceDNSForward("10.96.0.20:53", hosts, "cloud.goog.")
	kafka := strings.TrimSpace(kafkaRule2989)
	const sql = `rewrite stop name regex (.+)\.sql\.cloudburrow\.internal cloudburrow-host.cloudburrow.svc.cluster.local answer auto`
	for i := range 40 {
		c := newCoreDNSCluster(kindCorefile136)
		// A loaded runner's kubectl get: the other writer runs meanwhile.
		c.readDelay = time.Duration(1+i%4) * time.Millisecond
		kc := filepath.Join(t.TempDir(), "kubeconfig")
		var wg sync.WaitGroup
		var rerr, derr error
		var changed bool
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 1 {
				time.Sleep(time.Millisecond)
			}
			changed, rerr = AddCoreDNSRules(context.Background(), c, kc, kafka, sql)
		}()
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				time.Sleep(time.Millisecond)
			}
			derr = SetDNSForwards(context.Background(), c, kc, fwd)
		}()
		close(start)
		wg.Wait()
		if rerr != nil || derr != nil || !changed {
			t.Fatalf("round %d: AddCoreDNSRules: %v, %v; SetDNSForwards: %v", i, changed, rerr, derr)
		}
		c.mu.Lock()
		got, pods, overlaps := c.corefile, c.pods, c.overlaps
		c.mu.Unlock()
		for _, r := range []string{kafka, sql} {
			if strings.Count(got, r) != 1 {
				t.Fatalf("round %d: the Corefile has %q %d times:\n%s", i, r, strings.Count(got, r), got)
			}
		}
		for _, h := range hosts {
			if z, b := blockOf(t, got, h); z != h || !strings.Contains(b, "forward . 10.96.0.20:53") {
				t.Fatalf("round %d: %s is answered by the block of %q, where the Kafka rule answers the Service's cluster IP:\n%s", i, h, z, got)
			}
		}
		if pods != got {
			t.Fatalf("round %d: CoreDNS's pods run an older Corefile:\n%s\nnot\n%s", i, pods, got)
		}
		if overlaps != 0 {
			t.Fatalf("round %d: %d overlapping restarts", i, overlaps)
		}
		// Again: nothing to write, no restart.
		c.mu.Lock()
		before := c.restarts
		c.mu.Unlock()
		if changed, err := AddCoreDNSRules(context.Background(), c, kc, kafka, sql); err != nil || changed {
			t.Fatalf("round %d: AddCoreDNSRules again = %v, %v", i, changed, err)
		}
		c.mu.Lock()
		after := c.restarts
		c.mu.Unlock()
		if after != before {
			t.Fatalf("round %d: an unchanged Corefile restarted CoreDNS", i)
		}
	}
}

// TestCorefileWithRule3320: a rule goes before the first kubernetes
// plugin, indented as it is, once; a Corefile without one is unchanged.
func TestCorefileWithRule3320(t *testing.T) {
	t.Parallel()
	rule := strings.TrimSpace(kafkaRule2989)
	next, changed := CorefileWithRule(kindCorefile136, rule)
	if !changed || next != withKafkaRule2989(t, kindCorefile136) {
		t.Fatalf("CorefileWithRule = %v:\n%s", changed, next)
	}
	if again, changed := CorefileWithRule(next, rule); changed || again != next {
		t.Errorf("a second CorefileWithRule changed the Corefile:\n%s", again)
	}
	plain := ".:53 {\n    forward . /etc/resolv.conf\n}\n"
	if got, changed := CorefileWithRule(plain, rule); changed || got != plain {
		t.Errorf("a Corefile with no kubernetes plugin was changed:\n%s", got)
	}
}
