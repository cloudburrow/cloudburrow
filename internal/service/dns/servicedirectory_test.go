package dns

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
)

// fakeDirectory is a Service Directory of one namespace.
type fakeDirectory struct {
	name     string
	deleted  string
	services []SDService
}

func (f *fakeDirectory) Namespace(u string) (string, string, bool) {
	rel := u[strings.Index(u, "projects/"):]
	if rel != f.name || f.deleted != "" {
		return "", "", false
	}
	return rel, strings.Split(rel, "/")[1], true
}

func (f *fakeDirectory) Deleted(string) string { return f.deleted }

func (f *fakeDirectory) Services(name string) []SDService {
	if name != f.name || f.deleted != "" {
		return nil
	}
	return f.services
}

func TestServiceDirectoryZones(t *testing.T) {
	const ns = "projects/p1/locations/us-east1/namespaces/shop"
	dir := &fakeDirectory{name: ns, services: []SDService{
		{ID: "payments", Endpoints: []SDEndpoint{{ID: "a", Address: "10.0.0.1", Port: 8443}, {ID: "b", Address: "2001:db8::2", Port: 9443},
			{ID: "noaddr", Port: 1}}},
	}}
	s, err := New(Options{Networks: testNetworks, ServiceDirectory: dir})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(NewRESTHandler(s, nil))
	t.Cleanup(ts.Close)
	svc, err := dnsv1.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	sdc := func(u string) *dnsv1.ManagedZoneServiceDirectoryConfig {
		return &dnsv1.ManagedZoneServiceDirectoryConfig{Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{NamespaceUrl: u}}
	}
	pvc := &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}
	// Refusals: public, a namespace that does not exist, another project's.
	for name, mz := range map[string]*dnsv1.ManagedZone{
		"public":  {Name: "sd-pub", DnsName: "shop.example.", Description: "", ServiceDirectoryConfig: sdc(SDURLPrefix + ns)},
		"missing": {Name: "sd-x", DnsName: "shop.example.", Description: "", Visibility: "private", PrivateVisibilityConfig: pvc, ServiceDirectoryConfig: sdc(SDURLPrefix + ns + "x")},
	} {
		if _, err := svc.ManagedZones.Create(project, mz).Do(); func() int { c, _ := apiErr(err); return c }() != 400 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := svc.ManagedZones.Create("p2", &dnsv1.ManagedZone{Name: "sd-other", DnsName: "shop.example.", Description: "", Visibility: "private",
		ServiceDirectoryConfig: sdc(ns)}).Do(); func() int { c, _ := apiErr(err); return c }() != 400 {
		t.Errorf("another project's namespace: %v", err)
	}
	mz := mustZone(t, svc, &dnsv1.ManagedZone{Name: "sd", DnsName: "shop.example.", Description: "", Visibility: "private",
		PrivateVisibilityConfig: pvc, ServiceDirectoryConfig: sdc("http://127.0.0.1:1/servicedirectory/v1/" + ns)})
	if got := mz.ServiceDirectoryConfig.Namespace.NamespaceUrl; got != SDURLPrefix+ns {
		t.Errorf("namespaceUrl = %q", got)
	}
	if _, err := svc.ManagedZones.Create(project, &dnsv1.ManagedZone{Name: "sd2", DnsName: "shop2.example.", Description: "", Visibility: "private",
		ServiceDirectoryConfig: sdc(ns)}).Do(); func() int { c, _ := apiErr(err); return c }() != 400 {
		t.Errorf("a second zone of one namespace: %v", err)
	}
	if _, err := svc.ResourceRecordSets.Create(project, "sd", &dnsv1.ResourceRecordSet{Name: "x.shop.example.", Type: "A", Ttl: 30, Rrdatas: []string{"10.9.9.9"}}).Do(); func() int { c, _ := apiErr(err); return c }() != 400 {
		t.Errorf("a record of one's own: %v", err)
	}
	if _, err := svc.ManagedZones.Patch(project, "sd", &dnsv1.ManagedZone{ServiceDirectoryConfig: sdc(SDURLPrefix + "projects/p1/locations/us-east1/namespaces/other")}).Do(); func() int { c, _ := apiErr(err); return c }() != 400 {
		t.Errorf("rebinding the namespace: %v", err)
	}
	if _, err := svc.ManagedZones.Patch(project, "sd", &dnsv1.ManagedZone{Description: "d", ServiceDirectoryConfig: sdc(ns)}).Do(); err != nil {
		t.Errorf("a patch naming the same namespace: %v", err)
	}

	addr := resolverFor(t, s, []string{"127.0.0.1:1"})
	vm := &mdns.EDNS0_SUBNET{Code: mdns.EDNS0SUBNET, Family: 1, SourceNetmask: 32, Address: net.ParseIP("10.244.0.5").To4()}
	a := query(t, addr, "payments.shop.example.", mdns.TypeA, vm)
	if len(a.Answer) != 1 || a.Answer[0].(*mdns.A).A.String() != "10.0.0.1" {
		t.Errorf("A: %v", a)
	}
	if m := query(t, addr, "payments.shop.example.", mdns.TypeAAAA, vm); len(m.Answer) != 1 {
		t.Errorf("AAAA: %v", m)
	}
	if m := query(t, addr, "b.payments.shop.example.", mdns.TypeAAAA, vm); len(m.Answer) != 1 {
		t.Errorf("an endpoint's AAAA: %v", m)
	}
	srv := query(t, addr, "_payments._tcp.payments.shop.example.", mdns.TypeSRV, vm)
	if len(srv.Answer) != 2 {
		t.Fatalf("SRV: %v", srv)
	}
	ports := map[string]uint16{}
	for _, r := range srv.Answer {
		v := r.(*mdns.SRV)
		ports[v.Target] = v.Port
	}
	if ports["a.payments.shop.example."] != 8443 || ports["b.payments.shop.example."] != 9443 {
		t.Errorf("SRV targets: %v", ports)
	}
	if m := query(t, addr, "_payments._tcp.a.payments.shop.example.", mdns.TypeSRV, vm); len(m.Answer) != 1 {
		t.Errorf("an endpoint's SRV: %v", m)
	}
	if m := query(t, addr, "noaddr.payments.shop.example.", mdns.TypeA, vm); m.Rcode != mdns.RcodeNameError {
		t.Errorf("an endpoint without an address: %v", m)
	}
	if m := query(t, addr, "shop.example.", mdns.TypeSOA, vm); len(m.Answer) != 1 {
		t.Errorf("SOA: %v", m)
	}
	// The namespace deleted: the zone stays, its names NXDOMAIN, its
	// namespace showing when.
	dir.deleted = "2026-12-01T10:00:00Z"
	if m := query(t, addr, "payments.shop.example.", mdns.TypeA, vm); m.Rcode != mdns.RcodeNameError {
		t.Errorf("after the namespace's deletion: %v", m)
	}
	got, err := svc.ManagedZones.Get(project, "sd").Do()
	if err != nil || got.ServiceDirectoryConfig.Namespace.DeletionTime != dir.deleted {
		t.Errorf("zone after the namespace's deletion: %+v %v", got.ServiceDirectoryConfig.Namespace, err)
	}
}

func TestServiceDirectoryZonesWithoutServiceDirectory(t *testing.T) {
	_, svc := newTestServer(t, "")
	_, err := svc.ManagedZones.Create(project, &dnsv1.ManagedZone{Name: "sd", DnsName: "x.example.", Description: "", Visibility: "private",
		ServiceDirectoryConfig: &dnsv1.ManagedZoneServiceDirectoryConfig{Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{
			NamespaceUrl: SDURLPrefix + "projects/p1/locations/us-east1/namespaces/n"}}}).Do()
	if c, _ := apiErr(err); c != 501 {
		t.Errorf("without Service Directory: %v", err)
	}
}
