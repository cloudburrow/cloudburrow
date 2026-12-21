package main

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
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
	next, changed := cluster.CorefileWithRule(corefile, rule)
	if !changed || !strings.Contains(next, "    health\n    "+rule+"\n    kubernetes cluster.local") {
		t.Fatalf("CorefileWithRule = %v:\n%s", changed, next)
	}
	if again, changed := cluster.CorefileWithRule(next, rule); changed || again != next {
		t.Errorf("a second CorefileWithRule changed the Corefile:\n%s", again)
	}
	var patch struct{ Data struct{ Corefile string } }
	if err := json.Unmarshal([]byte(`{"data":{"Corefile":`+strconv.Quote(next)+`}}`), &patch); err != nil || patch.Data.Corefile != next {
		t.Errorf("the patch does not round-trip: %v", err)
	}
	if _, changed := cluster.CorefileWithRule(".:53 {\n    forward . /etc/resolv.conf\n}\n", rule); changed {
		t.Error("a Corefile with no kubernetes plugin was changed")
	}
}

// TestCloudSQLDNSRule (#2358 round 4): the rule that resolves a Cloud SQL
// instance's DNS name in pods goes in beside the Kafka rule, and matches
// connectSettings' dnsName.
func TestCloudSQLDNSRule(t *testing.T) {
	corefile := ".:53 {\n    errors\n    kubernetes cluster.local in-addr.arpa ip6.arpa {\n       pods insecure\n    }\n    reload\n}\n"
	next, _ := cluster.CorefileWithRule(corefile, managedKafkaDNSRule("cloudburrow"))
	next, changed := cluster.CorefileWithRule(next, cloudSQLDNSRule("cloudburrow"))
	if !changed || !strings.Contains(next, managedKafkaDNSRule("cloudburrow")) || !strings.Contains(next, cloudSQLDNSRule("cloudburrow")) {
		t.Fatalf("Corefile:\n%s", next)
	}
	re := regexp.MustCompile(strings.Fields(cloudSQLDNSRule("cloudburrow"))[4])
	if !re.MatchString("pg1.my-project.us-central1.sql.cloudburrow.internal") || re.MatchString("bootstrap.c.us-central1.managedkafka.p.cloud.goog") {
		t.Errorf("the rule's pattern %s", re)
	}
}

// TestManagedKafkaAgentMetadataAccount (#2358 round 4): a Connect worker's
// metadata host names its service agent, by the label Cloud Run's
// workloads use for an account (metadata.AccountHostLabel).
func TestManagedKafkaAgentMetadataAccount(t *testing.T) {
	agent := "service-123@gcp-sa-managedkafka.iam.gserviceaccount.com"
	label := metadata.AccountHostLabel(agent)
	if !strings.HasPrefix(label, metadata.AccountHostPrefix) || len(label) != len(metadata.AccountHostPrefix)+16 || label != metadata.AccountHostLabel(strings.ToUpper(agent)) {
		t.Fatalf("label = %q", label)
	}
	p := &managedKafkaProvisioner{agents: map[string]string{label: agent}}
	if email, ok := p.metadataAccount(label); !ok || email != agent {
		t.Errorf("metadataAccount(%q) = %q, %v", label, email, ok)
	}
	if _, ok := p.metadataAccount("metadata"); ok {
		t.Error("a host that is no account's was resolved")
	}
	var nilSvc *managedKafkaService
	if _, ok := nilSvc.metadataAccount(label); ok {
		t.Error("no Managed Kafka resolved an account")
	}
}
