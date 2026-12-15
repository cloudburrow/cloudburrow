package dns

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
)

// Round 2 of Cloud DNS (#2350): forwarding and peering zones, server
// policies, response policies, public zones from inside, logging and
// inbound forwarding.

func netURL(n string) string { return "projects/p1/global/networks/" + n }

func TestPoliciesThroughTheClient(t *testing.T) {
	_, svc := newTestServer(t, "")
	p, err := svc.Policies.Create(project, &dnsv1.Policy{Name: "pol", Description: "d", EnableInboundForwarding: true, EnableLogging: true,
		Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: netURL("net-a")}},
		AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{
			{Ipv4Address: "10.0.0.2"}, {Ipv4Address: "8.8.8.8", ForwardingPath: "private"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if p.Id == 0 || p.Kind != "dns#policy" || p.Networks[0].NetworkUrl != computeURL+netURL("net-a") || p.Networks[0].Kind != "dns#policyNetwork" {
		t.Fatalf("created: %+v", p)
	}
	for _, c := range []struct {
		name string
		p    *dnsv1.Policy
		code int
		why  string
	}{
		{"duplicate", &dnsv1.Policy{Name: "pol"}, 409, "alreadyExists"},
		{"no name", &dnsv1.Policy{}, 400, "required"},
		{"network bound to another policy", &dnsv1.Policy{Name: "p2", Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: netURL("net-a")}}}, 400, "invalid"},
		{"unknown network", &dnsv1.Policy{Name: "p3", Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: netURL("nope")}}}, 400, "invalid"},
		{"prohibited target", &dnsv1.Policy{Name: "p4", AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{
			TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{{Ipv4Address: "169.254.169.254"}}}}, 400, "invalid"},
		{"two addresses", &dnsv1.Policy{Name: "p5", AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{
			TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{{Ipv4Address: "10.0.0.1", Ipv6Address: "fd00::1"}}}}, 400, "invalid"},
		{"bad path", &dnsv1.Policy{Name: "p6", AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{
			TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{{Ipv4Address: "10.0.0.1", ForwardingPath: "PUBLIC"}}}}, 400, "invalid"},
		{"DNS64 with inbound", &dnsv1.Policy{Name: "p7", EnableInboundForwarding: true, Dns64Config: &dnsv1.PolicyDns64Config{Scope: &dnsv1.PolicyDns64ConfigScope{AllQueries: true}}}, 400, "invalid"},
		{"DNS64", &dnsv1.Policy{Name: "p8", Dns64Config: &dnsv1.PolicyDns64Config{Scope: &dnsv1.PolicyDns64ConfigScope{AllQueries: true}}}, 0, ""},
	} {
		_, err := svc.Policies.Create(project, c.p).Do()
		if code, why := apiErr(err); code != c.code || why != c.why {
			t.Errorf("%s: %d %s (%v), want %d %s", c.name, code, why, err, c.code, c.why)
		}
	}
	if err := svc.Policies.Delete(project, "pol").Do(); err == nil {
		t.Error("a policy bound to a network was deleted")
	} else if code, why := apiErr(err); code != 400 || why != "containerNotEmpty" {
		t.Errorf("delete bound: %d %s", code, why)
	}
	// Patch: the networks replaced, logging off; the rest kept.
	pr, err := svc.Policies.Patch(project, "pol", &dnsv1.Policy{Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: netURL("net-b")}},
		EnableLogging: false, ForceSendFields: []string{"EnableLogging"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if pr.Policy.EnableLogging || !pr.Policy.EnableInboundForwarding || len(pr.Policy.AlternativeNameServerConfig.TargetNameServers) != 2 ||
		!strings.HasSuffix(pr.Policy.Networks[0].NetworkUrl, "/net-b") {
		t.Fatalf("patched: %+v", pr.Policy)
	}
	if got := svcInbound(t, svc); got != "net-b" {
		t.Errorf("inbound networks: %s", got)
	}
	// Update replaces everything.
	ur, err := svc.Policies.Update(project, "pol", &dnsv1.Policy{Name: "pol", Description: "x"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if len(ur.Policy.Networks) != 0 || ur.Policy.EnableInboundForwarding || ur.Policy.AlternativeNameServerConfig != nil {
		t.Fatalf("updated: %+v", ur.Policy)
	}
	l, err := svc.Policies.List(project).Do()
	// pol and the DNS64 policy p8.
	if err != nil || len(l.Policies) != 2 || l.Kind != "dns#policiesListResponse" {
		t.Fatalf("list: %+v %v", l, err)
	}
	if err := svc.Policies.Delete(project, "pol").Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Policies.Get(project, "pol").Do(); err == nil {
		t.Fatal("deleted policy still there")
	}
}

func svcInbound(t *testing.T, svc *dnsv1.Service) string {
	l, err := svc.Policies.List(project).Do()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range l.Policies {
		if p.EnableInboundForwarding {
			for _, n := range p.Networks {
				out = append(out, n.NetworkUrl[strings.LastIndex(n.NetworkUrl, "/")+1:])
			}
		}
	}
	return strings.Join(out, ",")
}

func TestResponsePoliciesThroughTheClient(t *testing.T) {
	_, svc := newTestServer(t, "")
	rp, err := svc.ResponsePolicies.Create(project, &dnsv1.ResponsePolicy{ResponsePolicyName: "rp", Description: "d",
		Networks:    []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: netURL("net-a")}},
		GkeClusters: []*dnsv1.ResponsePolicyGKECluster{{GkeClusterName: "projects/p1/locations/us-central1/clusters/c1"}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if rp.Id == 0 || rp.Kind != "dns#responsePolicy" || rp.Networks[0].Kind != "dns#responsePolicyNetwork" {
		t.Fatalf("created: %+v", rp)
	}
	if _, err := svc.ResponsePolicies.Create(project, &dnsv1.ResponsePolicy{ResponsePolicyName: "rp2",
		Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: netURL("net-a")}}}).Do(); err == nil {
		t.Error("a second response policy on one network")
	}
	rule := func(r *dnsv1.ResponsePolicyRule) error {
		_, err := svc.ResponsePolicyRules.Create(project, "rp", r).Do()
		return err
	}
	local := func(name, typ string, data ...string) *dnsv1.ResponsePolicyRuleLocalData {
		return &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: name, Type: typ, Ttl: 300, Rrdatas: data}}}
	}
	if err := rule(&dnsv1.ResponsePolicyRule{RuleName: "wild", DnsName: "*.googleapis.com.", LocalData: local("*.googleapis.com.", "A", "199.36.153.4")}); err != nil {
		t.Fatal(err)
	}
	if err := rule(&dnsv1.ResponsePolicyRule{RuleName: "www", DnsName: "www.googleapis.com.", Behavior: "bypassResponsePolicy"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		r    *dnsv1.ResponsePolicyRule
		code int
	}{
		{"same name", &dnsv1.ResponsePolicyRule{RuleName: "wild", DnsName: "x.com.", Behavior: "bypassResponsePolicy"}, 409},
		{"same DNS name", &dnsv1.ResponsePolicyRule{RuleName: "dup", DnsName: "*.googleapis.com.", Behavior: "bypassResponsePolicy"}, 409},
		{"neither", &dnsv1.ResponsePolicyRule{RuleName: "n", DnsName: "n.com."}, 400},
		{"both", &dnsv1.ResponsePolicyRule{RuleName: "b", DnsName: "b.com.", Behavior: "bypassResponsePolicy", LocalData: local("b.com.", "A", "10.0.0.1")}, 400},
		{"SOA", &dnsv1.ResponsePolicyRule{RuleName: "s", DnsName: "s.com.", LocalData: local("s.com.", "SOA", "a. b. 1 2 3 4 5")}, 400},
		{"NS", &dnsv1.ResponsePolicyRule{RuleName: "ns", DnsName: "ns.com.", LocalData: local("ns.com.", "NS", "a.")}, 400},
		{"other name", &dnsv1.ResponsePolicyRule{RuleName: "o", DnsName: "o.com.", LocalData: local("p.com.", "A", "10.0.0.1")}, 400},
		{"bad data", &dnsv1.ResponsePolicyRule{RuleName: "d", DnsName: "d.com.", LocalData: local("d.com.", "A", "nope")}, 400},
		{"relative", &dnsv1.ResponsePolicyRule{RuleName: "r", DnsName: "r.com", Behavior: "bypassResponsePolicy"}, 400},
	} {
		if code, _ := apiErr(rule(c.r)); code != c.code {
			t.Errorf("%s: %d, want %d", c.name, code, c.code)
		}
	}
	got, err := svc.ResponsePolicyRules.Get(project, "rp", "wild").Do()
	if err != nil || got.LocalData.LocalDatas[0].Rrdatas[0] != "199.36.153.4" || got.Kind != "dns#responsePolicyRule" {
		t.Fatalf("get: %+v %v", got, err)
	}
	pr, err := svc.ResponsePolicyRules.Patch(project, "rp", "www", &dnsv1.ResponsePolicyRule{LocalData: local("www.googleapis.com.", "CNAME", "restricted.googleapis.com.")}).Do()
	if err != nil || pr.ResponsePolicyRule.Behavior != "" || pr.ResponsePolicyRule.LocalData == nil {
		t.Fatalf("patch to local data: %+v %v", pr, err)
	}
	l, err := svc.ResponsePolicyRules.List(project, "rp").Do()
	if err != nil || len(l.ResponsePolicyRules) != 2 {
		t.Fatalf("list: %+v %v", l, err)
	}
	if err := svc.ResponsePolicies.Delete(project, "rp").Do(); err == nil {
		t.Fatal("a response policy with rules and networks was deleted")
	}
	for _, r := range []string{"wild", "www"} {
		if err := svc.ResponsePolicyRules.Delete(project, "rp", r).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.ResponsePolicies.Patch(project, "rp", &dnsv1.ResponsePolicy{Networks: nil, GkeClusters: nil,
		ForceSendFields: []string{"Networks", "GkeClusters"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if err := svc.ResponsePolicies.Delete(project, "rp").Do(); err != nil {
		t.Fatalf("delete an empty response policy: %v", err)
	}
}

func TestForwardingAndPeeringZonesThroughTheClient(t *testing.T) {
	_, svc := newTestServer(t, "")
	pvc := &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}
	fwd := mustZone(t, svc, &dnsv1.ManagedZone{Name: "fwd", DnsName: "onprem.example.", Visibility: "private", Description: "", PrivateVisibilityConfig: pvc,
		ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{
			{Ipv4Address: "10.1.0.2"}, {Ipv4Address: "192.168.0.53", ForwardingPath: "private"}}}})
	if fwd.ForwardingConfig.Kind != "dns#managedZoneForwardingConfig" || fwd.ForwardingConfig.TargetNameServers[0].Kind != "dns#managedZoneForwardingConfigNameServerTarget" {
		t.Fatalf("forwarding zone: %+v", fwd.ForwardingConfig)
	}
	peer := mustZone(t, svc, &dnsv1.ManagedZone{Name: "peer", DnsName: "prod.internal.", Visibility: "private", Description: "", PrivateVisibilityConfig: pvc,
		PeeringConfig: &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: "net-b"}}})
	if peer.PeeringConfig.TargetNetwork.NetworkUrl != computeURL+netURL("net-b") {
		t.Fatalf("peering zone: %+v", peer.PeeringConfig.TargetNetwork)
	}
	for _, c := range []struct {
		name string
		mz   *dnsv1.ManagedZone
		code int
	}{
		{"public forwarding", &dnsv1.ManagedZone{Name: "pf", DnsName: "pf.com.", Description: "",
			ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "10.0.0.1"}}}}, 400},
		{"prohibited target", &dnsv1.ManagedZone{Name: "pt", DnsName: "pt.com.", Visibility: "private", Description: "",
			ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "203.0.113.5"}}}}, 400},
		{"two kinds", &dnsv1.ManagedZone{Name: "tk", DnsName: "tk.com.", Visibility: "private", Description: "",
			ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "10.0.0.1"}}},
			PeeringConfig:    &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: "net-b"}}}, 400},
		{"domain and address", &dnsv1.ManagedZone{Name: "da", DnsName: "da.com.", Visibility: "private", Description: "",
			ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{DomainName: "ns.da.com."}, {Ipv4Address: "10.0.0.1"}}}}, 400},
		{"unknown peer network", &dnsv1.ManagedZone{Name: "pn", DnsName: "pn.com.", Visibility: "private", Description: "",
			PeeringConfig: &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: "nope"}}}, 400},
	} {
		_, err := svc.ManagedZones.Create(project, c.mz).Do()
		if code, _ := apiErr(err); code != c.code {
			t.Errorf("%s: %d (%v), want %d", c.name, code, err, c.code)
		}
	}
	// No records of their own.
	if _, err := svc.ResourceRecordSets.Create(project, "fwd", &dnsv1.ResourceRecordSet{Name: "a.onprem.example.", Type: "A", Ttl: 5, Rrdatas: []string{"10.0.0.1"}}).Do(); err == nil {
		t.Error("a record set added to a forwarding zone")
	}
	// The targets change; the kind does not.
	if _, err := svc.ManagedZones.Patch(project, "fwd", &dnsv1.ManagedZone{ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{
		TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "10.1.0.3"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if z, _ := svc.ManagedZones.Get(project, "fwd").Do(); z.ForwardingConfig.TargetNameServers[0].Ipv4Address != "10.1.0.3" {
		t.Fatalf("patched targets: %+v", z.ForwardingConfig.TargetNameServers)
	}
	if _, err := svc.ManagedZones.Patch(project, "peer", &dnsv1.ManagedZone{ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{
		TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "10.1.0.3"}}}}).Do(); err == nil {
		t.Error("a peering zone made a forwarding zone")
	}
	// Logging on a public zone.
	pub := mustZone(t, svc, &dnsv1.ManagedZone{Name: "pub", DnsName: "pub.com.", Description: "",
		CloudLoggingConfig: &dnsv1.ManagedZoneCloudLoggingConfig{EnableLogging: true}})
	if !pub.CloudLoggingConfig.EnableLogging {
		t.Fatal("logging not kept")
	}
}

// fakeTarget is a DNS server standing in for a forwarding target: it
// answers every A question with addr and records what it was asked.
type fakeTarget struct {
	mu   sync.Mutex
	seen []string
	addr string
}

func (f *fakeTarget) exchange(ctx context.Context, m *mdns.Msg, t Target) (*mdns.Msg, error) {
	f.mu.Lock()
	f.seen = append(f.seen, fmt.Sprintf("%s via %s private=%v: %s", t.Addr, t.Network, t.Private, m.Question[0].Name))
	f.mu.Unlock()
	if t.Addr == "10.9.9.9" {
		return nil, fmt.Errorf("unreachable")
	}
	r := new(mdns.Msg)
	r.SetReply(m)
	rr, _ := mdns.NewRR(m.Question[0].Name + " 60 IN A " + f.addr)
	r.Answer = []mdns.RR{rr}
	return r, nil
}

func (f *fakeTarget) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		return ""
	}
	return f.seen[len(f.seen)-1]
}

// resolver2 starts a resolver whose pods 10.244.0.1..4 are VMs on
// net-a..net-d and whose targets are ft.
func resolver2(t *testing.T, s *Server, ft *fakeTarget, refuseUnanswered bool, logs func(QueryLog)) *Resolver {
	t.Helper()
	nets := map[string]string{"10.244.0.1": "net-a", "10.244.0.2": "net-b", "10.244.0.3": "net-c", "10.244.0.4": "net-d"}
	r := s.NewResolver(ResolverOptions{Addr: "127.0.0.1:0", Upstream: []string{nxdomainUpstream(t)}, RefuseUnanswered: refuseUnanswered,
		Exchange: ft.exchange, Log: logs,
		Pod: func(ip net.IP) (PodInfo, bool) {
			if n, ok := nets[ip.String()]; ok {
				return PodInfo{Network: netURL(n), Instance: "vm-" + n, Zone: "us-central1-a", Project: "p1", ID: "42"}, true
			}
			return PodInfo{}, false
		},
		Cluster: func(kind string) (string, string, bool) {
			if kind == "kind-c1" {
				return "projects/p1/locations/us-central1/clusters/c1", netURL("net-b"), true
			}
			return "", "", false
		}})
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	return r
}

// nxdomainUpstream is an upstream answering NXDOMAIN to all, over UDP and
// TCP.
func nxdomainUpstream(t *testing.T) string {
	h := mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		m := new(mdns.Msg)
		m.SetRcode(r, mdns.RcodeNameError)
		_ = w.WriteMsg(m)
	})
	pc, ln, err := listenUDPAndTCP("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a, b := &mdns.Server{Listener: ln, Handler: h}, &mdns.Server{PacketConn: pc, Handler: h}
	go func() { _ = a.ActivateAndServe() }()
	go func() { _ = b.ActivateAndServe() }()
	t.Cleanup(func() { _ = a.Shutdown(); _ = b.Shutdown() })
	return ln.Addr().String()
}

func vm(n int) mdns.EDNS0 {
	return &mdns.EDNS0_SUBNET{Code: mdns.EDNS0SUBNET, Family: 1, SourceNetmask: 32, Address: net.IPv4(10, 244, 0, byte(n)).To4()}
}

func firstA(m *mdns.Msg) string {
	for _, a := range m.Answer {
		if v, ok := a.(*mdns.A); ok {
			return v.A.String()
		}
	}
	return ""
}

func TestResolutionOrder(t *testing.T) {
	s, svc := newTestServer(t, "")
	ft := &fakeTarget{addr: "10.50.0.1"}
	var logMu sync.Mutex
	var logs []QueryLog
	r := resolver2(t, s, ft, false, func(e QueryLog) { logMu.Lock(); logs = append(logs, e); logMu.Unlock() })
	addr := r.Addr()
	priv := func(name, dnsName string, net string, extra func(*dnsv1.ManagedZone)) {
		mz := &dnsv1.ManagedZone{Name: name, DnsName: dnsName, Visibility: "private", Description: "",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: net}}}}
		if extra != nil {
			extra(mz)
		}
		mustZone(t, svc, mz)
	}
	rec := func(zone, name, typ string, data ...string) {
		if _, err := svc.ResourceRecordSets.Create(project, zone, &dnsv1.ResourceRecordSet{Name: name, Type: typ, Ttl: 30, Rrdatas: data}).Do(); err != nil {
			t.Fatal(err)
		}
	}
	// A public zone, seen from inside too.
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "pub", DnsName: "example.com.", Description: "", CloudLoggingConfig: &dnsv1.ManagedZoneCloudLoggingConfig{EnableLogging: true}})
	rec("pub", "www.example.com.", "A", "192.0.2.10")
	if got := firstA(query(t, addr, "www.example.com.", mdns.TypeA, vm(1))); got != "192.0.2.10" {
		t.Errorf("public zone from a VM: %q", got)
	}
	// A private zone of the same name on net-a hides it there only.
	priv("shadow", "example.com.", "net-a", nil)
	rec("shadow", "www.example.com.", "A", "10.0.0.10")
	if got := firstA(query(t, addr, "www.example.com.", mdns.TypeA, vm(1))); got != "10.0.0.10" {
		t.Errorf("private over public on net-a: %q", got)
	}
	if got := firstA(query(t, addr, "www.example.com.", mdns.TypeA, vm(2))); got != "192.0.2.10" {
		t.Errorf("public on net-b: %q", got)
	}
	// A forwarding zone on net-a: its first target is unreachable, so the
	// second answers.
	priv("fwd", "onprem.example.", "net-a", func(mz *dnsv1.ManagedZone) {
		mz.ForwardingConfig = &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{
			{Ipv4Address: "10.9.9.9"}, {Ipv4Address: "8.8.4.4"}}}
	})
	if got := firstA(query(t, addr, "db.onprem.example.", mdns.TypeA, vm(1))); got != "10.50.0.1" {
		t.Errorf("forwarding zone: %q", got)
	}
	if l := ft.last(); l != "8.8.4.4 via projects/p1/global/networks/net-a private=false: db.onprem.example." {
		t.Errorf("forwarded: %s", l)
	}
	// A peering zone on net-c into net-a: net-a's private zone answers.
	priv("peer", "example.com.", "net-c", func(mz *dnsv1.ManagedZone) {
		mz.PeeringConfig = &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: "net-a"}}
	})
	if got := firstA(query(t, addr, "www.example.com.", mdns.TypeA, vm(3))); got != "10.0.0.10" {
		t.Errorf("peering zone from net-c: %q", got)
	}
	// One transitive hop: net-d peers into net-c, which peers into net-a.
	priv("peer2", "www.example.com.", "net-d", func(mz *dnsv1.ManagedZone) {
		mz.PeeringConfig = &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: "net-c"}}
	})
	if got := firstA(query(t, addr, "www.example.com.", mdns.TypeA, vm(4))); got != "10.0.0.10" {
		t.Errorf("transitive peering from net-d: %q", got)
	}
	// A response policy on net-a: a wildcard's local data, an exact
	// bypass, and a CNAME into the private zone.
	if _, err := svc.ResponsePolicies.Create(project, &dnsv1.ResponsePolicy{ResponsePolicyName: "rp",
		Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: "net-a"}}}).Do(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*dnsv1.ResponsePolicyRule{
		{RuleName: "wild", DnsName: "*.example.com.", LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: "*.example.com.", Type: "A", Ttl: 60, Rrdatas: []string{"10.99.0.1"}}}}},
		{RuleName: "pass", DnsName: "www.example.com.", Behavior: "bypassResponsePolicy"},
		{RuleName: "alias", DnsName: "api.googleapis.com.", LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: "api.googleapis.com.", Type: "CNAME", Ttl: 60, Rrdatas: []string{"www.example.com."}}}}},
	} {
		if _, err := svc.ResponsePolicyRules.Create(project, "rp", r).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if got := firstA(query(t, addr, "anything.example.com.", mdns.TypeA, vm(1))); got != "10.99.0.1" {
		t.Errorf("wildcard rule: %q", got)
	}
	if got := firstA(query(t, addr, "www.example.com.", mdns.TypeA, vm(1))); got != "10.0.0.10" {
		t.Errorf("bypass rule: %q", got)
	}
	m := query(t, addr, "api.googleapis.com.", mdns.TypeA, vm(1))
	if len(m.Answer) != 2 || m.Answer[0].Header().Rrtype != mdns.TypeCNAME || firstA(m) != "10.0.0.10" {
		t.Errorf("CNAME rule: %v", m)
	}
	if m := query(t, addr, "anything.example.com.", mdns.TypeAAAA, vm(1)); m.Rcode != mdns.RcodeSuccess || len(m.Answer) != 0 {
		t.Errorf("rule NODATA: %v", m)
	}
	if got := firstA(query(t, addr, "anything.example.com.", mdns.TypeA, vm(2))); got == "10.99.0.1" {
		t.Errorf("net-a's rule on net-b")
	}
	// A server policy's alternative name servers take everything on net-a,
	// response policy and zones included; with logging.
	if _, err := svc.Policies.Create(project, &dnsv1.Policy{Name: "alt", EnableLogging: true, Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: "net-a"}},
		AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{
			{Ipv4Address: "10.1.2.3"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	logMu.Lock()
	logs = nil
	logMu.Unlock()
	if got := firstA(query(t, addr, "anything.example.com.", mdns.TypeA, vm(1))); got != "10.50.0.1" {
		t.Errorf("alternative name server: %q", got)
	}
	if l := ft.last(); !strings.HasPrefix(l, "10.1.2.3 via projects/p1/global/networks/net-a private=true") {
		t.Errorf("forwarded to: %s", l)
	}
	logMu.Lock()
	if len(logs) != 1 || logs[0].TargetType != "forwarding-policy" || logs[0].VMInstanceName != "vm-net-a" || logs[0].SourceNetwork != "net-a" ||
		logs[0].Project != "p1" || logs[0].DestinationIP != "10.1.2.3" || logs[0].Protocol != "TCP" {
		t.Errorf("logs: %+v", logs)
	}
	logMu.Unlock()
	// The public zone's own logging, on the host port.
	logMu.Lock()
	logs = nil
	logMu.Unlock()
	if m := query(t, addr, "www.example.com.", mdns.TypeA); !m.Authoritative || firstA(m) != "192.0.2.10" {
		t.Errorf("public zone on the host port: %v", m)
	}
	logMu.Lock()
	if len(logs) != 1 || logs[0].SourceType != "internet" || logs[0].TargetName != "pub" || !logs[0].AuthAnswer {
		t.Errorf("public zone's log: %+v", logs)
	}
	logMu.Unlock()
}

func TestGKEClusterScopeComesFirst(t *testing.T) {
	s, svc := newTestServer(t, "")
	ft := &fakeTarget{addr: "10.50.0.1"}
	addr := resolver2(t, s, ft, false, nil).Addr()
	gke := &mdns.EDNS0_LOCAL{Code: ViewOption, Data: []byte(GKEView + "kind-c1")}
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "cz", DnsName: "svc.corp.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{GkeClusters: []*dnsv1.ManagedZonePrivateVisibilityConfigGKECluster{
			{GkeClusterName: "projects/p1/locations/us-central1/clusters/c1"}}}})
	if _, err := svc.ResourceRecordSets.Create(project, "cz", &dnsv1.ResourceRecordSet{Name: "db.svc.corp.", Type: "A", Ttl: 30, Rrdatas: []string{"10.3.0.1"}}).Do(); err != nil {
		t.Fatal(err)
	}
	// net-b (the cluster's network) forwards everything elsewhere, but
	// the cluster's own zone comes first.
	if _, err := svc.Policies.Create(project, &dnsv1.Policy{Name: "alt", Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: "net-b"}},
		AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{
			{Ipv4Address: "8.8.8.8"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if got := firstA(query(t, addr, "db.svc.corp.", mdns.TypeA, gke)); got != "10.3.0.1" {
		t.Errorf("cluster zone before the alternative name servers: %q", got)
	}
	if got := firstA(query(t, addr, "other.example.", mdns.TypeA, gke)); got != "10.50.0.1" {
		t.Errorf("the rest to the alternative name servers: %q", got)
	}
	names, root := s.ForwardPlan(map[string]bool{netURL("net-b"): true}, "projects/p1/locations/us-central1/clusters/c1")
	if !root || len(names) != 1 || names[0] != "svc.corp." {
		t.Errorf("plan: %v %v", names, root)
	}
	names, root = s.ForwardPlan(map[string]bool{netURL("net-a"): true}, "")
	if root || len(names) != 0 {
		t.Errorf("net-a's plan: %v %v", names, root)
	}
}

// TestUnansweredClusterQueriesAreRefused: a query nothing answers is
// REFUSED, the instance cluster's (#2986) and a Kubernetes Engine
// cluster's alike, which their CoreDNS's next REFUSED hands to the node's
// resolver; the connection is never closed, which a CoreDNS forward takes
// for a failed exchange.
func TestUnansweredClusterQueriesAreRefused(t *testing.T) {
	s, svc := newTestServer(t, "")
	addr := resolver2(t, s, &fakeTarget{addr: "10.50.0.1"}, true, nil).Addr()
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "corp.internal.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}})
	m := new(mdns.Msg)
	m.SetQuestion("db.corp.cloudburrow.dev.", mdns.TypeA)
	m.SetEdns0(1232, false)
	m.IsEdns0().Option = append(m.IsEdns0().Option, vm(2))
	c := &mdns.Client{Net: "tcp", Timeout: exchangeTimeout}
	if resp, _, err := c.Exchange(m, addr); err != nil || resp.Rcode != mdns.RcodeRefused || len(resp.Answer) != 0 {
		t.Fatalf("the instance cluster's unanswered query: %v %v, want REFUSED", resp, err)
	}
	// A .internal name no zone of the asking VM's network holds is
	// NXDOMAIN here, not sent on (#2755, localnames.go).
	m.Question[0].Name = "db.corp.internal."
	if resp, _, err := c.Exchange(m, addr); err != nil || resp.Rcode != mdns.RcodeNameError {
		t.Fatalf("another network's .internal name: %v %v", resp, err)
	}
	// Answered ones still are.
	if m := query(t, addr, "db.corp.internal.", mdns.TypeA, vm(1)); m.Rcode != mdns.RcodeNameError {
		t.Fatalf("the zone's NXDOMAIN: %v", m)
	}
	// A Kubernetes Engine cluster's (marked with its view) gets REFUSED,
	// which its CoreDNS's next REFUSED hands to the node's resolver; a
	// closed connection there is retried against Cloud DNS, so a reload's
	// cut connection never sends a bound zone's name to public DNS.
	gke := new(mdns.Msg)
	gke.SetQuestion("db.corp.cloudburrow.dev.", mdns.TypeA)
	gke.SetEdns0(1232, false)
	gke.IsEdns0().Option = append(gke.IsEdns0().Option, &mdns.EDNS0_LOCAL{Code: ViewOption, Data: []byte(GKEView + "kind-c1")})
	if resp, _, err := c.Exchange(gke, addr); err != nil || resp.Rcode != mdns.RcodeRefused || len(resp.Answer) != 0 {
		t.Fatalf("a cluster's unanswered query: %v %v", resp, err)
	}
	gke.Question[0].Name = "db.corp.internal."
	if resp, _, err := c.Exchange(gke, addr); err != nil || resp.Rcode != mdns.RcodeNameError {
		t.Fatalf("a cluster's .internal name of no zone: %v %v", resp, err)
	}
}

func TestInboundForwarding(t *testing.T) {
	s, svc := newTestServer(t, "")
	r := resolver2(t, s, &fakeTarget{addr: "10.50.0.1"}, true, nil)
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "corp.internal.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}})
	if _, err := svc.ResourceRecordSets.Create(project, "z", &dnsv1.ResourceRecordSet{Name: "db.corp.internal.", Type: "A", Ttl: 30, Rrdatas: []string{"10.4.0.1"}}).Do(); err != nil {
		t.Fatal(err)
	}
	r.SetInbound([]string{netURL("net-a")})
	a := r.InboundAddrs()[netURL("net-a")]
	if a == "" {
		t.Fatal("no inbound listener")
	}
	for _, proto := range []string{"udp", "tcp"} {
		m := new(mdns.Msg)
		m.SetQuestion("db.corp.internal.", mdns.TypeA)
		resp, _, err := (&mdns.Client{Net: proto, Timeout: exchangeTimeout}).Exchange(m, a)
		if err != nil || firstA(resp) != "10.4.0.1" {
			t.Fatalf("inbound %s: %v %v", proto, resp, err)
		}
	}
	// Unanswered names go on to public DNS (the upstream), not closed.
	m := new(mdns.Msg)
	m.SetQuestion("nothing.example.", mdns.TypeA)
	if resp, _, err := (&mdns.Client{Net: "tcp", Timeout: exchangeTimeout}).Exchange(m, a); err != nil || resp.Rcode != mdns.RcodeNameError {
		t.Fatalf("inbound upstream: %v %v", resp, err)
	}
	r.SetInbound(nil)
	if len(r.InboundAddrs()) != 0 {
		t.Fatal("listener not stopped")
	}
}
