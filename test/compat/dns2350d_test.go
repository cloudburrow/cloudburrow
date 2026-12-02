//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	container "cloud.google.com/go/container/apiv1"
	"cloud.google.com/go/container/apiv1/containerpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/protobuf/proto"
)

// dnsAuthQuery asks Cloud DNS's own server (EnvCloudDNS) for name, with
// the DO bit when do.
func dnsAuthQuery(t *testing.T, server, name string, qtype uint16, do bool) *mdns.Msg {
	t.Helper()
	m := new(mdns.Msg)
	m.SetQuestion(name, qtype)
	m.SetEdns0(4096, do)
	c := &mdns.Client{Net: "tcp", Timeout: 5 * time.Second}
	r, _, err := c.Exchange(m, server)
	if err != nil {
		t.Fatalf("query %s %s: %v", name, mdns.TypeToString[qtype], err)
	}
	return r
}

func dnsAddrs(m *mdns.Msg) string {
	var out []string
	for _, rr := range m.Answer {
		switch a := rr.(type) {
		case *mdns.A:
			out = append(out, a.A.String())
		case *mdns.AAAA:
			out = append(out, a.AAAA.String())
		}
	}
	return strings.Join(out, ",")
}

// dnsProxySubnet makes a REGIONAL_MANAGED_PROXY subnet of cidr on network
// in region: the subnet an outbound endpoint takes its address from.
func dnsProxySubnet(ctx context.Context, t *testing.T, h *Harness, network, region, name, cidr string) {
	t.Helper()
	subs, err := computeapi.NewSubnetworksRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	op, err := subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: h.Project(), Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(name), Network: proto.String(network), IpCidrRange: proto.String(cidr),
		Purpose: proto.String("REGIONAL_MANAGED_PROXY"), Role: proto.String("ACTIVE")}})
	if err != nil {
		t.Fatalf("proxy-only subnet: %v", err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := subs.Delete(context.Background(), &computepb.DeleteSubnetworkRequest{Project: h.Project(), Region: region, Subnetwork: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
}

// covers: dns.dnsKeys.list, dns.dnsKeys.get, dns.managedZones.getIamPolicy, dns.managedZones.setIamPolicy, dns.managedZones.testIamPermissions, dns.locations.list, dns.locations.get, dns.outboundEndpoints.create, dns.outboundEndpoints.get, dns.outboundEndpoints.list, dns.outboundEndpoints.patch, dns.outboundEndpoints.delete, dns.operations.list, dns.operations.get, dns.operations.cancel, dns.operations.delete
//
// TestCloudDNSRound3ThroughTheGoClient2350 (#2350, round 3), the official
// dns/v1 client, as dns/docs/dnssec-config, dns/docs/zones/manage-routing-policies,
// dns/docs/zones/managed-reverse-lookup-zones, dns/docs/zones/iam-per-resource-zones
// and dns/docs/outbound-endpoints-overview describe them:
//   - a public zone made with DNSSEC on has a key-signing and a
//     zone-signing key (dnsKeys list and get, a DS digest that is the
//     key's), and Cloud DNS's server answers its DNSKEY and records signed
//     (RRSIGs that verify with those keys) to a query with the DO bit, and
//     an NSEC3 denial of a name that does not exist;
//   - an ALIAS at a zone's apex answers with its target's addresses, and
//     DNSSEC is refused beside it;
//   - weighted round robin answers only items of weight above 0;
//     geo-based answers the asker's region's item (us-central1 for a
//     query from outside Google Cloud, here);
//   - failover answers the primary's external endpoint until its health
//     check finds it unhealthy, then the backup's records;
//   - a managed reverse lookup zone takes no record sets;
//   - a zone's IAM policy is set, read back and tested;
//   - an outbound endpoint takes an address of a proxy-only subnet
//     through its operation, and cannot be deleted while a forwarding zone
//     names it;
//   - a server policy takes DNS64 for all queries, not with inbound
//     forwarding.
func TestCloudDNSRound3ThroughTheGoClient2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	server := h.Endpoint(EnvCloudDNS)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := dnsSuffix()

	// DNSSEC.
	signed, domain := "ct-r3sig-"+sfx, "sig"+sfx+".example.com."
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: signed, DnsName: domain, Description: "",
		DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on"}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, signed) })
	if _, err := svc.ResourceRecordSets.Create(p, signed, &dnsv1.ResourceRecordSet{Name: "www." + domain, Type: "A", Ttl: 300,
		Rrdatas: []string{"192.0.2.10"}}).Do(); err != nil {
		t.Fatal(err)
	}
	keys, err := svc.DnsKeys.List(p, signed).DigestType("sha256").Do()
	if err != nil || len(keys.DnsKeys) != 2 {
		t.Fatalf("dnsKeys.list: %+v %v", keys, err)
	}
	var ksk, zsk *dnsv1.DnsKey
	for _, k := range keys.DnsKeys {
		if k.Type == "keySigning" {
			ksk = k
		} else {
			zsk = k
		}
	}
	if ksk == nil || zsk == nil || !ksk.IsActive || ksk.Algorithm != "rsasha256" || ksk.KeyLength != 2048 || zsk.KeyLength != 1024 {
		t.Fatalf("the keys: %+v %+v", ksk, zsk)
	}
	got, err := svc.DnsKeys.Get(p, signed, ksk.Id).DigestType("sha256").Do()
	if err != nil || got.KeyTag != ksk.KeyTag || len(got.Digests) != 1 {
		t.Fatalf("dnsKeys.get: %+v %v", got, err)
	}
	dnskeyOf := func(k *dnsv1.DnsKey, flags uint16) *mdns.DNSKEY {
		return &mdns.DNSKEY{Hdr: mdns.RR_Header{Name: domain, Rrtype: mdns.TypeDNSKEY, Class: mdns.ClassINET}, Flags: flags, Protocol: 3,
			Algorithm: mdns.RSASHA256, PublicKey: k.PublicKey}
	}
	kk, zk := dnskeyOf(ksk, 257), dnskeyOf(zsk, 256)
	if ds := kk.ToDS(mdns.SHA256); ds == nil || !strings.EqualFold(ds.Digest, got.Digests[0].Digest) || int64(kk.KeyTag()) != ksk.KeyTag {
		t.Errorf("the DS of the key-signing key: %v; the API's %s, tag %d", ds, got.Digests[0].Digest, ksk.KeyTag)
	}
	verify := func(what string, m *mdns.Msg, key *mdns.DNSKEY, rrtype uint16) {
		t.Helper()
		var set []mdns.RR
		var sig *mdns.RRSIG
		for _, rr := range m.Answer {
			if s, ok := rr.(*mdns.RRSIG); ok && s.TypeCovered == rrtype && s.KeyTag == key.KeyTag() {
				sig = s
			} else if rr.Header().Rrtype == rrtype {
				set = append(set, rr)
			}
		}
		if sig == nil || len(set) == 0 {
			t.Fatalf("%s: no RRSIG by key %d: %v", what, key.KeyTag(), m)
		}
		if err := sig.Verify(key, set); err != nil || !sig.ValidityPeriod(time.Now()) {
			t.Errorf("%s: the RRSIG does not verify: %v", what, err)
		}
	}
	verify("the DNSKEY RRset", dnsAuthQuery(t, server, domain, mdns.TypeDNSKEY, true), kk, mdns.TypeDNSKEY)
	verify("www's A", dnsAuthQuery(t, server, "www."+domain, mdns.TypeA, true), zk, mdns.TypeA)
	if m := dnsAuthQuery(t, server, "www."+domain, mdns.TypeA, false); len(m.Answer) != 1 {
		t.Errorf("without the DO bit the answer is signed: %v", m)
	}
	nx := dnsAuthQuery(t, server, "nope."+domain, mdns.TypeA, true)
	n3 := 0
	for _, rr := range nx.Ns {
		if _, ok := rr.(*mdns.NSEC3); ok {
			n3++
		}
	}
	if nx.Rcode != mdns.RcodeNameError || n3 == 0 {
		t.Errorf("the denial of a name that does not exist: %v", nx)
	}

	// ALIAS, and routing policies, in a zone without DNSSEC.
	pub, pd := "ct-r3pub-"+sfx, "pub"+sfx+".example.com."
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: pub, DnsName: pd, Description: ""}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, pub) })
	if _, err := svc.ResourceRecordSets.Create(p, pub, &dnsv1.ResourceRecordSet{Name: pd, Type: "ALIAS", Ttl: 60,
		Rrdatas: []string{"www." + domain}}).Do(); err != nil {
		t.Fatal(err)
	}
	if got := dnsAddrs(dnsAuthQuery(t, server, pd, mdns.TypeA, false)); got != "192.0.2.10" {
		t.Errorf("the apex ALIAS answers %q; want its target's 192.0.2.10", got)
	}
	if _, err := svc.ManagedZones.Patch(p, pub, &dnsv1.ManagedZone{DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on"}}).Do(); dnsCode(err) != 400 {
		t.Errorf("DNSSEC on beside an ALIAS = %v; want 400", err)
	}
	if _, err := svc.ResourceRecordSets.Create(p, pub, &dnsv1.ResourceRecordSet{Name: "wrr." + pd, Type: "A", Ttl: 5,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{
			{Weight: 1, Rrdatas: []string{"192.0.2.21"}}, {Weight: 0, Rrdatas: []string{"192.0.2.22"}, ForceSendFields: []string{"Weight"}}}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if got := dnsAddrs(dnsAuthQuery(t, server, "wrr."+pd, mdns.TypeA, false)); got != "192.0.2.21" {
			t.Fatalf("weighted round robin answered %q; only the item of weight 1 should be", got)
		}
	}
	if _, err := svc.ResourceRecordSets.Create(p, pub, &dnsv1.ResourceRecordSet{Name: "geo." + pd, Type: "A", Ttl: 5,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Geo: &dnsv1.RRSetRoutingPolicyGeoPolicy{Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{
			{Location: "europe-west1", Rrdatas: []string{"192.0.2.31"}}, {Location: "us-central1", Rrdatas: []string{"192.0.2.32"}}}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if got := dnsAddrs(dnsAuthQuery(t, server, "geo."+pd, mdns.TypeA, false)); got != "192.0.2.32" {
		t.Errorf("geo-based answered %q; want us-central1's 192.0.2.32", got)
	}
	if _, err := svc.ResourceRecordSets.Create(p, pub, &dnsv1.ResourceRecordSet{Name: "bad." + pd, Type: "A", Ttl: 5,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Geo: &dnsv1.RRSetRoutingPolicyGeoPolicy{Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{
			{Location: "mars-central1", Rrdatas: []string{"192.0.2.1"}}}}}}).Do(); dnsCode(err) != 400 {
		t.Errorf("a geo item of no region = %v; want 400", err)
	}
	// Failover on an external endpoint's health: 192.0.2.1 (TEST-NET-1)
	// never answers the health check's TCP probe. A health check of
	// external endpoints has three source regions, and so an interval of
	// at least 30 seconds; the first probe is at once.
	hcs, err := computeapi.NewHealthChecksRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	hc := "ct-r3hc-" + sfx
	op, err := hcs.Insert(ctx, &computepb.InsertHealthCheckRequest{Project: p, HealthCheckResource: &computepb.HealthCheck{Name: proto.String(hc),
		Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)}, CheckIntervalSec: proto.Int32(30),
		TimeoutSec: proto.Int32(2), UnhealthyThreshold: proto.Int32(1), HealthyThreshold: proto.Int32(1),
		SourceRegions: []string{"us-central1", "us-east1", "europe-west1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := hcs.Delete(context.Background(), &computepb.DeleteHealthCheckRequest{Project: p, HealthCheck: hc}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if _, err := svc.ResourceRecordSets.Create(p, pub, &dnsv1.ResourceRecordSet{Name: "fo." + pd, Type: "A", Ttl: 5,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{HealthCheck: "projects/" + p + "/global/healthChecks/" + hc,
			PrimaryBackup: &dnsv1.RRSetRoutingPolicyPrimaryBackupPolicy{
				PrimaryTargets: &dnsv1.RRSetRoutingPolicyHealthCheckTargets{ExternalEndpoints: []string{"192.0.2.1"}},
				BackupGeoTargets: &dnsv1.RRSetRoutingPolicyGeoPolicy{Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{
					{Location: "us-central1", Rrdatas: []string{"192.0.2.99"}}}}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(90*time.Second, func() bool { return dnsAddrs(dnsAuthQuery(t, server, "fo."+pd, mdns.TypeA, false)) == "192.0.2.99" }) {
		t.Errorf("failover still answers %q once the primary fails its health check; want the backup's 192.0.2.99",
			dnsAddrs(dnsAuthQuery(t, server, "fo."+pd, mdns.TypeA, false)))
	}

	// A managed reverse lookup zone.
	net := dnsNetwork(ctx, t, h, "ct-r3net-"+sfx)
	rev := "ct-r3rev-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: rev, DnsName: "77.10.in-addr.arpa.", Description: "", Visibility: "private",
		ReverseLookupConfig:     &dnsv1.ManagedZoneReverseLookupConfig{},
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: net}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, rev) })
	if mz, err := svc.ManagedZones.Get(p, rev).Do(); err != nil || mz.ReverseLookupConfig == nil {
		t.Errorf("the reverse zone reads back as %+v %v", mz, err)
	}
	if _, err := svc.ResourceRecordSets.Create(p, rev, &dnsv1.ResourceRecordSet{Name: "5.0.77.10.in-addr.arpa.", Type: "PTR", Ttl: 5,
		Rrdatas: []string{"x.example."}}).Do(); dnsCode(err) != 400 {
		t.Errorf("a record set in a managed reverse lookup zone = %v; want 400", err)
	}

	// IAM on a zone.
	res := "projects/" + p + "/managedZones/" + pub
	pol, err := svc.ManagedZones.GetIamPolicy(res, &dnsv1.GoogleIamV1GetIamPolicyRequest{}).Do()
	if err != nil {
		t.Fatal(err)
	}
	pol.Bindings = append(pol.Bindings, &dnsv1.GoogleIamV1Binding{Role: "roles/dns.reader", Members: []string{"user:r3@example.com"}})
	if _, err := svc.ManagedZones.SetIamPolicy(res, &dnsv1.GoogleIamV1SetIamPolicyRequest{Policy: pol}).Do(); err != nil {
		t.Fatal(err)
	}
	if back, err := svc.ManagedZones.GetIamPolicy(res, &dnsv1.GoogleIamV1GetIamPolicyRequest{}).Do(); err != nil || len(back.Bindings) != 1 ||
		back.Bindings[0].Role != "roles/dns.reader" || back.Etag == pol.Etag {
		t.Errorf("the policy reads back as %+v %v", back, err)
	}
	if tp, err := svc.ManagedZones.TestIamPermissions(res, &dnsv1.GoogleIamV1TestIamPermissionsRequest{
		Permissions: []string{"dns.managedZones.get", "dns.resourceRecordSets.list"}}).Do(); err != nil || len(tp.Permissions) != 2 {
		t.Errorf("testIamPermissions: %+v %v", tp, err)
	}

	// Outbound endpoints (Preview) and the v1 locations.
	if locs, err := svc.Locations.List("projects/" + p).Do(); err != nil || len(locs.Locations) == 0 {
		t.Fatalf("locations.list: %+v %v", locs, err)
	}
	dnsProxySubnet(ctx, t, h, net, "us-central1", "ct-r3proxy-"+sfx, "10.78.0.0/23")
	parent := "projects/" + p + "/locations/us-central1"
	eop, err := svc.OutboundEndpoints.Create(parent, &dnsv1.OutboundEndpoint{Network: net,
		Subnetwork: "projects/" + p + "/regions/us-central1/subnetworks/ct-r3proxy-" + sfx, Description: "r3"}).OutboundEndpointId("oe" + sfx).Do()
	if err != nil {
		t.Fatal(err)
	}
	oe := parent + "/outboundEndpoints/oe" + sfx
	t.Cleanup(func() { _, _ = svc.OutboundEndpoints.Delete(oe).Do() })
	if !eop.Done {
		if !dnsEventually(60*time.Second, func() bool { o, err := svc.Operations.Get(eop.Name).Do(); return err == nil && o.Done }) {
			t.Fatalf("the create operation %s is not done", eop.Name)
		}
	}
	e, err := svc.OutboundEndpoints.Get(oe).Do()
	if err != nil || !strings.HasPrefix(e.EndpointIp, "10.78.") {
		t.Fatalf("the endpoint: %+v %v", e, err)
	}
	if l, err := svc.OutboundEndpoints.List(parent).Do(); err != nil || len(l.OutboundEndpoints) != 1 {
		t.Errorf("outboundEndpoints.list: %+v %v", l, err)
	}
	if _, err := svc.OutboundEndpoints.Patch(oe, &dnsv1.OutboundEndpoint{Description: "changed"}).UpdateMask("description").Do(); err != nil {
		t.Errorf("outboundEndpoints.patch: %v", err)
	}
	fwd := "ct-r3fwd-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: fwd, DnsName: "onprem" + sfx + ".example.", Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: net}}},
		ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "10.77.0.53"}},
			OutboundEndpoints: []*dnsv1.ManagedZoneForwardingConfigOutboundEndpoint{{Name: oe}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.OutboundEndpoints.Delete(oe).Do(); err == nil {
		t.Error("an outbound endpoint a forwarding zone names was deleted")
	}
	dnsDeleteZone(svc, p, fwd)
	if _, err := svc.OutboundEndpoints.Delete(oe).Do(); err != nil {
		t.Errorf("outboundEndpoints.delete: %v", err)
	}
	if ops, err := svc.Operations.List(parent).Do(); err != nil || len(ops.Operations) == 0 {
		t.Errorf("operations.list: %+v %v", ops, err)
	}
	// The create operation was done when it was answered: cancelling it
	// changes nothing, deleting it forgets it.
	if _, err := svc.Operations.Cancel(eop.Name).Do(); err != nil {
		t.Errorf("operations.cancel: %v", err)
	}
	if o, err := svc.Operations.Get(eop.Name).Do(); err != nil || !o.Done {
		t.Errorf("the operation after cancel: %+v %v", o, err)
	}
	if _, err := svc.Operations.Delete(eop.Name).Do(); err != nil {
		t.Errorf("operations.delete: %v", err)
	}
	if _, err := svc.Operations.Get(eop.Name).Do(); dnsCode(err) != 404 {
		t.Errorf("a deleted operation = %v; want 404", err)
	}

	// DNS64.
	pol64 := "ct-r3six-" + sfx
	if _, err := svc.Policies.Create(p, &dnsv1.Policy{Name: pol64, Description: "", Dns64Config: &dnsv1.PolicyDns64Config{
		Scope: &dnsv1.PolicyDns64ConfigScope{AllQueries: true}}, Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: net}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = svc.Policies.Patch(p, pol64, &dnsv1.Policy{Networks: []*dnsv1.PolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
		_ = svc.Policies.Delete(p, pol64).Do()
	})
	if got, err := svc.Policies.Get(p, pol64).Do(); err != nil || got.Dns64Config == nil || !got.Dns64Config.Scope.AllQueries {
		t.Errorf("the DNS64 policy: %+v %v", got, err)
	}
	if _, err := svc.Policies.Patch(p, pol64, &dnsv1.Policy{EnableInboundForwarding: true}).Do(); dnsCode(err) != 400 {
		t.Errorf("DNS64 with inbound forwarding = %v; want 400", err)
	}
}

// TestGcloudDNSRound3 (#2350, round 3): gcloud dns managed-zones create
// with --dnssec-state on and dns dns-keys list and describe; a managed
// reverse lookup zone (--managed-reverse-lookup); record-sets create with
// --routing-policy-type WRR and GEO; beta managed-zones set-iam-policy
// and get-iam-policy (GA gcloud has neither, nor any add-iam-policy-binding).
func TestGcloudDNSRound3(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	gc, run, work := dnsGcloud(t, h)
	p := h.Project()
	sfx := dnsSuffix()
	zone, rev := "gc-r3sig-"+sfx, "gc-r3rev-"+sfx
	domain := "gcr3" + sfx + ".example.com."
	t.Cleanup(func() {
		dnsDeleteZone(svc, p, zone)
		dnsDeleteZone(svc, p, rev)
	})
	gc("dns", "managed-zones", "create", zone, "--dns-name", domain, "--description", "signed", "--dnssec-state", "on")
	if mz, err := svc.ManagedZones.Get(p, zone).Do(); err != nil || mz.DnssecConfig == nil || mz.DnssecConfig.State != "on" {
		t.Fatalf("the signed zone: %+v %v", mz, err)
	}
	out := gc("dns", "dns-keys", "list", "--zone", zone, "--format=value(id,type,keyTag)")
	if !strings.Contains(out, "keySigning") || !strings.Contains(out, "zoneSigning") {
		t.Fatalf("dns-keys list: %q", out)
	}
	id := strings.Fields(strings.Split(strings.TrimSpace(out), "\n")[0])[0]
	if d := gc("dns", "dns-keys", "describe", id, "--zone", zone, "--format=value(algorithm,isActive)"); !strings.Contains(d, "rsasha256") {
		t.Errorf("dns-keys describe: %q", d)
	}
	gc("dns", "record-sets", "create", "wrr."+domain, "--zone", zone, "--type", "A", "--ttl", "30",
		"--routing-policy-type", "WRR", "--routing-policy-data", "1=192.0.2.1;0=192.0.2.2")
	if r, err := svc.ResourceRecordSets.Get(p, zone, "wrr."+domain, "A").Do(); err != nil || r.RoutingPolicy == nil || r.RoutingPolicy.Wrr == nil ||
		len(r.RoutingPolicy.Wrr.Items) != 2 {
		t.Errorf("the WRR record set: %+v %v", r, err)
	}
	gc("dns", "record-sets", "create", "geo."+domain, "--zone", zone, "--type", "A", "--ttl", "30",
		"--routing-policy-type", "GEO", "--routing-policy-data", "us-central1=192.0.2.3;europe-west1=192.0.2.4")
	if r, err := svc.ResourceRecordSets.Get(p, zone, "geo."+domain, "A").Do(); err != nil || r.RoutingPolicy == nil || r.RoutingPolicy.Geo == nil ||
		len(r.RoutingPolicy.Geo.Items) != 2 {
		t.Errorf("the GEO record set: %+v %v", r, err)
	}
	if out, err := run("dns", "record-sets", "create", "bad."+domain, "--zone", zone, "--type", "A", "--ttl", "30",
		"--routing-policy-type", "GEO", "--routing-policy-data", "mars-central1=192.0.2.5"); err == nil {
		t.Errorf("a geo item of no region was taken:\n%s", out)
	}
	polFile := filepath.Join(work, "policy.json")
	if err := os.WriteFile(polFile, []byte(`{"bindings":[{"role":"roles/dns.reader","members":["user:gc@example.com"]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	gc("beta", "dns", "managed-zones", "set-iam-policy", zone, "--policy-file", polFile)
	if out := gc("beta", "dns", "managed-zones", "get-iam-policy", zone, "--format=json"); !strings.Contains(out, "roles/dns.reader") || !strings.Contains(out, "user:gc@example.com") {
		t.Errorf("get-iam-policy: %s", out)
	}
	net := dnsNetwork(context.Background(), t, h, "gc-r3net-"+sfx)
	gc("dns", "managed-zones", "create", rev, "--dns-name", "76.10.in-addr.arpa.", "--description", "", "--visibility", "private",
		"--networks", net[strings.LastIndex(net, "/")+1:], "--managed-reverse-lookup")
	if mz, err := svc.ManagedZones.Get(p, rev).Do(); err != nil || mz.ReverseLookupConfig == nil {
		t.Errorf("the reverse zone: %+v %v", mz, err)
	}
	for _, r := range []string{"wrr", "geo"} {
		gc("dns", "record-sets", "delete", r+"."+domain, "--zone", zone, "--type", "A")
	}
}

// dnsGcloud runs gcloud against the instance: gc fails the test on an
// error, run returns it.
func dnsGcloud(t *testing.T, h *Harness) (gc func(args ...string) string, run func(args ...string) (string, error), work string) {
	t.Helper()
	return dnsGcloudIn(t, h, h.Project())
}

// dnsGcloudIn is dnsGcloud in project.
func dnsGcloudIn(t *testing.T, h *Harness, project string) (gc func(args ...string) string, run func(args ...string) (string, error), work string) {
	t.Helper()
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	work = t.TempDir()
	run = func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", project, "--quiet")...)
		cmd.Dir = work
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc = func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	return gc, run, work
}

// TestTerraformDNSRound3 (#2350, round 3): google_dns_managed_zone with
// dnssec_config and the google_dns_keys data source's DS record, a
// google_dns_record_set with a weighted round robin routing_policy, a
// managed reverse lookup zone (google-beta's reverse_lookup), and
// google_dns_managed_zone_iam_member; read back through the official
// client, plan clean, destroy.
func TestTerraformDNSRound3(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	m := newTFModule(t)
	sfx := dnsSuffix()
	domain := "tfr3" + sfx + ".example.com."
	// Its own required_providers, with google-beta, whose alone
	// reverse_lookup is: m.write would add a second.
	body := fmt.Sprintf(`
terraform {
  required_providers {
    google      = { source = "hashicorp/google", version = %[4]q }
    google-beta = { source = "hashicorp/google-beta", version = %[4]q }
  }
}

resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = "tf-r3net-%[2]s"
  auto_create_subnetworks = false
}

resource "google_dns_managed_zone" "signed" {
  project     = %[1]q
  name        = "tf-r3sig-%[2]s"
  dns_name    = %[3]q
  description = "signed"
  dnssec_config {
    state = "on"
  }
}

data "google_dns_keys" "keys" {
  managed_zone = google_dns_managed_zone.signed.id
}

output "ds" {
  value = data.google_dns_keys.keys.key_signing_keys[0].ds_record
}

resource "google_dns_record_set" "wrr" {
  project      = %[1]q
  managed_zone = google_dns_managed_zone.signed.name
  name         = "wrr.%[3]s"
  type         = "A"
  ttl          = 30
  routing_policy {
    wrr {
      weight  = 1
      rrdatas = ["192.0.2.1"]
    }
    wrr {
      weight  = 0
      rrdatas = ["192.0.2.2"]
    }
  }
}

resource "google_dns_managed_zone" "rev" {
  provider       = google-beta
  project        = %[1]q
  name           = "tf-r3rev-%[2]s"
  dns_name       = "75.10.in-addr.arpa."
  visibility     = "private"
  reverse_lookup = true
  private_visibility_config {
    networks {
      network_url = google_compute_network.n.id
    }
  }
}

resource "google_dns_managed_zone_iam_member" "reader" {
  project      = %[1]q
  managed_zone = google_dns_managed_zone.signed.name
  role         = "roles/dns.reader"
  member       = "user:tf@example.com"
}
`, m.project, sfx, domain, googleProviderVersion)
	if err := os.WriteFile(filepath.Join(m.dir, "main.tf"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	m.must("init", "-input=false", "-no-color")
	m.apply()
	sig := "tf-r3sig-" + sfx
	if mz, err := svc.ManagedZones.Get(m.project, sig).Do(); err != nil || mz.DnssecConfig == nil || mz.DnssecConfig.State != "on" {
		t.Fatalf("the signed zone Terraform made: %+v %v", mz, err)
	}
	if ds := strings.TrimSpace(m.stdout("output", "-raw", "ds")); !strings.Contains(ds, " 8 2 ") {
		t.Errorf("the DS record from google_dns_keys: %q", ds)
	}
	if r, err := svc.ResourceRecordSets.Get(m.project, sig, "wrr."+domain, "A").Do(); err != nil || r.RoutingPolicy == nil || len(r.RoutingPolicy.Wrr.Items) != 2 {
		t.Fatalf("the WRR record set Terraform made: %+v %v", r, err)
	}
	if mz, err := svc.ManagedZones.Get(m.project, "tf-r3rev-"+sfx).Do(); err != nil || mz.ReverseLookupConfig == nil {
		t.Fatalf("the reverse zone Terraform made: %+v %v", mz, err)
	}
	if pol, err := svc.ManagedZones.GetIamPolicy("projects/"+m.project+"/managedZones/"+sig, &dnsv1.GoogleIamV1GetIamPolicyRequest{}).Do(); err != nil ||
		len(pol.Bindings) != 1 || pol.Bindings[0].Members[0] != "user:tf@example.com" {
		t.Fatalf("the zone's policy: %+v %v", pol, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := svc.ManagedZones.Get(m.project, sig).Do(); dnsCode(err) != 404 {
		t.Errorf("after destroy: %v", err)
	}
}

// covers: dns.managedZones.create, dns.resourceRecordSets.create
//
// TestCloudDNSRound3FromVMs2350 (#2350, round 3): from a VM on the default
// network in us-central1-a (dnsd -dig, a small dig, against the guest's
// own resolver, and getent):
//   - Compute Engine's internal DNS: another VM's zonal name
//     (VM.ZONE.c.PROJECT.internal) and its short name through the search
//     domains, and the PTR of its address, the zonal name;
//   - a managed reverse lookup zone of the subnet's range still answers
//     the VMs' PTRs;
//   - a private zone of the VM's own zonal DNS name: the zone answers dig,
//     but /etc/hosts, which carries the VM's own name, comes first for
//     getent;
//   - a geo-based routing policy answers us-central1's item, weighted
//     round robin only items of weight above 0;
//   - a forwarding zone through an outbound endpoint: the target, dnsd on
//     another VM, is asked from the endpoint's address once a firewall
//     rule lets the proxy-only subnet in on port 53.
func TestCloudDNSRound3FromVMs2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := dnsSuffix()
	dnsd := buildDNSD(ctx, t)
	def := "projects/" + p + "/global/networks/default"
	vms := newVPCVMs(ctx, t, h, zone)
	srv, cli := "ct-r3srv-"+sfx, "ct-r3cli-"+sfx
	ips := vms.make(map[string]*computepb.NetworkInterface{srv: {Network: proto.String("global/networks/default")},
		cli: {Network: proto.String("global/networks/default")}})
	vms.push(srv, dnsd, "/tmp/dnsd", "sudo systemd-run --unit=dnsd /tmp/dnsd -ip 10.99.0.1")
	vms.push(cli, dnsd, "/tmp/dnsd", "true")
	dig := func(name, typ string) string {
		return strings.TrimSpace(vms.run(cli, "/tmp/dnsd -dig "+name+" -type "+typ))
	}
	eventually := func(what, name, typ, want string) {
		t.Helper()
		if !dnsEventually(90*time.Second, func() bool { return strings.Contains(dig(name, typ), want) }) {
			t.Fatalf("%s: dig %s %s on the VM = %q; want %s", what, name, typ, dig(name, typ), want)
		}
	}
	internal := "." + zone + ".c." + p + ".internal."
	eventually("internal DNS", srv+internal, "A", ips[srv])
	if got := strings.TrimSpace(vms.run(cli, "getent ahostsv4 "+srv+" | awk 'NR==1{print $1}'")); got != ips[srv] {
		t.Errorf("the short name through the search domains: %q; want %s", got, ips[srv])
	}
	eventually("the PTR of a VM", ips[srv], "PTR", srv+internal)

	// A managed reverse lookup zone of the subnet's range.
	rev := "ct-r3rev-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: rev, DnsName: "128.10.in-addr.arpa.", Description: "", Visibility: "private",
		ReverseLookupConfig:     &dnsv1.ManagedZoneReverseLookupConfig{},
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: def}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, rev) })
	if strings.HasPrefix(ips[srv], "10.128.") {
		eventually("a managed reverse lookup zone", ips[srv], "PTR", srv+internal)
	}

	// A private zone of the VM's own zonal name: dig sees the zone,
	// getent /etc/hosts.
	own := "ct-r3own-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: own, DnsName: strings.TrimPrefix(internal, "."), Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: def}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, own) })
	if _, err := svc.ResourceRecordSets.Create(p, own, &dnsv1.ResourceRecordSet{Name: cli + internal, Type: "A", Ttl: 5,
		Rrdatas: []string{"10.9.9.9"}}).Do(); err != nil {
		t.Fatal(err)
	}
	eventually("a private zone of the VM's own name", cli+internal, "A", "10.9.9.9")
	if got := strings.TrimSpace(vms.run(cli, "getent ahostsv4 "+strings.TrimSuffix(cli+internal, ".")+" | awk 'NR==1{print $1}'")); got != ips[cli] {
		t.Errorf("getent of the VM's own name = %q; want %s from /etc/hosts", got, ips[cli])
	}
	dnsDeleteZone(svc, p, own)

	// Routing policies in a private zone.
	pz, pd := "ct-r3rt-"+sfx, "rt"+sfx+".internal."
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: pz, DnsName: pd, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: def}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, pz) })
	if _, err := svc.Changes.Create(p, pz, &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{
		{Name: "geo." + pd, Type: "A", Ttl: 5, RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Geo: &dnsv1.RRSetRoutingPolicyGeoPolicy{
			Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{{Location: "europe-west1", Rrdatas: []string{"10.1.0.2"}},
				{Location: region, Rrdatas: []string{"10.1.0.1"}}}}}},
		{Name: "wrr." + pd, Type: "A", Ttl: 5, RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{
			Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{{Weight: 0, Rrdatas: []string{"10.2.0.2"}, ForceSendFields: []string{"Weight"}},
				{Weight: 5, Rrdatas: []string{"10.2.0.1"}}}}}},
	}}).Do(); err != nil {
		t.Fatal(err)
	}
	eventually("geo-based", "geo."+pd, "A", "10.1.0.1")
	eventually("weighted round robin", "wrr."+pd, "A", "10.2.0.1")
	for i := 0; i < 3; i++ {
		if got := dig("wrr."+pd, "A"); !strings.Contains(got, "10.2.0.1") || strings.Contains(got, "10.2.0.2") {
			t.Fatalf("weighted round robin from the VM: %q", got)
		}
	}

	// A forwarding zone through an outbound endpoint.
	dnsProxySubnet(ctx, t, h, def, region, "ct-r3proxy-"+sfx, "10.79.0.0/23")
	parent := "projects/" + p + "/locations/" + region
	if _, err := svc.OutboundEndpoints.Create(parent, &dnsv1.OutboundEndpoint{Network: def,
		Subnetwork: "projects/" + p + "/regions/" + region + "/subnetworks/ct-r3proxy-" + sfx}).OutboundEndpointId("oe" + sfx).Do(); err != nil {
		t.Fatal(err)
	}
	oe := parent + "/outboundEndpoints/oe" + sfx
	e, err := svc.OutboundEndpoints.Get(oe).Do()
	if err != nil {
		t.Fatal(err)
	}
	fwd, fd := "ct-r3fwd-"+sfx, "onprem"+sfx+".example."
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: fwd, DnsName: fd, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: def}}},
		ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: ips[srv]}},
			OutboundEndpoints: []*dnsv1.ManagedZoneForwardingConfigOutboundEndpoint{{Name: oe}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dnsDeleteZone(svc, p, fwd)
		_, _ = svc.OutboundEndpoints.Delete(oe).Do()
	})
	// The query leaves from the endpoint's address in the proxy-only
	// subnet: no rule lets 10.79.0.0/23 reach the server yet, so the
	// forwarding zone answers SERVFAIL until one does.
	eventually("a forwarding zone through an outbound endpoint before the firewall allows it", "host."+fd, "A", "SERVFAIL")
	fws, err := computeapi.NewFirewallsRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	fw := "ct-r3fw-" + sfx
	op, err := fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{Name: proto.String(fw),
		Network: proto.String("global/networks/default"), SourceRanges: []string{"10.79.0.0/23"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"53"}}, {IPProtocol: proto.String("udp"), Ports: []string{"53"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: p, Firewall: fw}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	eventually("a forwarding zone through an outbound endpoint", "host."+fd, "A", "10.99.0.1")
	if !strings.HasPrefix(e.EndpointIp, "10.79.") {
		t.Errorf("the endpoint's address %s is not in its proxy-only subnet 10.79.0.0/23", e.EndpointIp)
	}
}

// covers: google.cloud.run.v2.Jobs/CreateJob, google.cloud.run.v2.Jobs/RunJob
//
// TestCloudRunJobResolvesPrivateZones2350 (#2350, round 3): a Cloud Run
// job's task with Direct VPC egress on the default network fetches a VM's
// page by a private zone's name bound to that network, as a service does
// (TestCloudRunResolvesPrivateZones2350); without VPC egress the task
// does not resolve it and fails.
func TestCloudRunJobResolvesPrivateZones2350(t *testing.T) {
	h := New(t)
	jc, _ := runJobClients(t, h)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone = "us-central1-a"
	sfx := dnsSuffix()
	vms := newVPCVMs(ctx, t, h, zone)
	web := "ct-r3jobweb-" + sfx
	ip := vms.make(map[string]*computepb.NetworkInterface{web: {Network: proto.String("global/networks/default")}})[web]
	vms.eventually("the VM serves", web, "curl -s -m 5 http://127.0.0.1/", "VM-"+web)
	domain := "job" + sfx + ".internal."
	dnsPrivateZone(t, svc, p, "ct-r3jobzone-"+sfx, domain, ip, []string{"projects/" + p + "/global/networks/default"}, nil)
	script := `for i in $(seq 1 30); do wget -q -T 5 -O - http://db.` + strings.TrimSuffix(domain, ".") + `/ | grep -q VM- && exit 0; sleep 2; done; exit 1`
	run := func(id string, vpc *runpb.VpcAccess) error {
		t.Helper()
		job := shellJob(script, 1, nil)
		job.Template.Template.VpcAccess = vpc
		name := runParent(h) + "/jobs/" + id
		op, err := jc.CreateJob(ctx, &runpb.CreateJobRequest{Parent: runParent(h), JobId: id, Job: job})
		if err != nil {
			t.Fatalf("CreateJob(%s): %v", id, err)
		}
		t.Cleanup(func() { _, _ = jc.DeleteJob(context.Background(), &runpb.DeleteJobRequest{Name: name}) })
		if _, err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
		rop, err := jc.RunJob(ctx, &runpb.RunJobRequest{Name: name})
		if err != nil {
			t.Fatalf("RunJob(%s): %v", id, err)
		}
		_, err = rop.Wait(ctx)
		return err
	}
	if err := run("ct-r3job-"+sfx, &runpb.VpcAccess{Egress: runpb.VpcAccess_PRIVATE_RANGES_ONLY,
		NetworkInterfaces: []*runpb.VpcAccess_NetworkInterface{{Network: "default", Subnetwork: "default"}}}); err != nil {
		t.Fatalf("the job with Direct VPC egress did not reach db.%s: %v", domain, err)
	}
	if err := run("ct-r3jobnone-"+sfx, nil); err == nil {
		t.Error("a job without VPC egress resolved and reached the private name")
	}
}

// gkeDNSCluster makes a one-node cluster in zone, deleted at the end, and
// answers its name and a kubeconfig for it.
func gkeDNSCluster(ctx context.Context, t *testing.T, g *container.ClusterManagerClient, p, zone, cluster string) (string, string) {
	t.Helper()
	parent := "projects/" + p + "/locations/" + zone
	name := parent + "/clusters/" + cluster
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: name}); err == nil {
			gkeWait(t, g, p, zone, op)
		}
	})
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cluster, MaintenancePolicy: gkeNoAutoUpgrade(),
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
		NodePools:  []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return name, gkeKubeconfig(t, c)
}

// TestGKEPodsRoutingPolicies2350 is round 3 of a Kubernetes Engine pod's
// resolution (#2350): in a private zone bound to the cluster, a geo-based
// record set answers the cluster's region's item (us-central1 for a
// cluster in us-central1-c), and a managed reverse lookup zone bound to
// the cluster answers NXDOMAIN for an address no VM holds.
func TestGKEPodsRoutingPolicies2350(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h)
	svc := dnsClient(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	instance := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if instance == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set: the probe is loaded into the cluster by kind")
	}
	ctx := context.Background()
	p := h.Project()
	sfx := dnsSuffix()
	const zone, cluster = "us-central1-c", "dns-2350r3"
	name, kc := gkeDNSCluster(ctx, t, g, p, zone, cluster)
	gkeDeployProbe(ctx, t, instance, name, kc)
	probe := func(q url.Values) string {
		out, err := exec.Command("kubectl", "--kubeconfig", kc, "get", "--raw",
			"/api/v1/namespaces/upgrade/services/probe:80/proxy/lookup?"+q.Encode()).CombinedOutput()
		if err != nil {
			return "kubectl: " + err.Error() + ": " + string(out)
		}
		var v struct {
			Addrs []string `json:"addrs"`
			Error string   `json:"error"`
		}
		if err := json.Unmarshal(out, &v); err != nil {
			return string(out)
		}
		if v.Error != "" {
			return "error: " + v.Error
		}
		return strings.Join(v.Addrs, ",")
	}
	pz, pd := "ct-gker3-"+sfx, "r3"+sfx+".internal."
	vis := &dnsv1.ManagedZonePrivateVisibilityConfig{GkeClusters: []*dnsv1.ManagedZonePrivateVisibilityConfigGKECluster{{GkeClusterName: name}}}
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: pz, DnsName: pd, Description: "", Visibility: "private", PrivateVisibilityConfig: vis}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, pz) })
	if _, err := svc.ResourceRecordSets.Create(p, pz, &dnsv1.ResourceRecordSet{Name: "geo." + pd, Type: "A", Ttl: 5,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Geo: &dnsv1.RRSetRoutingPolicyGeoPolicy{Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{
			{Location: "europe-west1", Rrdatas: []string{"10.3.0.2"}}, {Location: "us-central1", Rrdatas: []string{"10.3.0.1"}}}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(90*time.Second, func() bool { return probe(url.Values{"name": {"geo." + pd}}) == "10.3.0.1" }) {
		t.Fatalf("the pod resolves geo.%s to %q; want us-central1's 10.3.0.1", pd, probe(url.Values{"name": {"geo." + pd}}))
	}
	rev := "ct-gker3rev-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: rev, DnsName: "74.10.in-addr.arpa.", Description: "", Visibility: "private",
		ReverseLookupConfig: &dnsv1.ManagedZoneReverseLookupConfig{}, PrivateVisibilityConfig: vis}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, rev) })
	if got := probe(url.Values{"addr": {"10.74.0.9"}}); !strings.Contains(got, "no such host") && !strings.HasPrefix(got, "error") {
		t.Errorf("the PTR of an address no VM holds, in a managed reverse lookup zone: %q", got)
	}
}
