package dns

import (
	"testing"

	mdns "github.com/miekg/dns"
)

// #2874: systemd's _gateway, a top-level domain with an underscore that
// the root never delegates, is NXDOMAIN here, A and AAAA, for a VM and
// for a pod on no network, as public DNS answers it, rather than a closed
// connection that sends the cluster's CoreDNS to the node's resolver
// (main run 49154379545: the Cloud SQL for MySQL server's forward check of
// its client's reverse name left the machine).
func TestGatewayNameAnsweredNXDomain2874(t *testing.T) {
	s, _ := newTestServer(t, "")
	addr := resolver2(t, s, &fakeTarget{addr: "10.50.0.1"}, true, nil).Addr()
	for _, qtype := range []uint16{mdns.TypeA, mdns.TypeAAAA} {
		for _, who := range []int{1, 9} {
			if m := query(t, addr, "_gateway.", qtype, vm(who)); m.Rcode != mdns.RcodeNameError || len(m.Answer) != 0 {
				t.Errorf("_gateway. %s from 10.244.0.%d: %s %v, want NXDOMAIN", mdns.TypeToString[qtype], who, mdns.RcodeToString[m.Rcode], m.Answer)
			}
		}
	}
}
