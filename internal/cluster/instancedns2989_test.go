package cluster

import (
	"strings"
	"testing"
)

// kafkaRule2989 is cmd/cloudburrow's Managed Service for Apache Kafka rule
// (managedKafkaDNSRule) as the instance's main block has it, before the
// kubernetes plugin: every *.managedkafka.PROJECT.cloud.goog name is the
// cloudburrow-host Service's.
const kafkaRule2989 = `    rewrite stop name regex (.+)\.managedkafka\.([^.]+)\.cloud\.goog cloudburrow-host.cloudburrow.svc.cluster.local answer auto`

// withKafkaRule2989 is corefile with kafkaRule2989 before its main block's
// kubernetes plugin, as cmd/cloudburrow's withDNSRule puts it.
func withKafkaRule2989(t *testing.T, corefile string) string {
	t.Helper()
	i := strings.Index(corefile, "    kubernetes cluster.local")
	if i < 0 {
		t.Fatalf("no kubernetes plugin in\n%s", corefile)
	}
	return corefile[:i] + kafkaRule2989 + "\n" + corefile[i:]
}

// #2989: a Managed Kafka cluster's endpoint names (bootstrap.DOMAIN,
// broker-N.DOMAIN) are Cloud DNS's automated records, which answer a VM
// on a connected subnet with the subnet's endpoint address. The main
// block's Kafka rule rewrites those names to the cloudburrow-host Service
// before the block's forward to Cloud DNS, so under #2986's Root, with no
// block of their own, a VM got the Service's cluster IP
// (TestManagedKafkaFromVMs, main run 49527542965: "resolves to
// 10.96.244.223 on the VM"). Each such zone keeps a block of its own that
// asks Cloud DNS first with the VM's address, while a private zone
// anywhere else still gets none (#2986).
func TestKafkaEndpointNamesReachCloudDNSFromVMs2989(t *testing.T) {
	t.Parallel()
	const target = "192.168.65.254:9077"
	const domain = "vm-1.us-central1.managedkafka.p1.cloud.goog."
	hosts := []string{"bootstrap." + domain, "broker-0." + domain, "broker-1." + domain}
	zones := append([]string{"corp.", "c.p1.internal.", "p.googleapis.com.", "corp.cloud.google.com."}, hosts...)
	f := InstanceDNSForward(target, zones, "cloud.goog.")
	want := append([]string{"p.googleapis.com."}, hosts...)
	got := map[string]bool{}
	for _, z := range f.Zones {
		got[z] = true
	}
	if len(f.Zones) != len(want) {
		t.Errorf("the instance's zone blocks: %v, want %v", f.Zones, want)
	}
	for _, z := range want {
		if !got[z] {
			t.Errorf("%s has no block of its own: %v", z, f.Zones)
		}
	}
	if !f.Root {
		t.Error("not Root")
	}
	g, err := CorefileWithGoogle(kindCorefile136)
	if err != nil {
		t.Fatal(err)
	}
	g = withKafkaRule2989(t, g)
	c, err := CorefileWithDNS(g, f)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts {
		z, b := blockOf(t, c, h)
		if z != h {
			t.Errorf("%s is answered by the block of %q, where the Kafka rule answers it the Service's cluster IP:\n%s", h, z, b)
			continue
		}
		first := strings.Index(b, "forward . ")
		if first < 0 || !strings.HasPrefix(b[first:], "forward . "+target+" ") || !strings.Contains(b[:first], "rewrite edns0 subnet set 32 128") {
			t.Errorf("%s: its block does not ask Cloud DNS first with the VM's address:\n%s", h, b)
		}
		if strings.Contains(b, "rewrite stop") || strings.Contains(b, "cache ") {
			t.Errorf("%s: its block rewrites or caches:\n%s", h, b)
		}
	}
	// The other zones stay in the main block, which asks Cloud DNS first
	// (#2986); the Kafka rule there still answers the instance's own pods
	// a name Cloud DNS has no record of.
	if z, _ := blockOf(t, c, "wrr.corp."); z != "." {
		t.Errorf("wrr.corp. is answered by the block of %q, want the main block", z)
	}
	if _, b := blockOf(t, c, "x.y.managedkafka.p2.cloud.goog."); !strings.Contains(b, kafkaRule2989) {
		t.Errorf("the main block lost the Kafka rule:\n%s", b)
	}
	// The domain matches whole labels only, in any case.
	if f := InstanceDNSForward(target, []string{"notcloud.goog.", "BOOTSTRAP.X.Y.MANAGEDKAFKA.P.CLOUD.GOOG."}, "cloud.goog."); len(f.Zones) != 1 || f.Zones[0] != "BOOTSTRAP.X.Y.MANAGEDKAFKA.P.CLOUD.GOOG." {
		t.Errorf("zones %v, want the upper-case Kafka name alone", f.Zones)
	}
	// Without own, as #2986 had it: googleapis.com's alone.
	if f := InstanceDNSForward(target, zones); len(f.Zones) != 1 || f.Zones[0] != "p.googleapis.com." {
		t.Errorf("without own: %v", f.Zones)
	}
}
