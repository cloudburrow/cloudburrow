package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// TestManagedKafkaDNSRule (#2358 round 2): the CoreDNS rule that makes
// Google's Kafka names resolve in pods goes before the kubernetes plugin,
// once, indented as kind's Corefile is, and survives the JSON patch.
func TestManagedKafkaDNSRule(t *testing.T) {
	corefile := ".:53 {\n    errors\n    health\n    kubernetes cluster.local in-addr.arpa ip6.arpa {\n       pods insecure\n    }\n    forward . /etc/resolv.conf\n    reload\n}\n"
	rule := managedKafkaDNSRule("cloudburrow")
	if !strings.HasPrefix(rule, "rewrite stop name regex ") || !strings.Contains(rule, " cloudburrow-host.cloudburrow.svc.cluster.local answer auto") {
		t.Fatalf("rule = %q", rule)
	}
	next, changed := withDNSRule(corefile, rule)
	if !changed || !strings.Contains(next, "    health\n    "+rule+"\n    kubernetes cluster.local") {
		t.Fatalf("withDNSRule = %v:\n%s", changed, next)
	}
	if again, changed := withDNSRule(next, rule); changed || again != next {
		t.Errorf("a second withDNSRule changed the Corefile:\n%s", again)
	}
	var patch struct{ Data struct{ Corefile string } }
	if err := json.Unmarshal([]byte(`{"data":{"Corefile":`+strconv.Quote(next)+`}}`), &patch); err != nil || patch.Data.Corefile != next {
		t.Errorf("the patch does not round-trip: %v", err)
	}
	if _, changed := withDNSRule(".:53 {\n    forward . /etc/resolv.conf\n}\n", rule); changed {
		t.Error("a Corefile with no kubernetes plugin was changed")
	}
}
