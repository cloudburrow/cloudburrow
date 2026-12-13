package dns

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
)

// Round 3 of Cloud DNS (#2350): DNSSEC, routing policies, ALIAS, managed
// reverse lookup zones, Compute Engine's internal names, IAM on zones,
// DNS64 and outbound endpoints.

// health is a settable health table, by HealthTarget.Key.
type health struct {
	mu   sync.Mutex
	down map[string]bool
}

func (h *health) set(k string, down bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.down == nil {
		h.down = map[string]bool{}
	}
	h.down[k] = down
}

func (h *health) healthy(t HealthTarget) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.down[t.Key()]
}

// newRound3Server is a test server with health checks and the proxy-only
// subnetwork "proxy" (us-central1) of net-a.
func newRound3Server(t *testing.T) (*Server, *dnsv1.Service) {
	t.Helper()
	var mu sync.Mutex
	next := 10
	s, err := New(Options{Networks: testNetworks,
		Clusters: func(name string) bool { return name == "projects/p1/locations/us-central1/clusters/c1" },
		HealthChecks: func(url, project string) (string, bool) {
			if strings.HasSuffix(url, "/hc") || url == "hc" {
				return "projects/" + project + "/global/healthChecks/hc", true
			}
			return "", false
		},
		Subnetworks: func(network, subnetwork, project, ip string) (SubnetInfo, error) {
			if !strings.HasSuffix(network, "net-a") || !strings.HasSuffix(subnetwork, "proxy") && !strings.HasSuffix(subnetwork, "plain") {
				return SubnetInfo{}, fmt.Errorf("no subnetwork %s of %s", subnetwork, network)
			}
			purpose := "REGIONAL_MANAGED_PROXY"
			if strings.HasSuffix(subnetwork, "plain") {
				purpose = "PRIVATE"
			}
			mu.Lock()
			defer mu.Unlock()
			if ip == "" {
				ip = fmt.Sprintf("10.129.0.%d", next)
				next++
			}
			return SubnetInfo{Network: "projects/" + project + "/global/networks/net-a",
				Subnetwork: "projects/" + project + "/regions/us-central1/subnetworks/" + subnetwork[strings.LastIndex(subnetwork, "/")+1:],
				Region:     "us-central1", Purpose: purpose, IP: ip}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(NewRESTHandler(s, nil))
	t.Cleanup(ts.Close)
	svc, err := dnsv1.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return s, svc
}

// resolver3 starts a resolver: 10.244.0.1 a VM of net-a in us-central1-a,
// 10.244.0.2 one of net-a in europe-west1-b, 10.244.0.3 an IPv6-only VM of
// net-a; internal answers Compute Engine's internal DNS.
func resolver3(t *testing.T, s *Server, h *health, upstream string, internal func(network, name string, qtype uint16, any bool) ([]mdns.RR, int, bool)) string {
	t.Helper()
	pods := map[string]PodInfo{
		"10.244.0.1": {Network: netURL("net-a"), Instance: "vm-1", Zone: "us-central1-a", Project: "p1", ID: "1"},
		"10.244.0.2": {Network: netURL("net-a"), Instance: "vm-2", Zone: "europe-west1-b", Project: "p1", ID: "2"},
		"10.244.0.3": {Network: netURL("net-a"), Instance: "vm-3", Zone: "us-central1-a", Project: "p1", ID: "3", IPv6Only: true},
	}
	opts := ResolverOptions{Addr: "127.0.0.1:0", Upstream: []string{upstream}, Internal: internal,
		Pod: func(ip net.IP) (PodInfo, bool) { p, ok := pods[ip.String()]; return p, ok }}
	if h != nil {
		opts.Healthy = h.healthy
	}
	r := s.NewResolver(opts)
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	return r.Addr()
}

// queryDO asks with the DO bit, as a validating resolver does.
func queryDO(t *testing.T, addr, name string, qtype uint16) *mdns.Msg {
	t.Helper()
	m := new(mdns.Msg)
	m.SetQuestion(name, qtype)
	m.SetEdns0(1232, true)
	c := &mdns.Client{Net: "tcp"}
	resp, _, err := c.Exchange(m, addr)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return resp
}

// staticUpstream answers A queries for names in a, NXDOMAIN otherwise.
func staticUpstream(t *testing.T, a map[string]string) string {
	h := mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		m := new(mdns.Msg)
		m.SetReply(r)
		q := r.Question[0]
		ip, ok := a[strings.ToLower(q.Name)]
		switch {
		case !ok:
			m.Rcode = mdns.RcodeNameError
		case q.Qtype == mdns.TypeA:
			rr, _ := mdns.NewRR(q.Name + " 600 IN A " + ip)
			m.Answer = append(m.Answer, rr)
		}
		_ = w.WriteMsg(m)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenPacket("udp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	a1, b1 := &mdns.Server{Listener: ln, Handler: h}, &mdns.Server{PacketConn: pc, Handler: h}
	go func() { _ = a1.ActivateAndServe() }()
	go func() { _ = b1.ActivateAndServe() }()
	t.Cleanup(func() { _ = a1.Shutdown(); _ = b1.Shutdown() })
	return ln.Addr().String()
}

func rrsOf[T mdns.RR](rrs []mdns.RR) []T {
	var out []T
	for _, r := range rrs {
		if v, ok := r.(T); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestDNSSECKeysAndConfigThroughTheClient(t *testing.T) {
	_, svc := newRound3Server(t)
	// Defaults: nsec3, RSASHA256 2048 KSK and 1024 ZSK.
	z := mustZone(t, svc, &dnsv1.ManagedZone{Name: "signed", DnsName: "signed.example.", Description: "",
		DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on"}})
	d := z.DnssecConfig
	if d.State != "on" || d.NonExistence != "nsec3" || len(d.DefaultKeySpecs) != 2 {
		t.Fatalf("dnssecConfig: %+v", d)
	}
	keys, err := svc.DnsKeys.List(project, "signed").Do()
	if err != nil || len(keys.DnsKeys) != 2 || keys.Kind != "dns#dnsKeysListResponse" {
		t.Fatalf("keys: %+v %v", keys, err)
	}
	var ksk *dnsv1.DnsKey
	for _, k := range keys.DnsKeys {
		if k.Type == "keySigning" {
			ksk = k
			if k.Algorithm != "rsasha256" || k.KeyLength != 2048 || len(k.Digests) != 1 || k.Digests[0].Type != "sha256" || !k.IsActive {
				t.Errorf("KSK: %+v", k)
			}
		} else if len(k.Digests) != 0 || k.KeyLength != 1024 {
			t.Errorf("ZSK: %+v", k)
		}
	}
	if ksk == nil {
		t.Fatal("no KSK")
	}
	// The DS record the digest makes is the key's.
	dk := &mdns.DNSKEY{Hdr: mdns.RR_Header{Name: "signed.example.", Rrtype: mdns.TypeDNSKEY, Class: mdns.ClassINET},
		Flags: 257, Protocol: 3, Algorithm: mdns.RSASHA256, PublicKey: ksk.PublicKey}
	if int64(dk.KeyTag()) != ksk.KeyTag {
		t.Errorf("key tag %d, want %d", ksk.KeyTag, dk.KeyTag())
	}
	if ds := dk.ToDS(mdns.SHA256); !strings.EqualFold(ds.Digest, ksk.Digests[0].Digest) {
		t.Errorf("digest %s, want %s", ksk.Digests[0].Digest, ds.Digest)
	}
	g, err := svc.DnsKeys.Get(project, "signed", ksk.Id).DigestType("sha1,sha384").Do()
	if err != nil || len(g.Digests) != 2 || g.Digests[0].Type != "sha1" || g.Digests[1].Type != "sha384" {
		t.Fatalf("get: %+v %v", g, err)
	}
	if _, err := svc.DnsKeys.Get(project, "signed", "999").Do(); err == nil {
		t.Error("a missing key was found")
	}
	if _, err := svc.DnsKeys.List(project, "signed").DigestType("md5").Do(); err == nil {
		t.Error("digestType md5 was taken")
	}
	for _, c := range []struct {
		name string
		mz   *dnsv1.ManagedZone
		code int
	}{
		{"private", &dnsv1.ManagedZone{Name: "p", DnsName: "p.example.", Visibility: "private", Description: "",
			DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on"}}, 400},
		{"rsasha1", &dnsv1.ManagedZone{Name: "r1", DnsName: "r1.example.", Description: "",
			DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on", DefaultKeySpecs: []*dnsv1.DnsKeySpec{
				{KeyType: "keySigning", Algorithm: "rsasha1", KeyLength: 2048}, {KeyType: "zoneSigning", Algorithm: "rsasha1", KeyLength: 1024}}}}, 400},
		{"ecdsa wrong length", &dnsv1.ManagedZone{Name: "e1", DnsName: "e1.example.", Description: "",
			DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on", DefaultKeySpecs: []*dnsv1.DnsKeySpec{
				{KeyType: "keySigning", Algorithm: "ecdsap256sha256", KeyLength: 384}, {KeyType: "zoneSigning", Algorithm: "ecdsap256sha256", KeyLength: 256}}}}, 400},
		{"bad state", &dnsv1.ManagedZone{Name: "b1", DnsName: "b1.example.", Description: "",
			DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "maybe"}}, 400},
	} {
		_, err := svc.ManagedZones.Create(project, c.mz).Do()
		if code, _ := apiErr(err); code != c.code {
			t.Errorf("%s: %v, want %d", c.name, err, c.code)
		}
	}
	// Specs change only while DNSSEC is off; on to off is allowed.
	if _, err := svc.ManagedZones.Patch(project, "signed", &dnsv1.ManagedZone{DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{
		State: "on", NonExistence: "nsec"}}).Do(); err == nil {
		t.Error("nonExistence changed while on")
	}
	if _, err := svc.ManagedZones.Patch(project, "signed", &dnsv1.ManagedZone{DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "off"}}).Do(); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.ManagedZones.Get(project, "signed").Do()
	if got.DnssecConfig.State != "off" {
		t.Errorf("state: %+v", got.DnssecConfig)
	}
	if k, _ := svc.DnsKeys.List(project, "signed").Do(); k == nil || len(k.DnsKeys) != 0 {
		t.Errorf("keys of an unsigned zone: %+v", k)
	}
	// ECDSA, NSEC.
	e := mustZone(t, svc, &dnsv1.ManagedZone{Name: "ec", DnsName: "ec.example.", Description: "",
		DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on", NonExistence: "nsec", DefaultKeySpecs: []*dnsv1.DnsKeySpec{
			{KeyType: "keySigning", Algorithm: "ecdsap256sha256", KeyLength: 256}, {KeyType: "zoneSigning", Algorithm: "ecdsap256sha256", KeyLength: 256}}}})
	if e.DnssecConfig.NonExistence != "nsec" {
		t.Errorf("ec: %+v", e.DnssecConfig)
	}
	// DNSKEY record sets: only in transfer.
	_, err = svc.ResourceRecordSets.Create(project, "ec", &dnsv1.ResourceRecordSet{Name: "ec.example.", Type: "DNSKEY", Ttl: 300,
		Rrdatas: []string{"257 3 13 mdsswUyr3DPW132mOi8V9xESWE8jTo0dxCjjnopKl+GqJxpVXckHAeF+KkxLbxILfDLUT0rAK9iUzy1L53eKGQ=="}}).Do()
	if code, _ := apiErr(err); code != 400 {
		t.Errorf("DNSKEY with DNSSEC on: %v", err)
	}
}

func TestSignedAnswersVerify(t *testing.T) {
	for _, nonExistence := range []string{"nsec3", "nsec"} {
		t.Run(nonExistence, func(t *testing.T) {
			s, svc := newRound3Server(t)
			mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "example.com.", Description: "",
				DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on", NonExistence: nonExistence}})
			for _, r := range []*dnsv1.ResourceRecordSet{
				{Name: "www.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1", "192.0.2.2"}},
				{Name: "*.wild.example.com.", Type: "TXT", Ttl: 300, Rrdatas: []string{`"wild"`}},
				{Name: "sub.example.com.", Type: "NS", Ttl: 300, Rrdatas: []string{"ns1.other.net."}},
			} {
				if _, err := svc.ResourceRecordSets.Create(project, "z", r).Do(); err != nil {
					t.Fatal(err)
				}
			}
			addr := resolverFor(t, s, nil)
			keys := queryDO(t, addr, "example.com.", mdns.TypeDNSKEY)
			dnskeys := rrsOf[*mdns.DNSKEY](keys.Answer)
			sigs := rrsOf[*mdns.RRSIG](keys.Answer)
			if len(dnskeys) != 2 || len(sigs) != 1 || !keys.MsgHdr.Authoritative {
				t.Fatalf("DNSKEY: %v", keys)
			}
			if opt := keys.IsEdns0(); opt == nil || !opt.Do() {
				t.Error("the DO bit was not echoed")
			}
			key := func(tag uint16) *mdns.DNSKEY {
				for _, k := range dnskeys {
					if k.KeyTag() == tag {
						return k
					}
				}
				t.Fatalf("no key %d", tag)
				return nil
			}
			verify := func(what string, sig *mdns.RRSIG, set []mdns.RR) {
				t.Helper()
				k := key(sig.KeyTag)
				if err := sig.Verify(k, set); err != nil {
					t.Errorf("%s: %v", what, err)
				}
				if !sig.ValidityPeriod(s.opts.Now()) {
					t.Errorf("%s: not valid now", what)
				}
			}
			var keySet []mdns.RR
			for _, k := range dnskeys {
				keySet = append(keySet, k)
			}
			verify("DNSKEY", sigs[0], keySet)
			if key(sigs[0].KeyTag).Flags != 257 {
				t.Error("DNSKEY not signed by the KSK")
			}

			a := queryDO(t, addr, "www.example.com.", mdns.TypeA)
			var aset []mdns.RR
			for _, r := range rrsOf[*mdns.A](a.Answer) {
				aset = append(aset, r)
			}
			asig := rrsOf[*mdns.RRSIG](a.Answer)
			if len(aset) != 2 || len(asig) != 1 {
				t.Fatalf("A: %v", a)
			}
			verify("A", asig[0], aset)
			if key(asig[0].KeyTag).Flags != 256 {
				t.Error("A not signed by the ZSK")
			}
			// Without DO, no signatures.
			if plain := query(t, addr, "www.example.com.", mdns.TypeA); len(rrsOf[*mdns.RRSIG](plain.Answer)) != 0 {
				t.Errorf("signatures without DO: %v", plain)
			}

			// A wildcard's answer verifies at the asked name with the
			// wildcard's label count.
			w := queryDO(t, addr, "x.wild.example.com.", mdns.TypeTXT)
			wsig := rrsOf[*mdns.RRSIG](w.Answer)
			if len(wsig) != 1 || wsig[0].Labels != 3 {
				t.Fatalf("wildcard: %v", w)
			}
			verify("wildcard", wsig[0], []mdns.RR{rrsOf[*mdns.TXT](w.Answer)[0]})
			if len(w.Ns) == 0 {
				t.Error("a wildcard answer without its denial of the name")
			}

			// NXDOMAIN and NODATA carry signed denials whose signatures
			// verify; NSEC3's cover the hashed name.
			for _, q := range []struct {
				name  string
				qtype uint16
				rcode int
			}{{"nope.example.com.", mdns.TypeA, mdns.RcodeNameError}, {"www.example.com.", mdns.TypeMX, mdns.RcodeSuccess}} {
				m := queryDO(t, addr, q.name, q.qtype)
				if m.Rcode != q.rcode || len(m.Answer) != 0 {
					t.Fatalf("%s: %v", q.name, m)
				}
				bySet := map[string][]mdns.RR{}
				var nsigs []*mdns.RRSIG
				for _, r := range m.Ns {
					if sig, ok := r.(*mdns.RRSIG); ok {
						nsigs = append(nsigs, sig)
						continue
					}
					k := r.Header().Name + "/" + mdns.TypeToString[r.Header().Rrtype]
					bySet[k] = append(bySet[k], r)
				}
				if len(bySet) < 2 || len(nsigs) != len(bySet) {
					t.Fatalf("%s: denial %v", q.name, m.Ns)
				}
				for _, sig := range nsigs {
					verify(q.name+" "+mdns.TypeToString[sig.TypeCovered], sig, bySet[sig.Hdr.Name+"/"+mdns.TypeToString[sig.TypeCovered]])
				}
				if nonExistence == "nsec3" {
					n3 := rrsOf[*mdns.NSEC3](m.Ns)
					if q.rcode == mdns.RcodeNameError {
						covered := false
						for _, n := range n3 {
							if n.Cover(q.name) {
								covered = true
							}
						}
						if !covered {
							t.Errorf("%s: no NSEC3 covers it: %v", q.name, n3)
						}
					} else {
						matched := false
						for _, n := range n3 {
							if n.Match(q.name) {
								matched = true
								for _, ty := range n.TypeBitMap {
									if ty == mdns.TypeMX {
										t.Errorf("NODATA's NSEC3 lists MX")
									}
								}
							}
						}
						if !matched {
							t.Errorf("%s: no NSEC3 matches it: %v", q.name, n3)
						}
					}
				} else if len(rrsOf[*mdns.NSEC](m.Ns)) == 0 {
					t.Errorf("%s: no NSEC: %v", q.name, m.Ns)
				}
			}

			// An unsigned delegation proves it has no DS.
			ref := queryDO(t, addr, "host.sub.example.com.", mdns.TypeA)
			if len(rrsOf[*mdns.NS](ref.Ns)) != 1 {
				t.Fatalf("referral: %v", ref)
			}
			if nonExistence == "nsec3" && len(rrsOf[*mdns.NSEC3](ref.Ns)) == 0 || nonExistence == "nsec" && len(rrsOf[*mdns.NSEC](ref.Ns)) == 0 {
				t.Errorf("referral without its denial of DS: %v", ref.Ns)
			}
		})
	}
}

func TestRoutingPoliciesThroughTheClientAndResolver(t *testing.T) {
	s, svc := newRound3Server(t)
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "priv", DnsName: "corp.internal.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}})
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "pub", DnsName: "example.com.", Description: ""})
	ilb := func(ip string) *dnsv1.RRSetRoutingPolicyHealthCheckTargets {
		return &dnsv1.RRSetRoutingPolicyHealthCheckTargets{InternalLoadBalancers: []*dnsv1.RRSetRoutingPolicyLoadBalancerTarget{{
			LoadBalancerType: "regionalL4ilb", IpAddress: ip, Port: "80", IpProtocol: "tcp", NetworkUrl: "net-a", Project: "p1", Region: "us-central1"}}}
	}
	for _, c := range []struct {
		name string
		zone string
		r    *dnsv1.ResourceRecordSet
		code int
	}{
		{"rrdatas and policy", "priv", &dnsv1.ResourceRecordSet{Name: "x.corp.internal.", Type: "A", Ttl: 30, Rrdatas: []string{"10.0.0.1"},
			RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{{Weight: 1, Rrdatas: []string{"10.0.0.2"}}}}}}, 400},
		{"weight over 1000", "priv", &dnsv1.ResourceRecordSet{Name: "x.corp.internal.", Type: "A", Ttl: 30,
			RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{{Weight: 1001, Rrdatas: []string{"10.0.0.2"}}}}}}, 400},
		{"duplicate location", "priv", &dnsv1.ResourceRecordSet{Name: "x.corp.internal.", Type: "A", Ttl: 30,
			RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Geo: &dnsv1.RRSetRoutingPolicyGeoPolicy{Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{
				{Location: "us-east1", Rrdatas: []string{"10.0.0.1"}}, {Location: "us-east1", Rrdatas: []string{"10.0.0.2"}}}}}}, 400},
		{"unknown location", "priv", &dnsv1.ResourceRecordSet{Name: "x.corp.internal.", Type: "A", Ttl: 30,
			RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Geo: &dnsv1.RRSetRoutingPolicyGeoPolicy{Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{
				{Location: "mars-1", Rrdatas: []string{"10.0.0.1"}}}}}}, 400},
		{"NS takes none", "priv", &dnsv1.ResourceRecordSet{Name: "x.corp.internal.", Type: "PTR", Ttl: 30,
			RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{{Weight: 1, Rrdatas: []string{"a.b."}}}}}}, 400},
		{"ILB in a public zone", "pub", &dnsv1.ResourceRecordSet{Name: "x.example.com.", Type: "A", Ttl: 30,
			RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{{Weight: 1, HealthCheckedTargets: ilb("10.0.0.9")}}}}}, 400},
		{"external without health check", "pub", &dnsv1.ResourceRecordSet{Name: "x.example.com.", Type: "A", Ttl: 30,
			RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{{Weight: 1,
				HealthCheckedTargets: &dnsv1.RRSetRoutingPolicyHealthCheckTargets{ExternalEndpoints: []string{"203.0.113.1"}}}}}}}, 400},
		{"AAAA health checked in a private zone", "priv", &dnsv1.ResourceRecordSet{Name: "x.corp.internal.", Type: "AAAA", Ttl: 30,
			RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{{Weight: 1, HealthCheckedTargets: ilb("10.0.0.9")}}}}}, 400},
	} {
		_, err := svc.ResourceRecordSets.Create(project, c.zone, c.r).Do()
		if code, _ := apiErr(err); code != c.code {
			t.Errorf("%s: %v, want %d", c.name, err, c.code)
		}
	}
	must := func(zone string, r *dnsv1.ResourceRecordSet) *dnsv1.ResourceRecordSet {
		t.Helper()
		out, err := svc.ResourceRecordSets.Create(project, zone, r).Do()
		if err != nil {
			t.Fatalf("%s: %v", r.Name, err)
		}
		return out
	}
	// WRR: weight 0 is kept and returned.
	w := must("priv", &dnsv1.ResourceRecordSet{Name: "wrr.corp.internal.", Type: "A", Ttl: 30,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{
			{Weight: 1000, Rrdatas: []string{"10.1.0.1"}}, {Weight: 0, Rrdatas: []string{"10.1.0.2"}, ForceSendFields: []string{"Weight"}}}}}})
	if w.RoutingPolicy.Kind != "dns#rRSetRoutingPolicy" || len(w.RoutingPolicy.Wrr.Items) != 2 || w.RoutingPolicy.Wrr.Items[1].Weight != 0 {
		t.Fatalf("wrr: %+v", w.RoutingPolicy)
	}
	// A deletion that leaves the weight of 0 out, as Terraform's provider
	// sends one, matches.
	if _, err := svc.Changes.Create(project, "priv", &dnsv1.Change{Deletions: []*dnsv1.ResourceRecordSet{{Name: "wrr.corp.internal.", Type: "A", Ttl: 30,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{
			{Weight: 1000, Rrdatas: []string{"10.1.0.1"}}, {Rrdatas: []string{"10.1.0.2"}}}}}}}}).Do(); err != nil {
		t.Fatalf("a deletion without the weight of 0: %v", err)
	}
	if _, err := svc.Changes.Create(project, "priv", &dnsv1.Change{Deletions: []*dnsv1.ResourceRecordSet{{Name: "wrr.corp.internal.", Type: "A", Ttl: 30,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{
			{Weight: 1000, Rrdatas: []string{"10.1.0.1"}}}}}}}}).Do(); err == nil {
		t.Fatal("a deletion of a record set that is gone succeeded")
	}
	must("priv", &dnsv1.ResourceRecordSet{Name: "wrr.corp.internal.", Type: "A", Ttl: 30,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{
			{Weight: 1000, Rrdatas: []string{"10.1.0.1"}}, {Weight: 0, Rrdatas: []string{"10.1.0.2"}, ForceSendFields: []string{"Weight"}}}}}})
	// Geolocation.
	must("priv", &dnsv1.ResourceRecordSet{Name: "geo.corp.internal.", Type: "A", Ttl: 30,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Geo: &dnsv1.RRSetRoutingPolicyGeoPolicy{Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{
			{Location: "us-central1", Rrdatas: []string{"10.2.0.1"}}, {Location: "europe-west2", Rrdatas: []string{"10.2.0.2"}}}}}})
	// Failover from an internal load balancer to a geolocation backup.
	fo := must("priv", &dnsv1.ResourceRecordSet{Name: "fo.corp.internal.", Type: "A", Ttl: 30,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{PrimaryBackup: &dnsv1.RRSetRoutingPolicyPrimaryBackupPolicy{
			PrimaryTargets: ilb("10.3.0.1"),
			BackupGeoTargets: &dnsv1.RRSetRoutingPolicyGeoPolicy{Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{
				{Location: "us-central1", Rrdatas: []string{"10.3.0.2"}}}}}}})
	if !strings.HasPrefix(fo.RoutingPolicy.PrimaryBackup.PrimaryTargets.InternalLoadBalancers[0].NetworkUrl, "https://") {
		t.Errorf("networkUrl not normalised: %+v", fo.RoutingPolicy.PrimaryBackup.PrimaryTargets.InternalLoadBalancers[0])
	}
	// A public WRR with health-checked external endpoints.
	must("pub", &dnsv1.ResourceRecordSet{Name: "ext.example.com.", Type: "A", Ttl: 30,
		RoutingPolicy: &dnsv1.RRSetRoutingPolicy{HealthCheck: "hc", Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{
			{Weight: 1, HealthCheckedTargets: &dnsv1.RRSetRoutingPolicyHealthCheckTargets{ExternalEndpoints: []string{"203.0.113.1"}}},
			{Weight: 1, HealthCheckedTargets: &dnsv1.RRSetRoutingPolicyHealthCheckTargets{ExternalEndpoints: []string{"203.0.113.2"}}}}}}})

	if n := len(s.HealthTargets()); n != 3 {
		t.Errorf("health targets: %d", n)
	}
	h := &health{}
	addr := resolver3(t, s, h, nxdomainUpstream(t), nil)
	fromVM := func(n int, name string) string { return firstA(query(t, addr, name, mdns.TypeA, vm(n))) }
	for i := 0; i < 20; i++ {
		if got := fromVM(1, "wrr.corp.internal."); got != "10.1.0.1" {
			t.Fatalf("wrr: %s", got)
		}
	}
	if got := fromVM(1, "geo.corp.internal."); got != "10.2.0.1" {
		t.Errorf("geo from us-central1: %s", got)
	}
	if got := fromVM(2, "geo.corp.internal."); got != "10.2.0.2" {
		t.Errorf("geo from europe-west1 (nearest europe-west2): %s", got)
	}
	if got := fromVM(1, "fo.corp.internal."); got != "10.3.0.1" {
		t.Errorf("failover, primary healthy: %s", got)
	}
	ilbKey := s.HealthTargets()
	for _, ht := range ilbKey {
		if ht.ILB != nil {
			h.set(ht.Key(), true)
		}
	}
	if got := fromVM(1, "fo.corp.internal."); got != "10.3.0.2" {
		t.Errorf("failover, primary down: %s", got)
	}
	// Public: the unhealthy endpoint is never answered; all down, both.
	h.set(HealthTarget{External: "203.0.113.1", HealthCheck: "projects/p1/global/healthChecks/hc"}.Key(), true)
	for i := 0; i < 20; i++ {
		if got := firstA(query(t, addr, "ext.example.com.", mdns.TypeA)); got != "203.0.113.2" {
			t.Fatalf("ext with .1 down: %s", got)
		}
	}
	h.set(HealthTarget{External: "203.0.113.2", HealthCheck: "projects/p1/global/healthChecks/hc"}.Key(), true)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		seen[firstA(query(t, addr, "ext.example.com.", mdns.TypeA))] = true
	}
	if !seen["203.0.113.1"] || !seen["203.0.113.2"] {
		t.Errorf("all down answers as all healthy: %v", seen)
	}
	// A deletion must match the policy.
	if _, err := svc.Changes.Create(project, "priv", &dnsv1.Change{Deletions: []*dnsv1.ResourceRecordSet{{Name: "geo.corp.internal.", Type: "A", Ttl: 30,
		Rrdatas: []string{"10.2.0.1"}}}}).Do(); err == nil {
		t.Error("a deletion without the policy matched")
	}
	got, _ := svc.ResourceRecordSets.Get(project, "priv", "geo.corp.internal.", "A").Do()
	if _, err := svc.Changes.Create(project, "priv", &dnsv1.Change{Deletions: []*dnsv1.ResourceRecordSet{got}}).Do(); err != nil {
		t.Errorf("delete with the policy: %v", err)
	}
}

func TestAliasRecords(t *testing.T) {
	s, svc := newRound3Server(t)
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "example.com.", Description: ""})
	for _, c := range []struct {
		name string
		r    *dnsv1.ResourceRecordSet
	}{
		{"below the apex", &dnsv1.ResourceRecordSet{Name: "www.example.com.", Type: "ALIAS", Ttl: 300, Rrdatas: []string{"lb.example.net."}}},
		{"two targets", &dnsv1.ResourceRecordSet{Name: "example.com.", Type: "ALIAS", Ttl: 300, Rrdatas: []string{"a.example.net.", "b.example.net."}}},
	} {
		if _, err := svc.ResourceRecordSets.Create(project, "z", c.r).Do(); err == nil {
			t.Errorf("%s: taken", c.name)
		}
	}
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "p", DnsName: "p.internal.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}})
	if _, err := svc.ResourceRecordSets.Create(project, "p", &dnsv1.ResourceRecordSet{Name: "p.internal.", Type: "ALIAS", Ttl: 300, Rrdatas: []string{"lb.example.net."}}).Do(); err == nil {
		t.Error("ALIAS in a private zone")
	}
	if _, err := svc.ResourceRecordSets.Create(project, "z", &dnsv1.ResourceRecordSet{Name: "example.com.", Type: "ALIAS", Ttl: 60, Rrdatas: []string{"lb.example.net."}}).Do(); err != nil {
		t.Fatal(err)
	}
	// ALIAS rules out DNSSEC.
	if _, err := svc.ManagedZones.Patch(project, "z", &dnsv1.ManagedZone{DnssecConfig: &dnsv1.ManagedZoneDnsSecConfig{State: "on"}}).Do(); err == nil {
		t.Error("DNSSEC on beside an ALIAS")
	}
	addr := resolver3(t, s, nil, staticUpstream(t, map[string]string{"lb.example.net.": "198.51.100.7"}), nil)
	m := query(t, addr, "example.com.", mdns.TypeA)
	as := rrsOf[*mdns.A](m.Answer)
	if len(as) != 1 || as[0].A.String() != "198.51.100.7" || as[0].Hdr.Name != "example.com." || as[0].Hdr.Ttl != 60 || len(rrsOf[*mdns.CNAME](m.Answer)) != 0 {
		t.Fatalf("ALIAS A: %v", m)
	}
	// NODATA for AAAA; the zone's own records still answer.
	if m := query(t, addr, "example.com.", mdns.TypeAAAA); m.Rcode != 0 || len(m.Answer) != 0 || len(m.Ns) == 0 {
		t.Errorf("ALIAS AAAA: %v", m)
	}
	if m := query(t, addr, "example.com.", mdns.TypeSOA); len(rrsOf[*mdns.SOA](m.Answer)) != 1 {
		t.Errorf("SOA: %v", m)
	}
	// A target that does not exist is SERVFAIL.
	if _, err := svc.ResourceRecordSets.Patch(project, "z", "example.com.", "ALIAS", &dnsv1.ResourceRecordSet{Rrdatas: []string{"gone.example.net."}}).Do(); err != nil {
		t.Fatal(err)
	}
	if m := query(t, addr, "example.com.", mdns.TypeA); m.Rcode != mdns.RcodeServerFailure {
		t.Errorf("missing target: %v", m)
	}
}

// internalDNS answers vm-1.us-central1-a.c.p1.internal. (10.128.0.2) and
// its PTR, and 35.1.2.3's PTR for a managed reverse zone.
func internalDNS(network, name string, qtype uint16, anyAddress bool) ([]mdns.RR, int, bool) {
	if network != netURL("net-a") {
		return nil, 0, false
	}
	switch {
	case name == "vm-1.us-central1-a.c.p1.internal." && qtype == mdns.TypeA:
		rr, _ := mdns.NewRR(name + " 30 IN A 10.128.0.2")
		return []mdns.RR{rr}, 0, true
	case name == "2.0.128.10.in-addr.arpa." && qtype == mdns.TypePTR:
		rr, _ := mdns.NewRR(name + " 30 IN PTR vm-1.us-central1-a.c.p1.internal.")
		return []mdns.RR{rr}, 0, true
	case anyAddress && name == "3.2.1.35.in-addr.arpa." && qtype == mdns.TypePTR:
		rr, _ := mdns.NewRR(name + " 30 IN PTR vm-pub.us-central1-a.c.p1.internal.")
		return []mdns.RR{rr}, 0, true
	case strings.HasSuffix(name, ".c.p1.internal."):
		return nil, mdns.RcodeNameError, true
	}
	return nil, 0, false
}

func ptrOf(m *mdns.Msg) string {
	for _, r := range m.Answer {
		if p, ok := r.(*mdns.PTR); ok {
			return p.Ptr
		}
	}
	return ""
}

func TestReverseZonesAndInternalNames(t *testing.T) {
	s, svc := newRound3Server(t)
	for _, c := range []struct {
		name string
		mz   *dnsv1.ManagedZone
	}{
		{"public", &dnsv1.ManagedZone{Name: "r1", DnsName: "35.in-addr.arpa.", Description: "", ReverseLookupConfig: &dnsv1.ManagedZoneReverseLookupConfig{}}},
		{"not in-addr.arpa", &dnsv1.ManagedZone{Name: "r2", DnsName: "rev.example.", Visibility: "private", Description: "", ReverseLookupConfig: &dnsv1.ManagedZoneReverseLookupConfig{}}},
	} {
		if _, err := svc.ManagedZones.Create(project, c.mz).Do(); err == nil {
			t.Errorf("%s: taken", c.name)
		}
	}
	nets := &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}
	rz := mustZone(t, svc, &dnsv1.ManagedZone{Name: "rev", DnsName: "35.in-addr.arpa.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: nets, ReverseLookupConfig: &dnsv1.ManagedZoneReverseLookupConfig{}})
	if rz.ReverseLookupConfig == nil || rz.ReverseLookupConfig.Kind != "dns#managedZoneReverseLookupConfig" {
		t.Errorf("reverseLookupConfig: %+v", rz.ReverseLookupConfig)
	}
	if _, err := svc.ResourceRecordSets.Create(project, "rev", &dnsv1.ResourceRecordSet{Name: "4.3.2.35.in-addr.arpa.", Type: "PTR", Ttl: 30,
		Rrdatas: []string{"x.example."}}).Do(); err == nil {
		t.Error("a record in a managed reverse lookup zone")
	}
	// A private zone less specific than 10.in-addr.arpa. does not hide
	// Compute Engine's PTRs; one as specific does.
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "arpa", DnsName: "in-addr.arpa.", Visibility: "private", Description: "", PrivateVisibilityConfig: nets})
	addr := resolver3(t, s, nil, nxdomainUpstream(t), internalDNS)
	if got := ptrOf(query(t, addr, "2.0.128.10.in-addr.arpa.", mdns.TypePTR, vm(1))); got != "vm-1.us-central1-a.c.p1.internal." {
		t.Errorf("internal PTR under a less specific zone: %q", got)
	}
	if got := ptrOf(query(t, addr, "3.2.1.35.in-addr.arpa.", mdns.TypePTR, vm(1))); got != "vm-pub.us-central1-a.c.p1.internal." {
		t.Errorf("managed reverse zone PTR: %q", got)
	}
	if got := firstA(query(t, addr, "vm-1.us-central1-a.c.p1.internal.", mdns.TypeA, vm(1))); got != "10.128.0.2" {
		t.Errorf("internal name: %q", got)
	}
	if m := query(t, addr, "nope.us-central1-a.c.p1.internal.", mdns.TypeA, vm(1)); m.Rcode != mdns.RcodeNameError {
		t.Errorf("unknown internal name: %v", m)
	}
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "ten", DnsName: "10.in-addr.arpa.", Visibility: "private", Description: "", PrivateVisibilityConfig: nets})
	if _, err := svc.ResourceRecordSets.Create(project, "ten", &dnsv1.ResourceRecordSet{Name: "2.0.128.10.in-addr.arpa.", Type: "PTR", Ttl: 30,
		Rrdatas: []string{"mine.example."}}).Do(); err != nil {
		t.Fatal(err)
	}
	if got := ptrOf(query(t, addr, "2.0.128.10.in-addr.arpa.", mdns.TypePTR, vm(1))); got != "mine.example." {
		t.Errorf("a private zone as specific as 10.in-addr.arpa. wins: %q", got)
	}
	// A private zone of the internal name wins over internal DNS.
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "int", DnsName: "c.p1.internal.", Visibility: "private", Description: "", PrivateVisibilityConfig: nets})
	if _, err := svc.ResourceRecordSets.Create(project, "int", &dnsv1.ResourceRecordSet{Name: "vm-1.us-central1-a.c.p1.internal.", Type: "A", Ttl: 30,
		Rrdatas: []string{"10.99.0.1"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if got := firstA(query(t, addr, "vm-1.us-central1-a.c.p1.internal.", mdns.TypeA, vm(1))); got != "10.99.0.1" {
		t.Errorf("private zone over internal DNS: %q", got)
	}
}

func TestDNS64(t *testing.T) {
	s, svc := newRound3Server(t)
	nets := &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "p", DnsName: "corp.internal.", Visibility: "private", Description: "", PrivateVisibilityConfig: nets})
	for _, r := range []*dnsv1.ResourceRecordSet{
		{Name: "v4.corp.internal.", Type: "A", Ttl: 30, Rrdatas: []string{"192.0.2.33"}},
		{Name: "v6.corp.internal.", Type: "AAAA", Ttl: 30, Rrdatas: []string{"2001:db8::1"}},
		{Name: "v6.corp.internal.", Type: "A", Ttl: 30, Rrdatas: []string{"192.0.2.34"}},
	} {
		if _, err := svc.ResourceRecordSets.Create(project, "p", r).Do(); err != nil {
			t.Fatal(err)
		}
	}
	p, err := svc.Policies.Create(project, &dnsv1.Policy{Name: "dns64", Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: netURL("net-a")}},
		Dns64Config: &dnsv1.PolicyDns64Config{Scope: &dnsv1.PolicyDns64ConfigScope{AllQueries: true}}}).Do()
	if err != nil || p.Dns64Config.Kind != "dns#policyDns64Config" || !p.Dns64Config.Scope.AllQueries {
		t.Fatalf("policy: %+v %v", p, err)
	}
	addr := resolver3(t, s, nil, staticUpstream(t, map[string]string{"ext.cloudburrow.dev.": "198.51.100.9"}), nil)
	aaaa := func(n int, name string) string {
		m := query(t, addr, name, mdns.TypeAAAA, vm(n))
		if v := rrsOf[*mdns.AAAA](m.Answer); len(v) > 0 {
			return v[0].AAAA.String()
		}
		return ""
	}
	if got := aaaa(3, "v4.corp.internal."); got != "64:ff9b::c000:221" {
		t.Errorf("IPv6-only VM, A only: %q", got)
	}
	if got := aaaa(3, "v6.corp.internal."); got != "2001:db8::1" {
		t.Errorf("IPv6-only VM, AAAA exists: %q", got)
	}
	if got := aaaa(3, "ext.cloudburrow.dev."); got != "64:ff9b::c633:6409" {
		t.Errorf("IPv6-only VM, public name: %q", got)
	}
	if got := aaaa(1, "v4.corp.internal."); got != "" {
		t.Errorf("dual-stack VM synthesized: %q", got)
	}
}

func TestZoneIAMThroughTheClient(t *testing.T) {
	_, svc := newRound3Server(t)
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "example.com.", Description: ""})
	p, err := svc.ManagedZones.GetIamPolicy("projects/p1/managedZones/z", &dnsv1.GoogleIamV1GetIamPolicyRequest{}).Do()
	if err != nil || len(p.Bindings) != 0 || p.Etag == "" {
		t.Fatalf("get: %+v %v", p, err)
	}
	set, err := svc.ManagedZones.SetIamPolicy("projects/p1/managedZones/z", &dnsv1.GoogleIamV1SetIamPolicyRequest{Policy: &dnsv1.GoogleIamV1Policy{
		Etag: p.Etag, Bindings: []*dnsv1.GoogleIamV1Binding{{Role: "roles/dns.reader", Members: []string{"user:a@example.com"}}}}}).Do()
	if err != nil || len(set.Bindings) != 1 || set.Etag == p.Etag {
		t.Fatalf("set: %+v %v", set, err)
	}
	// A stale etag is refused.
	if _, err := svc.ManagedZones.SetIamPolicy("projects/p1/managedZones/z", &dnsv1.GoogleIamV1SetIamPolicyRequest{Policy: &dnsv1.GoogleIamV1Policy{
		Etag: p.Etag}}).Do(); err == nil {
		t.Error("a stale etag was taken")
	}
	// By the zone's ID too.
	z, _ := svc.ManagedZones.Get(project, "z").Do()
	byID, err := svc.ManagedZones.GetIamPolicy(fmt.Sprintf("projects/p1/managedZones/%d", z.Id), &dnsv1.GoogleIamV1GetIamPolicyRequest{}).Do()
	if err != nil || len(byID.Bindings) != 1 {
		t.Errorf("by ID: %+v %v", byID, err)
	}
	tp, err := svc.ManagedZones.TestIamPermissions("projects/p1/managedZones/z", &dnsv1.GoogleIamV1TestIamPermissionsRequest{
		Permissions: []string{"dns.managedZones.get", "dns.resourceRecordSets.list", "compute.instances.get"}}).Do()
	if err != nil || len(tp.Permissions) != 2 {
		t.Errorf("test: %+v %v", tp, err)
	}
	if _, err := svc.ManagedZones.GetIamPolicy("projects/p1/managedZones/nope", &dnsv1.GoogleIamV1GetIamPolicyRequest{}).Do(); err == nil {
		t.Error("a missing zone's policy")
	} else if code, _ := apiErr(err); code != 404 {
		t.Errorf("missing zone: %v", err)
	}
}

func TestOutboundEndpointsAndLocations(t *testing.T) {
	s, svc := newRound3Server(t)
	locs, err := svc.Locations.List("projects/p1").Do()
	if err != nil || len(locs.Locations) == 0 {
		t.Fatalf("locations: %+v %v", locs, err)
	}
	if l, err := svc.Locations.Get("projects/p1/locations/us-central1").Do(); err != nil || l.LocationId != "us-central1" {
		t.Errorf("location: %+v %v", l, err)
	}
	if _, err := svc.Locations.Get("projects/p1/locations/mars-1").Do(); err == nil {
		t.Error("an unknown location")
	}
	parent := "projects/p1/locations/us-central1"
	op, err := svc.OutboundEndpoints.Create(parent, &dnsv1.OutboundEndpoint{Network: netURL("net-a"),
		Subnetwork: "projects/p1/regions/us-central1/subnetworks/proxy", Description: "first"}).OutboundEndpointId("oe1").Do()
	if err != nil || !op.Done || !strings.HasPrefix(op.Name, parent+"/operations/") {
		t.Fatalf("create: %+v %v", op, err)
	}
	e, err := svc.OutboundEndpoints.Get(parent + "/outboundEndpoints/oe1").Do()
	if err != nil || e.EndpointIp == "" || !strings.HasSuffix(e.Subnetwork, "/subnetworks/proxy") || e.Description != "first" {
		t.Fatalf("get: %+v %v", e, err)
	}
	if _, err := svc.OutboundEndpoints.Create(parent, &dnsv1.OutboundEndpoint{Network: netURL("net-a"),
		Subnetwork: "projects/p1/regions/us-central1/subnetworks/plain"}).OutboundEndpointId("oe2").Do(); err == nil {
		t.Error("an endpoint outside a proxy-only subnet")
	}
	if _, err := svc.OutboundEndpoints.Create(parent, &dnsv1.OutboundEndpoint{Network: netURL("net-a"),
		Subnetwork: "projects/p1/regions/us-central1/subnetworks/proxy"}).OutboundEndpointId("oe1").Do(); err == nil {
		t.Error("a duplicate endpoint")
	}
	for i := 2; i <= MaxEndpointsPerRegion; i++ {
		if _, err := svc.OutboundEndpoints.Create(parent, &dnsv1.OutboundEndpoint{Network: netURL("net-a"),
			Subnetwork: "projects/p1/regions/us-central1/subnetworks/proxy"}).OutboundEndpointId(fmt.Sprintf("oe%d", i)).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.OutboundEndpoints.Create(parent, &dnsv1.OutboundEndpoint{Network: netURL("net-a"),
		Subnetwork: "projects/p1/regions/us-central1/subnetworks/proxy"}).OutboundEndpointId("oe11").Do(); err == nil {
		t.Error("an 11th endpoint in a region")
	}
	l, err := svc.OutboundEndpoints.List(parent).Do()
	if err != nil || len(l.OutboundEndpoints) != MaxEndpointsPerRegion {
		t.Errorf("list: %v %v", l, err)
	}
	pop, err := svc.OutboundEndpoints.Patch(parent+"/outboundEndpoints/oe1", &dnsv1.OutboundEndpoint{Description: "second"}).UpdateMask("description").Do()
	if err != nil || !pop.Done {
		t.Fatalf("patch: %v", err)
	}
	if e, _ := svc.OutboundEndpoints.Get(parent + "/outboundEndpoints/oe1").Do(); e.Description != "second" {
		t.Errorf("patched: %+v", e)
	}
	if _, err := svc.OutboundEndpoints.Patch(parent+"/outboundEndpoints/oe1", &dnsv1.OutboundEndpoint{EndpointIp: "10.129.0.99"}).UpdateMask("endpointIp").Do(); err == nil {
		t.Error("endpointIp changed")
	}
	ops, err := svc.Operations.List(parent).Do()
	if err != nil || len(ops.Operations) < MaxEndpointsPerRegion+1 {
		t.Errorf("operations: %v %v", ops, err)
	}
	if got, err := svc.Operations.Get(op.Name).Do(); err != nil || got.Name != op.Name {
		t.Errorf("operation: %+v %v", got, err)
	}
	// A forwarding zone through the endpoint: private targets only; the
	// endpoint is in use until the zone goes.
	oe := "projects/p1/locations/us-central1/outboundEndpoints/oe1"
	fwd := &dnsv1.ManagedZone{Name: "fwd", DnsName: "onprem.example.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}},
		ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{
			TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "8.8.8.8"}},
			OutboundEndpoints: []*dnsv1.ManagedZoneForwardingConfigOutboundEndpoint{{Name: oe}}}}
	if _, err := svc.ManagedZones.Create(project, fwd).Do(); err == nil {
		t.Error("a public target through an outbound endpoint")
	}
	fwd.ForwardingConfig.TargetNameServers[0].Ipv4Address = "10.70.0.53"
	if _, err := svc.ManagedZones.Create(project, fwd).Do(); err != nil {
		t.Fatal(err)
	}
	ft := &fakeTarget{addr: "10.70.1.1"}
	var srcs []string
	var mu sync.Mutex
	r := s.NewResolver(ResolverOptions{Addr: "127.0.0.1:0", Upstream: []string{nxdomainUpstream(t)},
		Exchange: func(ctx context.Context, m *mdns.Msg, tg Target) (*mdns.Msg, error) {
			mu.Lock()
			srcs = append(srcs, tg.Source)
			mu.Unlock()
			return ft.exchange(ctx, m, tg)
		},
		Pod: func(ip net.IP) (PodInfo, bool) {
			return PodInfo{Network: netURL("net-a"), Instance: "vm-1", Zone: "us-central1-a", Project: "p1"}, ip.String() == "10.244.0.1"
		}})
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	if got := firstA(query(t, r.Addr(), "db.onprem.example.", mdns.TypeA, vm(1))); got != "10.70.1.1" {
		t.Errorf("forwarded: %q", got)
	}
	mu.Lock()
	if len(srcs) == 0 || srcs[len(srcs)-1] != e.EndpointIp {
		t.Errorf("source: %v, want %s", srcs, e.EndpointIp)
	}
	mu.Unlock()
	if _, err := svc.OutboundEndpoints.Delete(oe).Do(); err == nil {
		t.Error("an endpoint in use was deleted")
	}
	if err := svc.ManagedZones.Delete(project, "fwd").Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.OutboundEndpoints.Delete(oe).Do(); err != nil {
		t.Errorf("delete: %v", err)
	}
}

// TestV2ZoneIAMPaths: gcloud beta's managed zone IAM methods on the v2
// path, and the same joined to the v1 override, reach the v1 methods;
// since round 7 every v2 path below a location (a zone's service's too)
// is checked on its v1 path.
func TestV2ZoneIAMPaths(t *testing.T) {
	for path, want := range map[string]string{
		"/dns/v2/projects/p/locations/global/managedZones/z:getIamPolicy":        "/dns/v1/projects/p/managedZones/z:getIamPolicy",
		"/dns/v1/dns/v2/projects/p/locations/global/managedZones/z:setIamPolicy": "/dns/v1/projects/p/managedZones/z:setIamPolicy",
		"/dns/v2/projects/p/locations/us-east1-b/managedZones/z:getIamPolicy":    "/dns/v1/projects/p/managedZones/z:getIamPolicy",
		"/dns/v2/projects/p/locations/global/managedZones/z":                     "/dns/v1/projects/p/managedZones/z",
		"/dns/v1/projects/p/managedZones/z:getIamPolicy":                         "",
	} {
		got, ok := V1Path(path)
		if (want == "") == ok || got != want {
			t.Errorf("V1Path(%s) = %q %v; want %q", path, got, ok, want)
		}
	}
}
