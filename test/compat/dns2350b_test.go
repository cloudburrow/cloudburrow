//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/protobuf/proto"
)

// dnsNetwork makes a custom-mode network for a test and deletes it after.
func dnsNetwork(ctx context.Context, t *testing.T, h *Harness, name string) string {
	t.Helper()
	nets, err := computeapi.NewNetworksRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	p := h.Project()
	op, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: p, Network: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	return "projects/" + p + "/global/networks/" + name
}

func dnsCode(err error) int { c, _ := dnsErr(err); return c }

// covers: dns.policies.create, dns.policies.get, dns.policies.list, dns.policies.patch, dns.policies.update, dns.policies.delete, dns.responsePolicies.create, dns.responsePolicies.get, dns.responsePolicies.list, dns.responsePolicies.patch, dns.responsePolicies.update, dns.responsePolicies.delete, dns.responsePolicyRules.create, dns.responsePolicyRules.get, dns.responsePolicyRules.list, dns.responsePolicyRules.patch, dns.responsePolicyRules.update, dns.responsePolicyRules.delete
//
// TestCloudDNSPoliciesThroughTheGoClient2350 (#2350, round 2), the
// official google.golang.org/api/dns/v1 client, as dns/docs/policies,
// dns/docs/zones/manage-response-policies and dns/docs/zones/zones-overview
// describe them: a server policy with inbound forwarding, logging and
// alternative name servers on a network, the network's second policy
// refused, a bound policy's delete refused, patch and update; a response
// policy with local data, wildcard and passthru rules, a second rule of
// one DNS name refused, SOA local data refused, a policy with rules not
// deleted; forwarding and peering zones with their refusals (a public
// forwarding zone, a prohibited target, a peering network that does not
// exist, records on a forwarding zone).
func TestCloudDNSPoliciesThroughTheGoClient2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := dnsSuffix()
	netA := dnsNetwork(ctx, t, h, "ct-dnspol-"+sfx)
	netB := dnsNetwork(ctx, t, h, "ct-dnspolb-"+sfx)

	// Server policies.
	pol := "ct-pol-" + sfx
	t.Cleanup(func() {
		_, _ = svc.Policies.Patch(p, pol, &dnsv1.Policy{Networks: []*dnsv1.PolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
		_ = svc.Policies.Delete(p, pol).Do()
	})
	got, err := svc.Policies.Create(p, &dnsv1.Policy{Name: pol, Description: "made by the client", EnableInboundForwarding: true, EnableLogging: true,
		Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: netA}},
		AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{
			{Ipv4Address: "10.0.0.2"}, {Ipv4Address: "8.8.8.8", ForwardingPath: "private"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != "dns#policy" || got.Id == 0 || !got.EnableInboundForwarding || !got.EnableLogging || len(got.Networks) != 1 ||
		got.Networks[0].NetworkUrl != "https://www.googleapis.com/compute/v1/"+netA || got.Networks[0].Kind != "dns#policyNetwork" ||
		len(got.AlternativeNameServerConfig.TargetNameServers) != 2 || got.AlternativeNameServerConfig.TargetNameServers[1].ForwardingPath != "private" {
		t.Fatalf("created policy: %+v", got)
	}
	if _, err := svc.Policies.Create(p, &dnsv1.Policy{Name: pol, Description: ""}).Do(); dnsCode(err) != 409 {
		t.Errorf("a duplicate policy: %v", err)
	}
	if _, err := svc.Policies.Create(p, &dnsv1.Policy{Name: pol + "-2", Description: "", Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: netA}}}).Do(); dnsCode(err) != 400 {
		t.Errorf("a second policy on the network: %v", err)
	}
	if _, err := svc.Policies.Create(p, &dnsv1.Policy{Name: pol + "-3", Description: "",
		AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{
			{Ipv4Address: "169.254.169.254"}}}}).Do(); dnsCode(err) != 400 {
		t.Errorf("a link-local alternative name server: %v", err)
	}
	if _, err := svc.Policies.Get(p, pol).Do(); err != nil {
		t.Fatal(err)
	}
	if l, err := svc.Policies.List(p).Do(); err != nil || !func() bool {
		for _, x := range l.Policies {
			if x.Name == pol {
				return true
			}
		}
		return false
	}() {
		t.Errorf("list: %+v %v", l, err)
	}
	if err := svc.Policies.Delete(p, pol).Do(); dnsCode(err) != 400 {
		t.Errorf("deleting a bound policy: %v", err)
	}
	pr, err := svc.Policies.Patch(p, pol, &dnsv1.Policy{Description: "patched"}).Do()
	if err != nil || pr.Policy.Description != "patched" || !pr.Policy.EnableLogging {
		t.Fatalf("patch: %+v %v", pr, err)
	}
	ur, err := svc.Policies.Update(p, pol, &dnsv1.Policy{Name: pol, Description: "updated", Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: netB}}}).Do()
	if err != nil || ur.Policy.Description != "updated" || ur.Policy.EnableLogging || ur.Policy.AlternativeNameServerConfig != nil ||
		len(ur.Policy.Networks) != 1 || !strings.HasSuffix(ur.Policy.Networks[0].NetworkUrl, netB) {
		t.Fatalf("update: %+v %v", ur, err)
	}
	if _, err := svc.Policies.Patch(p, pol, &dnsv1.Policy{Networks: []*dnsv1.PolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if err := svc.Policies.Delete(p, pol).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Policies.Get(p, pol).Do(); dnsCode(err) != 404 {
		t.Errorf("after delete: %v", err)
	}

	// Response policies and their rules.
	rp := "ct-rp-" + sfx
	t.Cleanup(func() {
		if l, err := svc.ResponsePolicyRules.List(p, rp).Do(); err == nil {
			for _, r := range l.ResponsePolicyRules {
				_ = svc.ResponsePolicyRules.Delete(p, rp, r.RuleName).Do()
			}
		}
		_, _ = svc.ResponsePolicies.Patch(p, rp, &dnsv1.ResponsePolicy{Networks: []*dnsv1.ResponsePolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
		_ = svc.ResponsePolicies.Delete(p, rp).Do()
	})
	rpGot, err := svc.ResponsePolicies.Create(p, &dnsv1.ResponsePolicy{ResponsePolicyName: rp, Description: "rp",
		Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: netA}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if rpGot.Kind != "dns#responsePolicy" || rpGot.Id == 0 || len(rpGot.Networks) != 1 {
		t.Fatalf("created response policy: %+v", rpGot)
	}
	if _, err := svc.ResponsePolicies.Create(p, &dnsv1.ResponsePolicy{ResponsePolicyName: rp + "-2", Description: "",
		Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: netA}}}).Do(); dnsCode(err) != 400 {
		t.Errorf("a second response policy on the network: %v", err)
	}
	rules := []*dnsv1.ResponsePolicyRule{
		{RuleName: "wild", DnsName: "*.googleapis.com.", LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{
			{Name: "*.googleapis.com.", Type: "A", Ttl: 300, Rrdatas: []string{"199.36.153.4", "199.36.153.5"}}}}},
		{RuleName: "www", DnsName: "www.googleapis.com.", Behavior: "bypassResponsePolicy"},
	}
	for _, r := range rules {
		got, err := svc.ResponsePolicyRules.Create(p, rp, r).Do()
		if err != nil {
			t.Fatalf("rule %s: %v", r.RuleName, err)
		}
		if got.Kind != "dns#responsePolicyRule" || got.DnsName != r.DnsName {
			t.Errorf("rule %s: %+v", r.RuleName, got)
		}
	}
	if _, err := svc.ResponsePolicyRules.Create(p, rp, &dnsv1.ResponsePolicyRule{RuleName: "again", DnsName: "www.googleapis.com.",
		Behavior: "bypassResponsePolicy"}).Do(); dnsCode(err) != 409 {
		t.Errorf("a second rule of one DNS name: %v", err)
	}
	if _, err := svc.ResponsePolicyRules.Create(p, rp, &dnsv1.ResponsePolicyRule{RuleName: "soa", DnsName: "x.example.com.",
		LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: "x.example.com.", Type: "SOA", Ttl: 300,
			Rrdatas: []string{"a. b. 1 2 3 4 5"}}}}}).Do(); dnsCode(err) != 400 {
		t.Errorf("SOA local data: %v", err)
	}
	if l, err := svc.ResponsePolicyRules.List(p, rp).Do(); err != nil || len(l.ResponsePolicyRules) != 2 {
		t.Errorf("rules list: %+v %v", l, err)
	}
	rpr, err := svc.ResponsePolicyRules.Patch(p, rp, "www", &dnsv1.ResponsePolicyRule{LocalData: &dnsv1.ResponsePolicyRuleLocalData{
		LocalDatas: []*dnsv1.ResourceRecordSet{{Name: "www.googleapis.com.", Type: "CNAME", Ttl: 60, Rrdatas: []string{"restricted.googleapis.com."}}}},
		Behavior: "", ForceSendFields: []string{"Behavior"}}).Do()
	if err != nil || rpr.ResponsePolicyRule.Behavior != "" || rpr.ResponsePolicyRule.LocalData == nil {
		t.Errorf("rule patch: %+v %v", rpr, err)
	}
	if r, err := svc.ResponsePolicyRules.Get(p, rp, "wild").Do(); err != nil || len(r.LocalData.LocalDatas[0].Rrdatas) != 2 {
		t.Errorf("rule get: %+v %v", r, err)
	}
	if _, err := svc.ResponsePolicyRules.Update(p, rp, "wild", &dnsv1.ResponsePolicyRule{RuleName: "wild", DnsName: "*.googleapis.com.",
		Behavior: "bypassResponsePolicy"}).Do(); err != nil {
		t.Errorf("rule update: %v", err)
	}
	if err := svc.ResponsePolicies.Delete(p, rp).Do(); dnsCode(err) != 400 {
		t.Errorf("deleting a response policy with rules: %v", err)
	}
	for _, r := range []string{"wild", "www"} {
		if err := svc.ResponsePolicyRules.Delete(p, rp, r).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.ResponsePolicies.Update(p, rp, &dnsv1.ResponsePolicy{ResponsePolicyName: rp, Description: "u"}).Do(); err != nil {
		t.Fatal(err)
	}
	if r, err := svc.ResponsePolicies.Get(p, rp).Do(); err != nil || r.Description != "u" || len(r.Networks) != 0 {
		t.Fatalf("after update: %+v %v", r, err)
	}
	if err := svc.ResponsePolicies.Delete(p, rp).Do(); err != nil {
		t.Fatal(err)
	}
	if l, err := svc.ResponsePolicies.List(p).Do(); err != nil {
		t.Fatal(err)
	} else {
		for _, x := range l.ResponsePolicies {
			if x.ResponsePolicyName == rp {
				t.Errorf("listed after delete")
			}
		}
	}

	// Forwarding and peering zones.
	fwd, peer := "ct-fwd-"+sfx, "ct-peer-"+sfx
	t.Cleanup(func() { dnsDeleteZone(svc, p, fwd); dnsDeleteZone(svc, p, peer) })
	pvc := &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: netA}}}
	mz, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: fwd, DnsName: "onprem" + sfx + ".example.", Description: "", Visibility: "private",
		PrivateVisibilityConfig: pvc, ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{
			{Ipv4Address: "10.1.0.2"}, {Ipv4Address: "203.0.114.1", ForwardingPath: "private"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if mz.ForwardingConfig == nil || mz.ForwardingConfig.Kind != "dns#managedZoneForwardingConfig" || len(mz.ForwardingConfig.TargetNameServers) != 2 {
		t.Fatalf("forwarding zone: %+v", mz.ForwardingConfig)
	}
	if _, err := svc.ResourceRecordSets.Create(p, fwd, &dnsv1.ResourceRecordSet{Name: "a.onprem" + sfx + ".example.", Type: "A", Ttl: 5,
		Rrdatas: []string{"10.0.0.1"}}).Do(); dnsCode(err) != 400 {
		t.Errorf("a record on a forwarding zone: %v", err)
	}
	for what, z := range map[string]*dnsv1.ManagedZone{
		"a public forwarding zone": {Name: fwd + "-x", DnsName: "x" + sfx + ".example.", Description: "",
			ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "10.1.0.2"}}}},
		"a TEST-NET-3 target": {Name: fwd + "-y", DnsName: "y" + sfx + ".example.", Description: "", Visibility: "private", PrivateVisibilityConfig: pvc,
			ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "203.0.113.5"}}}},
		"a peering network that does not exist": {Name: peer + "-z", DnsName: "z" + sfx + ".example.", Description: "", Visibility: "private", PrivateVisibilityConfig: pvc,
			PeeringConfig: &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: netB + "-nope"}}},
	} {
		if _, err := svc.ManagedZones.Create(p, z).Do(); dnsCode(err) != 400 {
			t.Errorf("%s: %v", what, err)
			dnsDeleteZone(svc, p, z.Name)
		}
	}
	pz, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: peer, DnsName: "prod" + sfx + ".internal.", Description: "", Visibility: "private",
		PrivateVisibilityConfig: pvc, PeeringConfig: &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: netB}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if pz.PeeringConfig.Kind != "dns#managedZonePeeringConfig" || pz.PeeringConfig.TargetNetwork.NetworkUrl != "https://www.googleapis.com/compute/v1/"+netB {
		t.Fatalf("peering zone: %+v", pz.PeeringConfig.TargetNetwork)
	}
	if _, err := svc.ManagedZones.Patch(p, fwd, &dnsv1.ManagedZone{ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{
		TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "10.1.0.3"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if z, err := svc.ManagedZones.Get(p, fwd).Do(); err != nil || len(z.ForwardingConfig.TargetNameServers) != 1 ||
		z.ForwardingConfig.TargetNameServers[0].Ipv4Address != "10.1.0.3" {
		t.Errorf("after patch: %+v %v", z, err)
	}
}

// TestGcloudDNSPolicies2350 (#2350, round 2): gcloud dns policies create,
// describe, list, update and delete; dns response-policies with their
// rules; managed-zones create of a forwarding zone (--forwarding-targets,
// --private-forwarding-targets), a peering zone (--target-network) and a
// public zone with --log-dns-queries.
func TestGcloudDNSPolicies2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	p := h.Project()
	sfx := dnsSuffix()
	net := "gc-dnspol-" + sfx
	pol, rp, fwd, peer, pub := "gc-pol-"+sfx, "gc-rp-"+sfx, "gc-fwd-"+sfx, "gc-peer-"+sfx, "gc-pub-"+sfx
	t.Cleanup(func() {
		_, _ = run("dns", "policies", "update", pol, "--networks", "")
		_, _ = run("dns", "policies", "delete", pol)
		_, _ = run("dns", "response-policies", "rules", "delete", "r1", "--response-policy", rp)
		_, _ = run("dns", "response-policies", "rules", "delete", "r2", "--response-policy", rp)
		_, _ = run("dns", "response-policies", "update", rp, "--networks", "")
		_, _ = run("dns", "response-policies", "delete", rp)
		for _, z := range []string{fwd, peer, pub} {
			dnsDeleteZone(svc, p, z)
		}
		_, _ = run("compute", "networks", "delete", net)
	})
	gc("compute", "networks", "create", net, "--subnet-mode", "custom")

	gc("dns", "policies", "create", pol, "--description", "by gcloud", "--networks", net, "--enable-inbound-forwarding", "--enable-logging",
		"--alternative-name-servers", "10.0.0.2", "--private-alternative-name-servers", "10.0.0.3")
	if got, err := svc.Policies.Get(p, pol).Do(); err != nil || !got.EnableInboundForwarding || !got.EnableLogging ||
		len(got.AlternativeNameServerConfig.TargetNameServers) != 2 || len(got.Networks) != 1 {
		t.Fatalf("the policy gcloud made: %+v %v", got, err)
	}
	if out := gc("dns", "policies", "describe", pol, "--format=value(description,enableLogging)"); !strings.Contains(out, "by gcloud") {
		t.Errorf("describe: %q", out)
	}
	if out := gc("dns", "policies", "list", "--format=value(name)"); !strings.Contains(out, pol) {
		t.Errorf("list: %q", out)
	}
	gc("dns", "policies", "update", pol, "--no-enable-logging", "--description", "changed")
	if got, _ := svc.Policies.Get(p, pol).Do(); got.EnableLogging || got.Description != "changed" {
		t.Errorf("after update: %+v", got)
	}
	if out, err := run("dns", "policies", "delete", pol); err == nil {
		t.Errorf("deleting a bound policy succeeded:\n%s", out)
	}
	gc("dns", "policies", "update", pol, "--networks", "")
	gc("dns", "policies", "delete", pol)

	gc("dns", "response-policies", "create", rp, "--description", "rp", "--networks", net)
	gc("dns", "response-policies", "rules", "create", "r1", "--response-policy", rp, "--dns-name", "*.googleapis.com.",
		"--local-data", "name=*.googleapis.com.,type=A,ttl=300,rrdatas=199.36.153.4")
	gc("dns", "response-policies", "rules", "create", "r2", "--response-policy", rp, "--dns-name", "www.googleapis.com.", "--behavior", "bypassResponsePolicy")
	if out := gc("dns", "response-policies", "rules", "list", rp, "--format=value(ruleName)"); !strings.Contains(out, "r1") || !strings.Contains(out, "r2") {
		t.Errorf("rules list: %q", out)
	}
	if r, err := svc.ResponsePolicyRules.Get(p, rp, "r1").Do(); err != nil || r.LocalData == nil || r.LocalData.LocalDatas[0].Rrdatas[0] != "199.36.153.4" {
		t.Errorf("rule r1: %+v %v", r, err)
	}
	gc("dns", "response-policies", "rules", "update", "r1", "--response-policy", rp,
		"--local-data", "name=*.googleapis.com.,type=A,ttl=60,rrdatas=199.36.153.8")
	if r, _ := svc.ResponsePolicyRules.Get(p, rp, "r1").Do(); r == nil || r.LocalData.LocalDatas[0].Ttl != 60 {
		t.Errorf("rule r1 after update: %+v", r)
	}
	if out := gc("dns", "response-policies", "describe", rp, "--format=value(description)"); !strings.Contains(out, "rp") {
		t.Errorf("response-policies describe: %q", out)
	}
	gc("dns", "response-policies", "rules", "delete", "r1", "--response-policy", rp)
	gc("dns", "response-policies", "rules", "delete", "r2", "--response-policy", rp)
	gc("dns", "response-policies", "update", rp, "--networks", "")
	gc("dns", "response-policies", "delete", rp)

	gc("dns", "managed-zones", "create", fwd, "--dns-name", "onprem"+sfx+".example.", "--description", "", "--visibility", "private",
		"--networks", net, "--forwarding-targets", "10.1.0.2", "--private-forwarding-targets", "192.0.3.4")
	if z, err := svc.ManagedZones.Get(p, fwd).Do(); err != nil || z.ForwardingConfig == nil || len(z.ForwardingConfig.TargetNameServers) != 2 {
		t.Fatalf("the forwarding zone: %+v %v", z, err)
	}
	gc("dns", "managed-zones", "create", peer, "--dns-name", "prod"+sfx+".internal.", "--description", "", "--visibility", "private",
		"--networks", net, "--target-network", net, "--target-project", p)
	if z, err := svc.ManagedZones.Get(p, peer).Do(); err != nil || z.PeeringConfig == nil || !strings.HasSuffix(z.PeeringConfig.TargetNetwork.NetworkUrl, "/networks/"+net) {
		t.Fatalf("the peering zone: %+v %v", z, err)
	}
	gc("dns", "managed-zones", "create", pub, "--dns-name", "pub"+sfx+".example.com.", "--description", "", "--log-dns-queries")
	if z, err := svc.ManagedZones.Get(p, pub).Do(); err != nil || z.CloudLoggingConfig == nil || !z.CloudLoggingConfig.EnableLogging {
		t.Fatalf("the logged zone: %+v %v", z, err)
	}
	gc("dns", "managed-zones", "update", pub, "--no-log-dns-queries")
	if z, _ := svc.ManagedZones.Get(p, pub).Do(); z.CloudLoggingConfig != nil && z.CloudLoggingConfig.EnableLogging {
		t.Errorf("logging after --no-log-dns-queries")
	}
}

// TestTerraformDNSPolicies2350 (#2350, round 2): google_dns_policy,
// google_dns_response_policy, google_dns_response_policy_rule and a
// forwarding and a peering google_dns_managed_zone apply, read back
// through the official client, plan clean, update in place and destroy.
func TestTerraformDNSPolicies2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	m := newTFModule(t)
	sfx := dnsSuffix()
	conf := func(logging bool, ip string) string {
		return fmt.Sprintf(`
terraform {
  required_providers {
    google      = { source = "hashicorp/google", version = %[5]q }
    google-beta = { source = "hashicorp/google-beta", version = %[5]q }
  }
}

resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = "tf-dnspol-%[2]s"
  auto_create_subnetworks = false
}

resource "google_dns_policy" "p" {
  project                   = %[1]q
  name                      = "tf-pol-%[2]s"
  enable_inbound_forwarding = true
  enable_logging            = %[3]t
  alternative_name_server_config {
    target_name_servers {
      ipv4_address = "10.0.0.2"
    }
    target_name_servers {
      ipv4_address    = "10.0.0.3"
      forwarding_path = "private"
    }
  }
  networks {
    network_url = google_compute_network.n.id
  }
}

resource "google_dns_response_policy" "rp" {
  project              = %[1]q
  response_policy_name = "tf-rp-%[2]s"
  networks {
    network_url = google_compute_network.n.id
  }
}

resource "google_dns_response_policy_rule" "r" {
  project         = %[1]q
  response_policy = google_dns_response_policy.rp.response_policy_name
  rule_name       = "r"
  dns_name        = "dns.example.com."
  local_data {
    local_datas {
      name    = "dns.example.com."
      type    = "A"
      ttl     = 300
      rrdatas = [%[4]q]
    }
  }
}

# behavior (passthru) is google-beta's alone.
resource "google_dns_response_policy_rule" "pass" {
  provider        = google-beta
  project         = %[1]q
  response_policy = google_dns_response_policy.rp.response_policy_name
  rule_name       = "pass"
  dns_name        = "www.example.com."
  behavior        = "bypassResponsePolicy"
}

resource "google_dns_managed_zone" "fwd" {
  project    = %[1]q
  name       = "tf-fwd-%[2]s"
  dns_name   = "onprem%[2]s.example."
  visibility = "private"
  private_visibility_config {
    networks {
      network_url = google_compute_network.n.id
    }
  }
  forwarding_config {
    target_name_servers {
      ipv4_address = "10.1.0.2"
    }
  }
}

resource "google_dns_managed_zone" "peer" {
  project    = %[1]q
  name       = "tf-peer-%[2]s"
  dns_name   = "prod%[2]s.internal."
  visibility = "private"
  private_visibility_config {
    networks {
      network_url = google_compute_network.n.id
    }
  }
  peering_config {
    target_network {
      network_url = google_compute_network.n.id
    }
  }
}
`, m.project, sfx, logging, ip, googleProviderVersion)
	}
	// Its own required_providers, with google-beta: m.write would add a second.
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(m.dir, "main.tf"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(conf(true, "192.0.2.1"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	if pol, err := svc.Policies.Get(m.project, "tf-pol-"+sfx).Do(); err != nil || !pol.EnableLogging || len(pol.AlternativeNameServerConfig.TargetNameServers) != 2 {
		t.Fatalf("the policy Terraform made: %+v %v", pol, err)
	}
	if r, err := svc.ResponsePolicyRules.Get(m.project, "tf-rp-"+sfx, "r").Do(); err != nil || r.LocalData.LocalDatas[0].Rrdatas[0] != "192.0.2.1" {
		t.Fatalf("the rule Terraform made: %+v %v", r, err)
	}
	if r, err := svc.ResponsePolicyRules.Get(m.project, "tf-rp-"+sfx, "pass").Do(); err != nil || r.Behavior != "bypassResponsePolicy" {
		t.Fatalf("the passthru rule Terraform made: %+v %v", r, err)
	}
	if z, err := svc.ManagedZones.Get(m.project, "tf-fwd-"+sfx).Do(); err != nil || z.ForwardingConfig == nil {
		t.Fatalf("the forwarding zone Terraform made: %+v %v", z, err)
	}
	if z, err := svc.ManagedZones.Get(m.project, "tf-peer-"+sfx).Do(); err != nil || z.PeeringConfig == nil {
		t.Fatalf("the peering zone Terraform made: %+v %v", z, err)
	}
	m.planClean()
	write(conf(false, "192.0.2.2"))
	m.apply()
	if pol, _ := svc.Policies.Get(m.project, "tf-pol-"+sfx).Do(); pol == nil || pol.EnableLogging {
		t.Fatalf("the policy after the update: %+v", pol)
	}
	if r, _ := svc.ResponsePolicyRules.Get(m.project, "tf-rp-"+sfx, "r").Do(); r == nil || r.LocalData.LocalDatas[0].Rrdatas[0] != "192.0.2.2" {
		t.Fatalf("the rule after the update: %+v", r)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := svc.Policies.Get(m.project, "tf-pol-"+sfx).Do(); dnsCode(err) != 404 {
		t.Errorf("the policy after destroy: %v", err)
	}
	if _, err := svc.ResponsePolicies.Get(m.project, "tf-rp-"+sfx).Do(); dnsCode(err) != 404 {
		t.Errorf("the response policy after destroy: %v", err)
	}
}

// buildDNSD compiles testdata/dnsd for the VMs' Linux.
func buildDNSD(ctx context.Context, t *testing.T) string {
	t.Helper()
	root := moduleRoot(t)
	out := filepath.Join(t.TempDir(), "dnsd")
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", out, "./testdata/dnsd")
	build.Dir = root
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile dnsd: %v\n%s", err, b)
	}
	return out
}
