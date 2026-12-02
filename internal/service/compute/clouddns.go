package compute

import (
	"net"
	"strings"
)

// PodNetwork is the network (projects/P/global/networks/N) of the VM whose
// pod, in the instance's cluster, has ip, as its guest last reported it
// (vpc.go): Cloud DNS (#2350) answers a VM's query, which its cluster's
// CoreDNS forwards with the pod's address, from the private zones of that
// network. False for an address no running VM's pod has reported lately.
func (s *Server) PodNetwork(ip net.IP) (string, bool) {
	if ip == nil {
		return "", false
	}
	want := ip.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	for rel, p := range s.pods {
		if p.ip != want || now.Sub(p.seen) >= podFresh {
			continue
		}
		inst, ok := s.res[rel]
		if !ok || !strings.Contains(rel, "/instances/") {
			continue
		}
		if v, ok := vmNetAny(rel, inst); ok {
			return v.network, true
		}
	}
	return "", false
}
