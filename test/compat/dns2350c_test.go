//go:build compat

package compat

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	logadmin "cloud.google.com/go/logging/logadmin"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	mdns "github.com/miekg/dns"
	"golang.org/x/crypto/ssh"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// push copies local to path on vm over SSH, then runs then.
func (v *vpcVMs) push(vm, local, path, then string) {
	t := v.t
	t.Helper()
	b, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	sshAddr := vmSSHAddress(t, v.addr, v.p, v.zone, vm)
	deadline := time.Now().Add(3 * time.Minute)
	for {
		c, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(v.signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
		var out []byte
		if err == nil {
			var s *ssh.Session
			if s, err = c.NewSession(); err == nil {
				s.Stdin = strings.NewReader(string(b))
				out, err = s.CombinedOutput("cat > " + path + " && chmod +x " + path + " && " + then)
			}
			c.Close()
			if err == nil {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("push to %s: %v: %s", vm, err, out)
		}
		time.Sleep(2 * time.Second)
	}
}

// covers: dns.policies.create, dns.policies.patch, dns.responsePolicies.create, dns.responsePolicyRules.create, dns.managedZones.create
//
// TestCloudDNSRound2FromVMs2350 (#2350, round 2), the official dns/v1,
// compute/apiv1 and logadmin clients, as dns/docs/zones/zones-overview,
// dns/docs/policies and dns/docs/zones/manage-response-policies describe
// a VPC network's name resolution: from a VM on the default network,
//   - a public zone's record resolves (getent, the guest's own resolver);
//   - a forwarding zone's names are answered by its target, a DNS server
//     on another VM of the network, once a firewall rule lets
//     35.199.192.0/19 in on port 53, and not before;
//   - a peering zone's names resolve as the target network resolves them
//     (a private zone bound to it alone);
//   - a response policy's wildcard rule answers with its local data, and a
//     passthru rule of a more specific name lets the zone answer;
//   - a server policy's inbound forwarding gives the subnet a DNS_RESOLVER
//     address, and the listener the console shows for the network
//     answers the network's private names from the host;
//   - with logging on, the VM's query is in dns.googleapis.com/dns_queries;
//   - its alternative name server then answers every name.
func TestCloudDNSRound2FromVMs2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	consoleAddr := h.Endpoint(EnvConsole)
	logAddr := h.Endpoint(EnvLogging)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := dnsSuffix()
	dnsd := buildDNSD(ctx, t)
	other := dnsNetwork(ctx, t, h, "ct-dnspeer-"+sfx)
	def := "projects/" + p + "/global/networks/default"

	vms := newVPCVMs(ctx, t, h, zone)
	srv, cli := "ct-dnssrv-"+sfx, "ct-dnscli-"+sfx
	ips := vms.make(map[string]*computepb.NetworkInterface{srv: {Network: proto.String("global/networks/default")},
		cli: {Network: proto.String("global/networks/default")}})
	vms.push(srv, dnsd, "/tmp/dnsd", "sudo systemd-run --unit=dnsd /tmp/dnsd -ip 10.99.0.1")

	resolve := func(name string) string {
		return strings.TrimSpace(vms.run(cli, "getent ahostsv4 "+strings.TrimSuffix(name, ".")+" | awk 'NR==1{print $1}'"))
	}
	expect := func(what, name, want string) {
		t.Helper()
		if !dnsEventually(90*time.Second, func() bool { return resolve(name) == want }) {
			t.Fatalf("%s: %s resolves to %q on the VM; want %s", what, name, resolve(name), want)
		}
	}

	// A public zone, from inside the VM.
	pubDomain := "pub" + sfx + ".example.com."
	pub := "ct-r2pub-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: pub, DnsName: pubDomain, Description: ""}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, pub) })
	for name, ip := range map[string]string{"www." + pubDomain: "192.0.2.10", "api." + pubDomain: "192.0.2.11"} {
		if _, err := svc.ResourceRecordSets.Create(p, pub, &dnsv1.ResourceRecordSet{Name: name, Type: "A", Ttl: 5, Rrdatas: []string{ip}}).Do(); err != nil {
			t.Fatal(err)
		}
	}
	expect("a public zone", "www."+pubDomain, "192.0.2.10")

	// A forwarding zone to the DNS server VM, standard routing (RFC 1918).
	fwdDomain := "onprem" + sfx + ".example."
	fwd := "ct-r2fwd-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: fwd, DnsName: fwdDomain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: def}}},
		ForwardingConfig:        &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: ips[srv]}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, fwd) })
	if got := resolve("host." + fwdDomain); got == "10.99.0.1" {
		t.Fatalf("the forwarding zone answered before the firewall let 35.199.192.0/19 in")
	}
	fws, err := computeapi.NewFirewallsRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	fw := "ct-dnsfw-" + sfx
	op, err := fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{Name: proto.String(fw),
		Network: proto.String("global/networks/default"), SourceRanges: []string{"35.199.192.0/19"},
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
	expect("a forwarding zone", "host."+fwdDomain, "10.99.0.1")

	// A peering zone: the other network's private zone.
	peerDomain := "prod" + sfx + ".internal."
	dnsPrivateZone(t, svc, p, "ct-r2tgt-"+sfx, peerDomain, "10.71.0.5", []string{other}, nil)
	peer := "ct-r2peer-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: peer, DnsName: peerDomain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: def}}},
		PeeringConfig:           &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: other}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, peer) })
	expect("a peering zone", "db."+peerDomain, "10.71.0.5")

	// A response policy: a wildcard rule's local data, a passthru rule.
	rp := "ct-r2rp-" + sfx
	if _, err := svc.ResponsePolicies.Create(p, &dnsv1.ResponsePolicy{ResponsePolicyName: rp, Description: "",
		Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: def}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, r := range []string{"wild", "pass"} {
			_ = svc.ResponsePolicyRules.Delete(p, rp, r).Do()
		}
		_, _ = svc.ResponsePolicies.Patch(p, rp, &dnsv1.ResponsePolicy{Networks: []*dnsv1.ResponsePolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
		_ = svc.ResponsePolicies.Delete(p, rp).Do()
	})
	for _, r := range []*dnsv1.ResponsePolicyRule{
		{RuleName: "wild", DnsName: "*." + pubDomain, LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{
			{Name: "*." + pubDomain, Type: "A", Ttl: 5, Rrdatas: []string{"192.0.2.77"}}}}},
		{RuleName: "pass", DnsName: "www." + pubDomain, Behavior: "bypassResponsePolicy"},
	} {
		if _, err := svc.ResponsePolicyRules.Create(p, rp, r).Do(); err != nil {
			t.Fatal(err)
		}
	}
	expect("a response policy's local data", "api."+pubDomain, "192.0.2.77")
	if got := resolve("www." + pubDomain); got != "192.0.2.10" {
		t.Errorf("a passthru rule: www resolves to %q; want the zone's 192.0.2.10", got)
	}

	// A server policy: inbound forwarding and logging.
	pol := "ct-r2pol-" + sfx
	if _, err := svc.Policies.Create(p, &dnsv1.Policy{Name: pol, Description: "", EnableInboundForwarding: true, EnableLogging: true,
		Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: def}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = svc.Policies.Patch(p, pol, &dnsv1.Policy{Networks: []*dnsv1.PolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
		_ = svc.Policies.Delete(p, pol).Do()
	})
	addrs, err := computeapi.NewAddressesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	var entry string
	if !dnsEventually(60*time.Second, func() bool {
		it := addrs.List(ctx, &computepb.ListAddressesRequest{Project: p, Region: region})
		for {
			a, err := it.Next()
			if err != nil {
				return false
			}
			if a.GetPurpose() == "DNS_RESOLVER" && strings.HasSuffix(a.GetSubnetwork(), "/subnetworks/default") {
				entry = a.GetAddress()
				return true
			}
		}
	}) {
		t.Fatal("no DNS_RESOLVER address in the default subnet of " + region)
	}
	var local string
	if !dnsEventually(60*time.Second, func() bool {
		var d struct {
			Sections []struct {
				ID      string `json:"id"`
				Listing struct {
					Items []struct {
						Name   string            `json:"name"`
						Fields map[string]string `json:"fields"`
					} `json:"items"`
				} `json:"listing"`
			} `json:"sections"`
		}
		consoleJSON(t, consoleAddr, http.MethodGet, "/api/detail/netservices-dns-policies?"+url.Values{"project": {p}, "name": {pol}}.Encode(), "", &d)
		for _, s := range d.Sections {
			for _, it := range s.Listing.Items {
				if s.ID == "inuseby" && it.Name == "default" && strings.Contains(it.Fields["Inbound query forwarding IP"], entry) && it.Fields["Local address"] != "—" {
					local = it.Fields["Local address"]
				}
			}
		}
		return local != ""
	}) {
		t.Fatal("the console shows no inbound listener for the default network")
	}
	if _, _, err := net.SplitHostPort(local); err != nil {
		t.Fatalf("the listener %q: %v", local, err)
	}
	m := new(mdns.Msg)
	m.SetQuestion("db."+peerDomain, mdns.TypeA)
	r, _, err := new(mdns.Client).Exchange(m, local)
	if err != nil || len(r.Answer) != 1 || r.Answer[0].(*mdns.A).A.String() != "10.71.0.5" {
		t.Fatalf("an inbound query for the network's peering zone: %v %v", r, err)
	}

	// The VM's query, logged.
	logged := "api." + pubDomain
	resolve(logged)
	ac, err := logadmin.NewClient(ctx, "projects/"+p, option.WithEndpoint(logAddr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	filter := `logName="projects/` + p + `/logs/dns.googleapis.com%2Fdns_queries" AND resource.type="dns_query" AND jsonPayload.queryName="` + logged + `"`
	if !dnsEventually(2*time.Minute, func() bool {
		e, err := ac.Entries(ctx, logadmin.Filter(filter), logadmin.NewestFirst()).Next()
		if err == iterator.Done || err != nil {
			resolve(logged)
			return false
		}
		pl, _ := e.Payload.(*structpb.Struct)
		mp := pl.AsMap()
		if mp["vmInstanceName"] != cli || mp["queryType"] != "A" || !strings.HasSuffix(fmtAny(mp["sourceNetwork"]), "default") {
			t.Fatalf("the dns_queries entry: %v %v", e.Resource, mp)
		}
		return true
	}) {
		t.Fatalf("no dns_queries entry for %s", filter)
	}

	// Alternative name servers take every query.
	if _, err := svc.Policies.Patch(p, pol, &dnsv1.Policy{AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{
		TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{{Ipv4Address: ips[srv]}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	expect("an alternative name server", "anything"+sfx+".example.org.", "10.99.0.1")
	expect("an alternative name server, before the private zones", "db."+peerDomain, "10.99.0.1")
}

func fmtAny(v any) string {
	s, _ := v.(string)
	return s
}

// covers: google.cloud.run.v2.Services/CreateService
//
// TestCloudRunResolvesPrivateZones2350 (#2350, round 2): a Cloud Run
// service with Direct VPC egress on the default network reaches a VM by a
// private zone's name bound to that network (the probe fetches
// http://NAME/); a service without VPC egress does not resolve it, as on
// Google, where only a service's VPC egress is resolved in the network
// (dns/docs/zones/zones-overview, run/docs/configuring/vpc-direct-vpc).
func TestCloudRunResolvesPrivateZones2350(t *testing.T) {
	h := New(t)
	rc := runClient(t, h)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	loadVPCProbe(ctx, t)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	parent := "projects/" + p + "/locations/" + region
	sfx := dnsSuffix()

	vms := newVPCVMs(ctx, t, h, zone)
	web := "ct-dnsrunweb-" + sfx
	ip := vms.make(map[string]*computepb.NetworkInterface{web: {Network: proto.String("global/networks/default")}})[web]
	vms.eventually("the VM serves", web, "curl -s -m 5 http://127.0.0.1/", "VM-"+web)
	domain := "run" + sfx + ".internal."
	dnsPrivateZone(t, svc, p, "ct-runzone-"+sfx, domain, ip, []string{"projects/" + p + "/global/networks/default"}, nil)

	base := ingress(t)
	deploy := func(id string, v *runpb.VpcAccess) string {
		t.Helper()
		name := parent + "/services/" + id
		op, err := rc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: id, Service: &runpb.Service{
			Template: &runpb.RevisionTemplate{VpcAccess: v, Scaling: &runpb.RevisionScaling{MinInstanceCount: 1},
				Containers: []*runpb.Container{{Image: vpcProbeImage}}}}})
		if err != nil {
			t.Fatalf("CreateService(%s): %v", id, err)
		}
		t.Cleanup(func() { _, _ = rc.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: name}) })
		s, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", id, err)
		}
		return hostOf(t, s.GetUri())
	}
	probe := func(host string) (int, string) {
		return httpGet(t, base, host, "/?"+url.Values{"target": {"db." + strings.TrimSuffix(domain, ".") + ":80"}}.Encode())
	}
	direct := deploy("ct-dnsrun-"+sfx, &runpb.VpcAccess{Egress: runpb.VpcAccess_PRIVATE_RANGES_ONLY,
		NetworkInterfaces: []*runpb.VpcAccess_NetworkInterface{{Network: "default", Subnetwork: "default"}}})
	if !dnsEventually(3*time.Minute, func() bool {
		code, body := probe(direct)
		return code == http.StatusOK && strings.Contains(body, "VM-"+web)
	}) {
		code, body := probe(direct)
		t.Fatalf("the service with Direct VPC egress: %d %s", code, body)
	}
	if code, body := probe(deploy("ct-dnsrunnone-"+sfx, nil)); code == http.StatusOK && strings.Contains(body, "VM-") {
		t.Errorf("a service without VPC egress resolves and reaches the private name: %s", body)
	}
}
