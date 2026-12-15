package dns

import (
	"testing"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
)

// #2755: what nothing of Cloud DNS's answers, of the names that never
// leave the VPC or that public DNS answers NXDOMAIN, is NXDOMAIN here,
// for a VM and for a pod on no network, rather than REFUSED, which sends
// the cluster's CoreDNS to the node's resolver; a public zone's names
// under example.com still answer, and any other name is still REFUSED.
func TestLocalNamesAnsweredNXDomain2755(t *testing.T) {
	s, svc := newTestServer(t, "")
	addr := resolver2(t, s, &fakeTarget{addr: "10.50.0.1"}, true, nil).Addr()
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "pub", DnsName: "pub1.example.com.", Description: ""})
	if _, err := svc.ResourceRecordSets.Create(project, "pub", &dnsv1.ResourceRecordSet{Name: "www.pub1.example.com.", Type: "A", Ttl: 30, Rrdatas: []string{"192.0.2.10"}}).Do(); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		name  string
		qtype uint16
	}{
		{"1.0.244.10.in-addr.arpa.", mdns.TypePTR},
		{"9.8.17.172.in-addr.arpa.", mdns.TypePTR},
		{"5.0.168.192.in-addr.arpa.", mdns.TypePTR},
		{"db.net7123349.internal.", mdns.TypeA},
		{"cloudburrow-host.cloudburrow.svc.cluster.local.us-central1-a.c.p1.internal.", mdns.TypeAAAA},
		{"2e51d21ceeb4.usuysd6ay7vf4.us-central1.sql-psc.goog.", mdns.TypeA},
		{"40456d6e46d8.ck7lins5saqiq.us-central1.sql.goog.", mdns.TypeAAAA},
		{"primary.db192011.example.com.", mdns.TypeTXT},
		{"example.invalid.", mdns.TypeA},
		{"net-kourier-controller.knative-serving.", mdns.TypeAAAA},
	} {
		for _, who := range []int{1, 9} {
			if m := query(t, addr, q.name, q.qtype, vm(who)); m.Rcode != mdns.RcodeNameError || len(m.Answer) != 0 {
				t.Errorf("%s from 10.244.0.%d: %s %v, want NXDOMAIN", q.name, who, mdns.RcodeToString[m.Rcode], m.Answer)
			}
		}
	}
	if got := firstA(query(t, addr, "www.pub1.example.com.", mdns.TypeA, vm(1))); got != "192.0.2.10" {
		t.Errorf("the public zone's www: %q", got)
	}
	m := new(mdns.Msg)
	m.SetQuestion("www.example.com.", mdns.TypeA)
	m.SetEdns0(1232, false)
	m.IsEdns0().Option = append(m.IsEdns0().Option, vm(1))
	c := &mdns.Client{Net: "tcp", Timeout: exchangeTimeout}
	if resp, _, err := c.Exchange(m, addr); err != nil || resp.Rcode != mdns.RcodeRefused || len(resp.Answer) != 0 {
		t.Errorf("www.example.com, public DNS's: %v %v, want REFUSED for the node's resolver", resp, err)
	}
}
