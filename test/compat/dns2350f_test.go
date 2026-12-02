//go:build compat

package compat

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/protobuf/proto"
)

// covers: dns.policies.create, dns.managedZones.create, dns.resourceRecordSets.create, compute.addresses.list
//
// TestCloudDNSRound5FromVMs2350 (#2350, round 5), the official dns/v1 and
// compute/apiv1 REST clients, from VMs (dnsd -dig against the guest's own
// resolver, or an entry point):
//   - DNS64 (dns/docs/configure-dns64): on a network whose server policy
//     has dns64Config.scope.allQueries, an IPv6-only VM gets an AAAA of
//     64:ff9b::/96 for a name with only an A record, the AAAA itself for a
//     name that has one; a dual-stack VM of the network gets no
//     synthesized answer ("DNS64 server policies don't apply to
//     dual-stack" VMs);
//   - inbound forwarding (dns/docs/policies): a VM with no external IP,
//     on a subnet with Private Google Access, asks its network's
//     DNS_RESOLVER entry point, over UDP and TCP, with no firewall rule,
//     and gets the network's private zone's answer.
func TestCloudDNSRound5FromVMs2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := dnsSuffix()
	dnsd := buildDNSD(ctx, t)
	opts := computeOpts(t, h)
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, err := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	addrs, err := computeapi.NewAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	later := func(f func(c context.Context) (*computeapi.Operation, error)) {
		t.Cleanup(func() {
			if op, err := f(context.Background()); err == nil {
				_ = op.Wait(context.Background())
			}
		})
	}
	// DNS64's network: an IPv6-only and a dual-stack subnet.
	v6 := "ct-r5v6-" + sfx
	v6Rel := "projects/" + p + "/global/networks/" + v6
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(v6), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(true)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: v6})
	})
	only6, dual := v6+"-only6", v6+"-dual"
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(only6), Network: proto.String(v6Rel), StackType: proto.String("IPV6_ONLY"), Ipv6AccessType: proto.String("INTERNAL")}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: only6})
	})
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(dual), Network: proto.String(v6Rel), IpCidrRange: proto.String("10.97.0.0/24"),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("INTERNAL")}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: dual})
	})
	// Inbound forwarding's network: one subnet with Private Google Access.
	in := "ct-r5in-" + sfx
	inRel := "projects/" + p + "/global/networks/" + in
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(in), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: in})
	})
	inSub := in + "-sub"
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(inSub), Network: proto.String(inRel), IpCidrRange: proto.String("10.81.0.0/24"), PrivateIpGoogleAccess: proto.Bool(true)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: inSub})
	})

	// The zones, the policies, then the VMs, which boot meanwhile.
	pd := "r5" + sfx + ".internal."
	for _, z := range []struct{ name, net string }{{"ct-r5z6-" + sfx, v6Rel}, {"ct-r5zi-" + sfx, inRel}} {
		if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: z.name, DnsName: pd, Description: "", Visibility: "private",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: z.net}}}}).Do(); err != nil {
			t.Fatal(err)
		}
		name := z.name
		t.Cleanup(func() { dnsDeleteZone(svc, p, name) })
		if _, err := svc.Changes.Create(p, name, &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{
			{Name: "v4only." + pd, Type: "A", Ttl: 5, Rrdatas: []string{"10.20.30.40"}},
			{Name: "both." + pd, Type: "A", Ttl: 5, Rrdatas: []string{"10.20.30.41"}},
			{Name: "both." + pd, Type: "AAAA", Ttl: 5, Rrdatas: []string{"fd20::41"}},
		}}).Do(); err != nil {
			t.Fatal(err)
		}
	}
	for _, pol := range []*dnsv1.Policy{
		{Name: "ct-r5p6-" + sfx, Description: "", Dns64Config: &dnsv1.PolicyDns64Config{Scope: &dnsv1.PolicyDns64ConfigScope{AllQueries: true}},
			Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: v6Rel}}},
		{Name: "ct-r5pi-" + sfx, Description: "", EnableInboundForwarding: true, Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: inRel}}},
	} {
		if _, err := svc.Policies.Create(p, pol).Do(); err != nil {
			t.Fatal(err)
		}
		name := pol.Name
		t.Cleanup(func() {
			_, _ = svc.Policies.Patch(p, name, &dnsv1.Policy{Networks: []*dnsv1.PolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
			_ = svc.Policies.Delete(p, name).Do()
		})
	}
	vms := newVPCVMs(ctx, t, h, zone)
	a, c, b := "ct-r5a-"+sfx, "ct-r5c-"+sfx, "ct-r5b-"+sfx
	vms.make(map[string]*computepb.NetworkInterface{
		a: {Subnetwork: proto.String("regions/" + region + "/subnetworks/" + only6), StackType: proto.String("IPV6_ONLY")},
		c: {Subnetwork: proto.String("regions/" + region + "/subnetworks/" + dual), StackType: proto.String("IPV4_IPV6")},
		b: {Subnetwork: proto.String("regions/" + region + "/subnetworks/" + inSub)},
	})
	for _, vm := range []string{a, c, b} {
		vms.push(vm, dnsd, "/tmp/dnsd", "true")
	}
	dig := func(vm, args string) string { return strings.TrimSpace(vms.run(vm, "/tmp/dnsd -dig "+args)) }
	eventually := func(what, vm, args, want string) string {
		t.Helper()
		var got string
		if !dnsEventually(90*time.Second, func() bool { got = dig(vm, args); return strings.Contains(got, want) }) {
			t.Fatalf("%s: dnsd -dig %s on %s = %q; want %s", what, args, vm, got, want)
		}
		return got
	}

	// DNS64.
	eventually("DNS64 from the IPv6-only VM", a, "v4only."+pd+" -type AAAA", "64:ff9b::a14:1e28")
	if got := eventually("an AAAA record from the IPv6-only VM", a, "both."+pd+" -type AAAA", "fd20::41"); strings.Contains(got, "64:ff9b::") {
		t.Errorf("a name with an AAAA record was synthesized too: %q", got)
	}
	eventually("the A record from the IPv6-only VM", a, "v4only."+pd+" -type A", "10.20.30.40")
	eventually("the zone from the dual-stack VM", c, "v4only."+pd+" -type A", "10.20.30.40")
	if got := dig(c, "v4only."+pd+" -type AAAA"); strings.Contains(got, "64:ff9b::") {
		t.Errorf("DNS64 answered the dual-stack VM: %q", got)
	}

	// Inbound forwarding's entry point, from a VM of its network.
	var entry string
	if !dnsEventually(60*time.Second, func() bool {
		it := addrs.List(ctx, &computepb.ListAddressesRequest{Project: p, Region: region})
		for {
			ad, err := it.Next()
			if err != nil {
				return false
			}
			if ad.GetPurpose() == "DNS_RESOLVER" && strings.HasSuffix(ad.GetSubnetwork(), "/subnetworks/"+inSub) {
				entry = ad.GetAddress()
				return true
			}
		}
	}) {
		t.Fatal("no DNS_RESOLVER address in the inbound policy's subnet")
	}
	if !strings.HasPrefix(entry, "10.81.0.") {
		t.Fatalf("the entry point %s is not in its subnet 10.81.0.0/24", entry)
	}
	eventually("the entry point over UDP", b, "v4only."+pd+" -server "+entry, "10.20.30.40")
	eventually("the entry point over TCP", b, "both."+pd+" -type AAAA -tcp -server "+entry, "fd20::41")
}

// covers: dns.managedZones.create, dns.responsePolicies.create, dns.responsePolicyRules.create, dns.resourceRecordSets.create
//
// TestGcloudDNSRound5 (#2350, round 5): gcloud dns managed-zones create
// of a private zone bound to another project's network (cross-project
// binding, as a Shared VPC service project's zone on its host's network)
// and of a peering zone whose --target-project is that project; dns
// response-policies create on the other project's network and rules
// create; then gcloud asset list finds the record set, response policy
// and rule under Google's asset types and names.
func TestGcloudDNSRound5(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	svc := dnsClient(t, h)
	ctx := h.Context()
	// Both projects are Resource Manager's, which asset list reads.
	p := iamProject(t, h, "gcdnss-")
	host := iamProject(t, h, "gcdnsh-")
	gc, run, _ := dnsGcloudIn(t, h, p)
	sfx := dnsSuffix()
	hnet := dnsNetworkIn(ctx, t, h, host, "gc-r5host-"+sfx)
	own := dnsNetworkIn(ctx, t, h, p, "gc-r5own-"+sfx)
	zone, peer, rp := "gc-r5x-"+sfx, "gc-r5peer-"+sfx, "gc-r5rp-"+sfx
	domain := "gcr5" + sfx + ".internal."
	t.Cleanup(func() {
		_, _ = run("dns", "response-policies", "rules", "delete", "blocked", "--response-policy", rp)
		_, _ = run("dns", "response-policies", "update", rp, "--networks", "")
		_, _ = run("dns", "response-policies", "delete", rp)
		dnsDeleteZone(svc, p, zone)
		dnsDeleteZone(svc, p, peer)
	})
	gc("dns", "managed-zones", "create", zone, "--dns-name", domain, "--description", "", "--visibility", "private", "--networks", hnet)
	if z, err := svc.ManagedZones.Get(p, zone).Do(); err != nil || len(z.PrivateVisibilityConfig.Networks) != 1 ||
		!strings.HasSuffix(z.PrivateVisibilityConfig.Networks[0].NetworkUrl, "/projects/"+host+"/global/networks/gc-r5host-"+sfx) {
		t.Fatalf("the zone on the other project's network: %+v %v", z, err)
	}
	gc("dns", "managed-zones", "create", peer, "--dns-name", "peer"+sfx+".internal.", "--description", "", "--visibility", "private",
		"--networks", own[strings.LastIndex(own, "/")+1:], "--target-network", "gc-r5host-"+sfx, "--target-project", host)
	if z, err := svc.ManagedZones.Get(p, peer).Do(); err != nil || z.PeeringConfig == nil ||
		!strings.HasSuffix(z.PeeringConfig.TargetNetwork.NetworkUrl, "/projects/"+host+"/global/networks/gc-r5host-"+sfx) {
		t.Fatalf("the peering zone of the other project's network: %+v %v", z, err)
	}
	gc("dns", "record-sets", "create", "www."+domain, "--zone", zone, "--type", "A", "--ttl", "60", "--rrdatas", "10.0.0.7")
	gc("dns", "response-policies", "create", rp, "--description", "rp", "--networks", hnet)
	gc("dns", "response-policies", "rules", "create", "blocked", "--response-policy", rp, "--dns-name", "blocked"+sfx+".example.com.",
		"--local-data", "name=blocked"+sfx+".example.com.,type=A,ttl=60,rrdatas=192.0.2.66")

	z, err := svc.ManagedZones.Get(p, zone).Do()
	if err != nil {
		t.Fatal(err)
	}
	num := assetProjectNumber(t, h, rmEndpoint, p)
	g := "//dns.googleapis.com/projects/" + num + "/locations/global/"
	want := []string{g + "managedZones/" + strconv.FormatUint(z.Id, 10) + "/rrsets/www." + domain + "/A", g + "responsePolicies/" + rp,
		g + "responsePolicies/" + rp + "/rules/blocked"}
	out := gc("asset", "list", "--asset-types=dns.googleapis.com/ResourceRecordSet,dns.googleapis.com/ResponsePolicy,dns.googleapis.com/ResponsePolicyRule",
		"--content-type=resource", "--format=value(name,assetType)")
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("gcloud asset list has no %s:\n%s", w, out)
		}
	}
}

// TestTerraformDNSCrossProject2350 (#2350, round 5): google_dns_managed_zone
// bound to another project's google_compute_network, a peering zone of
// it, and google_dns_policy and google_dns_response_policy on it; read
// back through the official client, plan clean, destroy.
func TestTerraformDNSCrossProject2350(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute)
	h.Endpoint(EnvResourceManager)
	svc := dnsClient(t, h)
	host := iamProject(t, h, "tfdnsh-")
	m := newTFModule(t)
	sfx := dnsSuffix()
	m.write(fmt.Sprintf(`
resource "google_compute_network" "host" {
  project                 = %[2]q
  name                    = "tf-r5host-%[3]s"
  auto_create_subnetworks = false
}

resource "google_compute_network" "own" {
  project                 = %[1]q
  name                    = "tf-r5own-%[3]s"
  auto_create_subnetworks = false
}

resource "google_dns_managed_zone" "shared" {
  project     = %[1]q
  name        = "tf-r5x-%[3]s"
  dns_name    = "tfr5%[3]s.internal."
  description = "on the host's network"
  visibility  = "private"
  private_visibility_config {
    networks {
      network_url = google_compute_network.host.id
    }
    networks {
      network_url = google_compute_network.own.id
    }
  }
}

resource "google_dns_managed_zone" "peer" {
  project     = %[1]q
  name        = "tf-r5peer-%[3]s"
  dns_name    = "tfr5peer%[3]s.internal."
  description = "peering"
  visibility  = "private"
  private_visibility_config {
    networks {
      network_url = google_compute_network.own.id
    }
  }
  peering_config {
    target_network {
      network_url = google_compute_network.host.id
    }
  }
}

resource "google_dns_policy" "p" {
  project        = %[1]q
  name           = "tf-r5pol-%[3]s"
  enable_logging = true
  networks {
    network_url = google_compute_network.host.id
  }
}

resource "google_dns_response_policy" "rp" {
  project              = %[1]q
  response_policy_name = "tf-r5rp-%[3]s"
  networks {
    network_url = google_compute_network.host.id
  }
}
`, m.project, host, sfx))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	z, err := svc.ManagedZones.Get(m.project, "tf-r5x-"+sfx).Do()
	if err != nil || len(z.PrivateVisibilityConfig.Networks) != 2 {
		t.Fatalf("the zone Terraform made: %+v %v", z, err)
	}
	hostURL := "/projects/" + host + "/global/networks/tf-r5host-" + sfx
	if !strings.HasSuffix(z.PrivateVisibilityConfig.Networks[0].NetworkUrl, hostURL) && !strings.HasSuffix(z.PrivateVisibilityConfig.Networks[1].NetworkUrl, hostURL) {
		t.Errorf("the zone's networks: %+v", z.PrivateVisibilityConfig.Networks)
	}
	if pz, err := svc.ManagedZones.Get(m.project, "tf-r5peer-"+sfx).Do(); err != nil || pz.PeeringConfig == nil ||
		!strings.HasSuffix(pz.PeeringConfig.TargetNetwork.NetworkUrl, hostURL) {
		t.Fatalf("the peering zone Terraform made: %+v %v", pz, err)
	}
	if pol, err := svc.Policies.Get(m.project, "tf-r5pol-"+sfx).Do(); err != nil || len(pol.Networks) != 1 || !strings.HasSuffix(pol.Networks[0].NetworkUrl, hostURL) {
		t.Fatalf("the server policy Terraform made: %+v %v", pol, err)
	}
	if rp, err := svc.ResponsePolicies.Get(m.project, "tf-r5rp-"+sfx).Do(); err != nil || len(rp.Networks) != 1 || !strings.HasSuffix(rp.Networks[0].NetworkUrl, hostURL) {
		t.Fatalf("the response policy Terraform made: %+v %v", rp, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := svc.ManagedZones.Get(m.project, "tf-r5x-"+sfx).Do(); dnsCode(err) != 404 {
		t.Errorf("after destroy: %v", err)
	}
}
