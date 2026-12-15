package dns

import (
	"testing"

	mdns "github.com/miekg/dns"
)

// #2839: a name under .local past the cluster's own domain, and CoreDNS's
// loop check name (a top-level domain of digits only), are NXDOMAIN from
// Cloud DNS, as public DNS answers them, rather than REFUSED, which sends
// the cluster's CoreDNS (or a node's Cloud DNS data plane) to the node's
// resolver; any other name is still REFUSED.
func TestUndelegatedAnsweredNXDomain2839(t *testing.T) {
	for name, want := range map[string]bool{
		"6115738478124811212.4022383186584096102.":                                 true,
		"6115738478124811212.4022383186584096102.svc.cluster.local.":               true,
		"6115738478124811212.4022383186584096102.svc.cluster.local.cluster.local.": true,
		"printer.local.": true, "local.": true, "123.": true,
		"cluster.local.example.com.": false, "www.example.com.": false, "1.0.0.10.in-addr.arpa.": false,
		"storage.googleapis.com.": false, "a.b1.": false, "": false,
	} {
		if got := Undelegated(name); got != want {
			t.Errorf("Undelegated(%q) = %v, want %v", name, got, want)
		}
	}
	s, _ := newTestServer(t, "")
	addr := resolver2(t, s, &fakeTarget{addr: "10.50.0.1"}, true, nil).Addr()
	for _, q := range []struct {
		name  string
		qtype uint16
	}{
		{"6115738478124811212.4022383186584096102.", mdns.TypeHINFO},
		{"6115738478124811212.4022383186584096102.svc.cluster.local.", mdns.TypeA},
		{"x.svc.cluster.local.svc.cluster.local.cluster.local.", mdns.TypeAAAA},
	} {
		for _, who := range []int{1, 9} {
			if m := query(t, addr, q.name, q.qtype, vm(who)); m.Rcode != mdns.RcodeNameError || len(m.Answer) != 0 {
				t.Errorf("%s from 10.244.0.%d: %s %v, want NXDOMAIN", q.name, who, mdns.RcodeToString[m.Rcode], m.Answer)
			}
		}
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
