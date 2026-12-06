package dns

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const project = "p1"

// testNetworks knows the networks "net-a" and "net-b" of every project.
func testNetworks(url, project string) (string, bool) {
	name := url[strings.LastIndex(url, "/")+1:]
	p := project
	if i := strings.Index(url, "projects/"); i >= 0 {
		p = strings.Split(url[i+len("projects/"):], "/")[0]
	}
	if name != "net-a" && name != "net-b" && name != "net-c" && name != "net-d" {
		return "", false
	}
	return "projects/" + p + "/global/networks/" + name, true
}

func newTestServer(t *testing.T, state string) (*Server, *dnsv1.Service) {
	t.Helper()
	s, err := New(Options{State: state, Networks: testNetworks,
		Clusters: func(name string) bool { return name == "projects/p1/locations/us-central1/clusters/c1" }})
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

func apiErr(err error) (int, string) {
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		r := ""
		if len(ge.Errors) > 0 {
			r = ge.Errors[0].Reason
		}
		return ge.Code, r
	}
	return 0, ""
}

func mustZone(t *testing.T, svc *dnsv1.Service, mz *dnsv1.ManagedZone) *dnsv1.ManagedZone {
	t.Helper()
	out, err := svc.ManagedZones.Create(project, mz).Do()
	if err != nil {
		t.Fatalf("create %s: %v", mz.Name, err)
	}
	return out
}

func TestManagedZonesThroughTheClient(t *testing.T) {
	_, svc := newTestServer(t, "")
	z := mustZone(t, svc, &dnsv1.ManagedZone{Name: "pub", DnsName: "example.com.", Description: "d", Labels: map[string]string{"env": "dev"}})
	if z.Kind != "dns#managedZone" || z.Id == 0 || z.Visibility != "public" || len(z.NameServers) != 4 ||
		!strings.HasSuffix(z.NameServers[0], ".googledomains.com.") || z.CreationTime == "" {
		t.Fatalf("created zone: %+v", z)
	}
	got, err := svc.ManagedZones.Get(project, "pub").Do()
	if err != nil || got.Id != z.Id {
		t.Fatalf("get: %v %v", got, err)
	}
	// By ID too.
	if byID, err := svc.ManagedZones.Get(project, strconv.FormatUint(got.Id, 10)).Do(); err != nil || byID.Name != "pub" {
		t.Fatalf("get by ID: %v %v", byID, err)
	}
	// The apex NS and SOA, and change 0.
	rr, err := svc.ResourceRecordSets.List(project, "pub").Do()
	if err != nil || len(rr.Rrsets) != 2 || rr.Rrsets[0].Type != "NS" || rr.Rrsets[1].Type != "SOA" || rr.Rrsets[1].Ttl != 21600 ||
		!strings.Contains(rr.Rrsets[1].Rrdatas[0], "cloud-dns-hostmaster.google.com. 1 21600 3600 259200 300") {
		t.Fatalf("apex record sets: %+v %v", rr, err)
	}
	ch, err := svc.Changes.Get(project, "pub", "0").Do()
	if err != nil || len(ch.Additions) != 2 || ch.Status != "done" {
		t.Fatalf("change 0: %+v %v", ch, err)
	}
	for _, c := range []struct {
		name string
		mz   *dnsv1.ManagedZone
		code int
		why  string
	}{
		{"duplicate", &dnsv1.ManagedZone{Name: "pub", DnsName: "other.com.", Description: ""}, 409, "alreadyExists"},
		{"bad name", &dnsv1.ManagedZone{Name: "Bad_Name", DnsName: "x.com.", Description: ""}, 400, "invalidFieldValue"},
		{"relative DNS name", &dnsv1.ManagedZone{Name: "rel", DnsName: "example.org", Description: ""}, 400, "invalid"},
		{"no DNS name", &dnsv1.ManagedZone{Name: "nodns", Description: ""}, 400, "required"},
		{"unknown network", &dnsv1.ManagedZone{Name: "priv", DnsName: "corp.internal.", Visibility: "private", Description: "",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "projects/p1/global/networks/nope"}}}}, 400, "invalid"},
		{"forwarding without targets", &dnsv1.ManagedZone{Name: "fwd", DnsName: "fwd.internal.", Visibility: "private", Description: "",
			ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{}}, 400, "required"},
		{"public reverse lookup", &dnsv1.ManagedZone{Name: "rev", DnsName: "10.in-addr.arpa.", Description: "",
			ReverseLookupConfig: &dnsv1.ManagedZoneReverseLookupConfig{}}, 400, "invalid"},
		{"bad label", &dnsv1.ManagedZone{Name: "lbl", DnsName: "l.com.", Description: "", Labels: map[string]string{"Env": "x"}}, 400, "invalid"},
	} {
		_, err := svc.ManagedZones.Create(project, c.mz).Do()
		if code, why := apiErr(err); code != c.code || why != c.why {
			t.Errorf("%s: %d %s (%v), want %d %s", c.name, code, why, err, c.code, c.why)
		}
	}
	// A private zone on a network, its URL returned as Compute's.
	p := mustZone(t, svc, &dnsv1.ManagedZone{Name: "priv", DnsName: "corp.internal.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}})
	if p.NameServers[0] != PrivateNameServer || p.PrivateVisibilityConfig.Networks[0].NetworkUrl != "https://www.googleapis.com/compute/v1/projects/p1/global/networks/net-a" {
		t.Fatalf("private zone: %+v", p.PrivateVisibilityConfig.Networks[0])
	}
	// The same DNS name on the same network is refused; on another network it is not.
	_, err = svc.ManagedZones.Create(project, &dnsv1.ManagedZone{Name: "priv2", DnsName: "corp.internal.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}}).Do()
	if code, why := apiErr(err); code != 400 || why != "managedZoneDnsNameNotAvailable" {
		t.Errorf("overlapping private zone: %v", err)
	}
	// Patch: the description and the bindings; the DNS name is fixed.
	op, err := svc.ManagedZones.Patch(project, "priv", &dnsv1.ManagedZone{Description: "new",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-b"}}}}).Do()
	if err != nil || op.Status != "done" || op.ZoneContext.NewValue.Description != "new" || op.ZoneContext.OldValue.Description != "" {
		t.Fatalf("patch: %+v %v", op, err)
	}
	if got, err := svc.ManagedZoneOperations.Get(project, "priv", op.Id).Do(); err != nil || got.Type != "update" {
		t.Fatalf("operation: %+v %v", got, err)
	}
	if _, err := svc.ManagedZones.Patch(project, "priv", &dnsv1.ManagedZone{DnsName: "other.internal."}).Do(); err == nil {
		t.Error("patching the DNS name was accepted")
	}
	list, err := svc.ManagedZones.List(project).DnsName("corp.internal.").Do()
	if err != nil || len(list.ManagedZones) != 1 || list.ManagedZones[0].Name != "priv" {
		t.Fatalf("list by DNS name: %+v %v", list, err)
	}
	// Not empty: refused; emptied: deleted.
	if _, err := svc.ResourceRecordSets.Create(project, "pub", &dnsv1.ResourceRecordSet{Name: "www.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if err := svc.ManagedZones.Delete(project, "pub").Do(); err == nil {
		t.Fatal("deleting a zone with records succeeded")
	} else if code, why := apiErr(err); code != 400 || why != "containerNotEmpty" {
		t.Fatalf("delete non-empty: %v", err)
	}
	if _, err := svc.ResourceRecordSets.Delete(project, "pub", "www.example.com.", "A").Do(); err != nil {
		t.Fatal(err)
	}
	if err := svc.ManagedZones.Delete(project, "pub").Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ManagedZones.Get(project, "pub").Do(); func() int { c, _ := apiErr(err); return c }() != 404 {
		t.Fatalf("get after delete: %v", err)
	}
}

func TestChangesAreAtomicAndDeletionsMatchExactly(t *testing.T) {
	_, svc := newTestServer(t, "")
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "example.com.", Description: ""})
	add := func(adds, dels []*dnsv1.ResourceRecordSet) (*dnsv1.Change, error) {
		return svc.Changes.Create(project, "z", &dnsv1.Change{Additions: adds, Deletions: dels}).Do()
	}
	a := &dnsv1.ResourceRecordSet{Name: "www.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1", "192.0.2.2"}}
	if ch, err := add([]*dnsv1.ResourceRecordSet{a}, nil); err != nil || ch.Id != "1" || ch.Status != "done" {
		t.Fatalf("add: %+v %v", ch, err)
	}
	for _, c := range []struct {
		name       string
		adds, dels []*dnsv1.ResourceRecordSet
		code       int
		why        string
	}{
		{"duplicate addition", []*dnsv1.ResourceRecordSet{a}, nil, 409, "alreadyExists"},
		{"deletion with another TTL", nil, []*dnsv1.ResourceRecordSet{{Name: a.Name, Type: "A", Ttl: 60, Rrdatas: a.Rrdatas}}, 412, "conditionNotMet"},
		{"deletion with fewer records", nil, []*dnsv1.ResourceRecordSet{{Name: a.Name, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}}}, 412, "conditionNotMet"},
		{"deletion of nothing", nil, []*dnsv1.ResourceRecordSet{{Name: "no.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}}}, 404, "notFound"},
		// The valid addition is not applied with the failing deletion.
		{"atomic", []*dnsv1.ResourceRecordSet{{Name: "new.example.com.", Type: "A", Ttl: 1, Rrdatas: []string{"192.0.2.9"}}},
			[]*dnsv1.ResourceRecordSet{{Name: a.Name, Type: "A", Ttl: 1, Rrdatas: a.Rrdatas}}, 412, "conditionNotMet"},
		{"CNAME beside A", []*dnsv1.ResourceRecordSet{{Name: a.Name, Type: "CNAME", Ttl: 300, Rrdatas: []string{"x.example.net."}}}, nil, 400, "cnameResourceRecordSetConflict"},
		{"CNAME at the apex", []*dnsv1.ResourceRecordSet{{Name: "example.com.", Type: "CNAME", Ttl: 300, Rrdatas: []string{"x.example.net."}}}, nil, 400, "recordTypeDisallowedAtZoneApex"},
		{"two CNAME records", []*dnsv1.ResourceRecordSet{{Name: "c.example.com.", Type: "CNAME", Ttl: 300, Rrdatas: []string{"a.example.net.", "b.example.net."}}}, nil, 400, "invalidRecordCount"},
		{"SOA below the apex", []*dnsv1.ResourceRecordSet{{Name: "s.example.com.", Type: "SOA", Ttl: 300, Rrdatas: []string{"ns. host. 1 2 3 4 5"}}}, nil, 400, "invalidZoneApex"},
		{"wildcard NS", []*dnsv1.ResourceRecordSet{{Name: "*.example.com.", Type: "NS", Ttl: 300, Rrdatas: []string{"ns.example.net."}}}, nil, 400, "wildcardNotAllowed"},
		{"bad A data", []*dnsv1.ResourceRecordSet{{Name: "b.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"1.2.3"}}}, nil, 400, "invalid"},
		{"relative CNAME target", []*dnsv1.ResourceRecordSet{{Name: "r.example.com.", Type: "CNAME", Ttl: 300, Rrdatas: []string{"www"}}}, nil, 400, "invalid"},
		{"outside the zone", []*dnsv1.ResourceRecordSet{{Name: "www.example.org.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}}}, nil, 400, "invalid"},
		{"unknown type", []*dnsv1.ResourceRecordSet{{Name: "u.example.com.", Type: "WKS", Ttl: 300, Rrdatas: []string{"x"}}}, nil, 400, "invalid"},
		{"negative TTL", []*dnsv1.ResourceRecordSet{{Name: "t.example.com.", Type: "A", Ttl: -1, Rrdatas: []string{"192.0.2.1"}}}, nil, 400, "invalid"},
		{"no records", []*dnsv1.ResourceRecordSet{{Name: "e.example.com.", Type: "A", Ttl: 300}}, nil, 400, "required"},
		{"ALIAS below the apex", []*dnsv1.ResourceRecordSet{{Name: "al.example.com.", Type: "ALIAS", Ttl: 300, Rrdatas: []string{"x.example.net."}}}, nil, 400, "invalid"},
		{"DNSKEY with DNSSEC off", []*dnsv1.ResourceRecordSet{{Name: "example.com.", Type: "DNSKEY", Ttl: 300, Rrdatas: []string{"257 3 8 AwEAAQ=="}}}, nil, 400, "invalid"},
	} {
		_, err := add(c.adds, c.dels)
		if code, why := apiErr(err); code != c.code || why != c.why {
			t.Errorf("%s: %d %s (%v), want %d %s", c.name, code, why, err, c.code, c.why)
		}
	}
	if _, err := svc.ResourceRecordSets.Get(project, "z", "new.example.com.", "A").Do(); err == nil {
		t.Error("a failed change's addition was applied")
	}
	// Deleting the apex SOA without a replacement is refused; replacing it
	// (a new serial, as gcloud's transactions do) is not.
	soa, _ := svc.ResourceRecordSets.Get(project, "z", "example.com.", "SOA").Do()
	if _, err := add(nil, []*dnsv1.ResourceRecordSet{soa}); func() string { _, w := apiErr(err); return w }() != "invalidZoneApex" {
		t.Errorf("SOA deletion: %v", err)
	}
	next := *soa
	next.Rrdatas = []string{strings.Replace(soa.Rrdatas[0], " 1 21600", " 2 21600", 1)}
	if _, err := add([]*dnsv1.ResourceRecordSet{&next}, []*dnsv1.ResourceRecordSet{soa}); err != nil {
		t.Fatalf("SOA replacement: %v", err)
	}
	// Every standard type.
	types := []*dnsv1.ResourceRecordSet{
		{Name: "v6.example.com.", Type: "AAAA", Rrdatas: []string{"2001:db8::1"}},
		{Name: "example.com.", Type: "CAA", Rrdatas: []string{`0 issue "letsencrypt.org"`}},
		{Name: "alias.example.com.", Type: "CNAME", Rrdatas: []string{"www.example.com."}},
		{Name: "child.example.com.", Type: "DS", Rrdatas: []string{"60485 5 1 2BB183AF5F22588179A53B0A98631FAD1A292118"}},
		{Name: "h.example.com.", Type: "HTTPS", Rrdatas: []string{`1 . alpn="h2"`}},
		{Name: "ipsec.example.com.", Type: "IPSECKEY", Rrdatas: []string{"10 1 2 192.0.2.38 AQNRU3mG7TVTO2BkR47usntb102uFJtugbo6BSGvgqt4AQ=="}},
		{Name: "example.com.", Type: "MX", Rrdatas: []string{"10 mail.example.com."}},
		{Name: "naptr.example.com.", Type: "NAPTR", Rrdatas: []string{`100 10 "U" "E2U+sip" "!^.*$!sip:info@example.com!" .`}},
		{Name: "child.example.com.", Type: "NS", Rrdatas: []string{"ns1.example.net."}},
		{Name: "1.2.0.192.example.com.", Type: "PTR", Rrdatas: []string{"www.example.com."}},
		{Name: "example.com.", Type: "SPF", Rrdatas: []string{`"v=spf1 -all"`}},
		{Name: "_sip._tcp.example.com.", Type: "SRV", Rrdatas: []string{"0 5 5060 sip.example.com."}},
		{Name: "ssh.example.com.", Type: "SSHFP", Rrdatas: []string{"2 1 123456789abcdef67890123456789abcdef67890"}},
		{Name: "s.example.com.", Type: "SVCB", Rrdatas: []string{"1 svc.example.net."}},
		{Name: "_443._tcp.example.com.", Type: "TLSA", Rrdatas: []string{"3 1 1 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}},
		{Name: "example.com.", Type: "TXT", Rrdatas: []string{`"hello world"`, "plain"}},
		{Name: "*.wild.example.com.", Type: "A", Rrdatas: []string{"192.0.2.77"}},
	}
	for _, r := range types {
		r.Ttl = 300
		if _, err := svc.ResourceRecordSets.Create(project, "z", r).Do(); err != nil {
			t.Errorf("%s %s: %v", r.Type, r.Name, err)
		}
	}
	// patch replaces the TTL; the change list shows it.
	if r, err := svc.ResourceRecordSets.Patch(project, "z", "www.example.com.", "A", &dnsv1.ResourceRecordSet{Ttl: 60}).Do(); err != nil || r.Ttl != 60 || len(r.Rrdatas) != 2 {
		t.Fatalf("patch: %+v %v", r, err)
	}
	desc, err := svc.Changes.List(project, "z").SortOrder("descending").MaxResults(1).Do()
	if err != nil || len(desc.Changes) != 1 || desc.Changes[0].Deletions[0].Ttl != 300 || desc.NextPageToken == "" {
		t.Fatalf("changes, descending: %+v %v", desc, err)
	}
	all, _ := svc.Changes.List(project, "z").Do()
	if n := len(all.Changes); n != 2+1+len(types)+1 {
		t.Errorf("%d changes", n)
	}
	// Paging the record sets.
	var names []string
	tok := ""
	for {
		page, err := svc.ResourceRecordSets.List(project, "z").MaxResults(5).PageToken(tok).Do()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Rrsets {
			names = append(names, r.Name+r.Type)
		}
		if tok = page.NextPageToken; tok == "" {
			break
		}
	}
	if len(names) != 3+len(types)+0 && len(names) != len(types)+3 {
		t.Errorf("%d record sets paged", len(names))
	}
	if one, err := svc.ResourceRecordSets.List(project, "z").Name("example.com.").Type("MX").Do(); err != nil || len(one.Rrsets) != 1 {
		t.Errorf("list by name and type: %+v %v", one, err)
	}
}

func TestStateSurvivesARestart(t *testing.T) {
	state := filepath.Join(t.TempDir(), "dns.json")
	_, svc := newTestServer(t, state)
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "example.com.", Description: ""})
	if _, err := svc.ResourceRecordSets.Create(project, "z", &dnsv1.ResourceRecordSet{Name: "a.example.com.", Type: "A", Ttl: 5, Rrdatas: []string{"192.0.2.5"}}).Do(); err != nil {
		t.Fatal(err)
	}
	_, svc2 := newTestServer(t, state)
	if r, err := svc2.ResourceRecordSets.Get(project, "z", "a.example.com.", "A").Do(); err != nil || r.Rrdatas[0] != "192.0.2.5" {
		t.Fatalf("after restart: %+v %v", r, err)
	}
}

func TestUnknownFieldsAreRefused(t *testing.T) {
	s, _ := newTestServer(t, "")
	ts := httptest.NewServer(NewRESTHandler(s, nil))
	defer ts.Close()
	resp, _ := http.Post(ts.URL+Prefix+"projects/p1/managedZones", "application/json", strings.NewReader(`{"name":"z","dnsName":"a.com.","description":"","bogus":1}`))
	if resp.StatusCode != 400 {
		t.Errorf("unknown field: %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

// resolverFor starts a resolver of s on loopback where every pod address
// 10.244.0.5 is a VM on net-a and the kind cluster "kind-c1" is c1 on
// net-b.
func resolverFor(t *testing.T, s *Server, upstream []string) string {
	t.Helper()
	r := s.NewResolver(ResolverOptions{Addr: "127.0.0.1:0", Upstream: upstream,
		PodNetwork: func(ip net.IP) (string, bool) {
			if ip.String() == "10.244.0.5" {
				return "projects/p1/global/networks/net-a", true
			}
			return "", false
		},
		Cluster: func(kind string) (string, string, bool) {
			if kind == "kind-c1" {
				return "projects/p1/locations/us-central1/clusters/c1", "projects/p1/global/networks/net-b", true
			}
			return "", "", false
		}})
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	return r.Addr()
}

// exchangeTimeout bounds a test's wait for the resolver's answer. It is a
// deadline for a reply that comes in milliseconds, not a latency check: a
// loaded CI runner can stall the whole test process for seconds, and 3s
// lost TestZonalCloudDNS's first query to one (an i/o timeout on a
// loopback exchange, macOS race shard, main CI run 47703074587).
const exchangeTimeout = 30 * time.Second

func query(t *testing.T, addr, name string, qtype uint16, opts ...mdns.EDNS0) *mdns.Msg {
	t.Helper()
	m := new(mdns.Msg)
	m.SetQuestion(name, qtype)
	if len(opts) > 0 {
		m.SetEdns0(1232, false)
		o := m.IsEdns0()
		o.Option = append(o.Option, opts...)
	}
	c := &mdns.Client{Net: "tcp", Timeout: exchangeTimeout}
	resp, _, err := c.Exchange(m, addr)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return resp
}

func TestAuthoritativeAnswersForPublicZones(t *testing.T) {
	s, svc := newTestServer(t, "")
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "example.com.", Description: ""})
	for _, r := range []*dnsv1.ResourceRecordSet{
		{Name: "www.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}},
		{Name: "alias.example.com.", Type: "CNAME", Ttl: 300, Rrdatas: []string{"www.example.com."}},
		{Name: "*.wild.example.com.", Type: "TXT", Ttl: 300, Rrdatas: []string{`"wild"`}},
		{Name: "sub.example.com.", Type: "NS", Ttl: 300, Rrdatas: []string{"ns1.sub.example.com."}},
		{Name: "ns1.sub.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.53"}},
		{Name: "a.b.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.2"}},
	} {
		if _, err := svc.ResourceRecordSets.Create(project, "z", r).Do(); err != nil {
			t.Fatal(err)
		}
	}
	addr := resolverFor(t, s, nil)
	m := query(t, addr, "www.example.com.", mdns.TypeA)
	if !m.Authoritative || m.Rcode != 0 || len(m.Answer) != 1 || m.Answer[0].(*mdns.A).A.String() != "192.0.2.1" {
		t.Fatalf("A: %v", m)
	}
	m = query(t, addr, "ALIAS.example.com.", mdns.TypeA)
	if len(m.Answer) != 2 || m.Answer[0].Header().Rrtype != mdns.TypeCNAME {
		t.Fatalf("CNAME followed in the zone: %v", m)
	}
	m = query(t, addr, "x.wild.example.com.", mdns.TypeTXT)
	if len(m.Answer) != 1 || m.Answer[0].Header().Name != "x.wild.example.com." {
		t.Fatalf("wildcard: %v", m)
	}
	m = query(t, addr, "nope.example.com.", mdns.TypeA)
	if m.Rcode != mdns.RcodeNameError || len(m.Ns) != 1 || m.Ns[0].Header().Ttl != 300 {
		t.Fatalf("NXDOMAIN: %v", m)
	}
	m = query(t, addr, "www.example.com.", mdns.TypeAAAA)
	if m.Rcode != 0 || len(m.Answer) != 0 || len(m.Ns) != 1 {
		t.Fatalf("NODATA: %v", m)
	}
	m = query(t, addr, "b.example.com.", mdns.TypeA)
	if m.Rcode != 0 || len(m.Answer) != 0 {
		t.Fatalf("empty non-terminal: %v", m)
	}
	m = query(t, addr, "host.sub.example.com.", mdns.TypeA)
	if m.Authoritative || len(m.Ns) != 1 || len(m.Extra) == 0 {
		t.Fatalf("referral: %v", m)
	}
	m = query(t, addr, "www.example.org.", mdns.TypeA)
	if m.Rcode != mdns.RcodeRefused {
		t.Fatalf("not ours: %v", m)
	}
}

func TestPrivateZonesAnswerOnlyTheirNetworksAndClusters(t *testing.T) {
	s, svc := newTestServer(t, "")
	priv := func(name, dnsName string, nets []string, clusters []string) {
		pvc := &dnsv1.ManagedZonePrivateVisibilityConfig{}
		for _, n := range nets {
			pvc.Networks = append(pvc.Networks, &dnsv1.ManagedZonePrivateVisibilityConfigNetwork{NetworkUrl: n})
		}
		for _, c := range clusters {
			pvc.GkeClusters = append(pvc.GkeClusters, &dnsv1.ManagedZonePrivateVisibilityConfigGKECluster{GkeClusterName: c})
		}
		mustZone(t, svc, &dnsv1.ManagedZone{Name: name, DnsName: dnsName, Visibility: "private", Description: "", PrivateVisibilityConfig: pvc})
		if _, err := svc.ResourceRecordSets.Create(project, name, &dnsv1.ResourceRecordSet{Name: "db." + dnsName, Type: "A", Ttl: 30, Rrdatas: []string{"10.0.0.7"}}).Do(); err != nil {
			t.Fatal(err)
		}
	}
	priv("a", "corp.internal.", []string{"net-a"}, nil)
	priv("c", "cluster.internal.", nil, []string{"projects/p1/locations/us-central1/clusters/c1"})
	// An upstream that answers everything NXDOMAIN, standing in for this
	// machine's resolver.
	up := &mdns.Server{Addr: "127.0.0.1:0", Net: "tcp", Handler: mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		m := new(mdns.Msg)
		m.SetRcode(r, mdns.RcodeNameError)
		_ = w.WriteMsg(m)
	})}
	upPC, ln, err := listenUDPAndTCP("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	up.Listener = ln
	go func() { _ = up.ActivateAndServe() }()
	t.Cleanup(func() { _ = up.Shutdown() })
	upU := &mdns.Server{PacketConn: upPC, Handler: up.Handler}
	go func() { _ = upU.ActivateAndServe() }()
	t.Cleanup(func() { _ = upU.Shutdown() })

	if got := s.BoundPrivateZones(); len(got) != 1 || got[0] != "corp.internal." {
		t.Fatalf("bound zones: %v", got)
	}
	if got := s.PrivateZones("projects/p1/global/networks/net-b", "projects/p1/locations/us-central1/clusters/c1"); len(got) != 1 || got[0] != "cluster.internal." {
		t.Fatalf("cluster's zones: %v", got)
	}
	addr := resolverFor(t, s, []string{ln.Addr().String()})
	vmOnA := &mdns.EDNS0_SUBNET{Code: mdns.EDNS0SUBNET, Family: 1, SourceNetmask: 32, Address: net.ParseIP("10.244.0.5").To4()}
	vmElsewhere := &mdns.EDNS0_SUBNET{Code: mdns.EDNS0SUBNET, Family: 1, SourceNetmask: 32, Address: net.ParseIP("10.244.0.9").To4()}
	gke := &mdns.EDNS0_LOCAL{Code: ViewOption, Data: []byte(GKEView + "kind-c1")}

	if m := query(t, addr, "db.corp.internal.", mdns.TypeA, vmOnA); len(m.Answer) != 1 || !m.RecursionAvailable {
		t.Fatalf("VM on the bound network: %v", m)
	}
	if m := query(t, addr, "db.corp.internal.", mdns.TypeA, vmElsewhere); len(m.Answer) != 0 || m.Rcode != mdns.RcodeNameError {
		t.Fatalf("VM on another network: %v", m)
	}
	if m := query(t, addr, "db.cluster.internal.", mdns.TypeA, gke); len(m.Answer) != 1 {
		t.Fatalf("cluster-bound zone from its cluster: %v", m)
	}
	if m := query(t, addr, "db.corp.internal.", mdns.TypeA, gke); len(m.Answer) != 0 {
		t.Fatalf("net-a's zone from a cluster on net-b: %v", m)
	}
	// A private zone is never answered as a public one.
	if m := query(t, addr, "db.corp.internal.", mdns.TypeA); m.Rcode != mdns.RcodeRefused {
		t.Fatalf("private zone without a view: %v", m)
	}
	// Rebinding the zone to net-b makes it the cluster's.
	if _, err := svc.ManagedZones.Patch(project, "a", &dnsv1.ManagedZone{PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{
		Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-b"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if m := query(t, addr, "db.corp.internal.", mdns.TypeA, gke); len(m.Answer) != 1 {
		t.Fatalf("rebound zone from the cluster: %v", m)
	}
	if m := query(t, addr, "db.corp.internal.", mdns.TypeA, vmOnA); len(m.Answer) != 0 {
		t.Fatalf("rebound zone from net-a: %v", m)
	}
}

// TestIntegersAreTakenAsNumbersOrStrings (#2350): Google's JSON front end
// reads an integer from a number or a string alike. Terraform's provider
// patches a zone with its id as a number, and a record set's ttl may come
// as a string.
func TestIntegersAreTakenAsNumbersOrStrings(t *testing.T) {
	s, _ := newTestServer(t, "")
	ts := httptest.NewServer(NewRESTHandler(s, nil))
	defer ts.Close()
	do := func(method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, ts.URL+"/dns/v1/projects/"+project+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, body := do(http.MethodPost, "/managedZones", `{"name":"z","dnsName":"z.example.com.","description":"a"}`)
	if code != http.StatusOK {
		t.Fatalf("create = %d: %s", code, body)
	}
	var mz dnsv1.ManagedZone
	if err := json.Unmarshal([]byte(body), &mz); err != nil || mz.Id == 0 {
		t.Fatalf("created zone %s: %v", body, err)
	}
	if !strings.Contains(body, `"id":"`) {
		t.Errorf("a zone's id is written as a string, as Google's are: %s", body)
	}
	for _, id := range []string{strconv.FormatUint(mz.Id, 10), strconv.Quote(strconv.FormatUint(mz.Id, 10))} {
		if code, body := do(http.MethodPatch, "/managedZones/z", `{"id":`+id+`,"name":"z","dnsName":"z.example.com.","description":"b"}`); code != http.StatusOK {
			t.Errorf("patch with id %s = %d: %s", id, code, body)
		}
	}
	if code, body := do(http.MethodPost, "/managedZones/z/rrsets", `{"name":"a.z.example.com.","type":"A","ttl":"300","rrdatas":["192.0.2.1"]}`); code != http.StatusOK || !strings.Contains(body, `"ttl":300`) {
		t.Errorf("create a record set with ttl as a string = %d: %s", code, body)
	}
	if code, body := do(http.MethodPost, "/managedZones/z/rrsets", `{"name":"b.z.example.com.","type":"A","ttl":"x","rrdatas":["192.0.2.1"]}`); code != http.StatusBadRequest {
		t.Errorf("a ttl that is no number = %d: %s", code, body)
	}
}
