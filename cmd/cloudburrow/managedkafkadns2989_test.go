package main

import (
	"regexp"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// TestManagedKafkaEndpointNamesKeepTheirBlocks2989: every name the main
// block's Kafka rule rewrites to the cloudburrow-host Service is under
// managedKafkaDNSDomain, so the instance's CoreDNS gives each cluster's
// endpoint names (the Cloud DNS records the reconcile forwards) a block of
// their own, which asks Cloud DNS first: a VM on a connected subnet gets
// the subnet's endpoint address, as on Google, not the Service's cluster
// IP (#2989, TestManagedKafkaFromVMs).
func TestManagedKafkaEndpointNamesKeepTheirBlocks2989(t *testing.T) {
	rule := managedKafkaDNSRule("cloudburrow")
	f := strings.Fields(rule)
	re, err := regexp.Compile(f[4])
	if err != nil {
		t.Fatalf("rule %q: %v", rule, err)
	}
	if !strings.HasSuffix(f[4], `\.cloud\.goog`) || managedKafkaDNSDomain != "cloud.goog." {
		t.Fatalf("the rule's regexp %q is not under %q", f[4], managedKafkaDNSDomain)
	}
	name := "projects/p1/locations/us-central1/clusters/vm-1"
	hosts := []string{managedkafka.BootstrapHost(name) + ".", "broker-0." + managedkafka.Domain(name) + "."}
	var zones []string
	for _, h := range hosts {
		if !re.MatchString(h) {
			t.Errorf("the Kafka rule does not rewrite %s", h)
		}
		zones = append(zones, h)
	}
	fwd := cluster.InstanceDNSForward("10.96.0.1:9053", append(zones, "corp."), managedKafkaDNSDomain)
	if strings.Join(fwd.Zones, " ") != strings.Join(hosts, " ") || !fwd.Root {
		t.Errorf("the instance's zone blocks %v (Root %v), want %v", fwd.Zones, fwd.Root, hosts)
	}
}
