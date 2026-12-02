package compute

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// Cloud DNS's inbound forwarding entry points from the VMs of their
// network (#2350, round 5). "VM instances can access the inbound
// forwarder through any of the internal IP addresses in the same VPC
// network. To access inbound forwarding, either the network interface
// must have an external IP address or a subnet of the NIC must have
// Private Google Access enabled"; "Google Cloud firewall rules do not
// apply to the regional internal addresses that act as entry points";
// "Inbound DNS forwarding IP addresses are not reachable across VPC
// Network Peering" (https://docs.cloud.google.com/dns/docs/policies and
// .../server-policies-overview, read 2026-12-02). A guest relays its
// queries to its network's DNS_RESOLVER addresses on port 53, UDP and
// TCP, through the VM relay (vmrelay.go), which hands them to the
// network's inbound listener, so they resolve as inbound queries do.

// UseDNSEntryPoints sets how a relayed query reaches Cloud DNS: the
// host:port of a network's inbound listener, "" when it has none.
func (s *Server) UseDNSEntryPoints(f func(network string) string) {
	s.mu.Lock()
	s.dnsInbound = f
	s.mu.Unlock()
}

// dnsEntryPointsLocked are the DNS_RESOLVER addresses of network, when a
// listener serves them.
func (s *Server) dnsEntryPointsLocked(network string) []netip.Addr {
	if s.dnsInbound == nil || network == "" {
		return nil
	}
	var out []netip.Addr
	for k, a := range s.res {
		if !strings.Contains(k, "/addresses/") || str(a, "purpose") != "DNS_RESOLVER" || !strings.HasPrefix(lastSeg(k), dnsResolverPrefix) ||
			Rel(str(a, "network"), "") != network {
			continue
		}
		if ip, err := netip.ParseAddr(str(a, "address")); err == nil && ip.Is4() {
			out = append(out, ip)
		}
	}
	return out
}

// relayDNSEntryPointLocked is relayResolve's answer for a query to one of
// the instance's network's entry points: refused when its interface has
// neither an external IP nor Private Google Access on its subnet. It
// releases s.mu.
func (s *Server) relayDNSEntryPointLocked(inst obj, self vmNet, h vmrelay.Header) (netip.AddrPort, func(net.Conn) bool, error) {
	ok := false
	if nics := sliceOf(inst["networkInterfaces"]); len(nics) > 0 {
		nic, _ := nics[0].(map[string]any)
		ok = len(sliceOf(nic["accessConfigs"])) > 0
		if sub, found := s.res[Rel(str(nic, "subnetwork"), self.project)]; found && sub["privateIpGoogleAccess"] == true {
			ok = true
		}
	}
	inbound := s.dnsInbound
	s.mu.Unlock()
	if !ok {
		return netip.AddrPort{}, nil, errors.New("the instance's interface has no external IP and its subnet no Private Google Access, so the inbound forwarder at " +
			h.Dst.String() + " is not reachable")
	}
	addr := inbound(self.network)
	if addr == "" {
		return netip.AddrPort{}, nil, errors.New("no inbound forwarding listens for " + self.network)
	}
	udp := h.UDP
	return h.Src, func(c net.Conn) bool {
		go relayDNSQueries(addr, udp, c)
		return true
	}, nil
}

// dnsRelayIdle closes an idle relayed DNS flow.
const dnsRelayIdle = 30 * time.Second

// relayDNSQueries carries c's queries to the inbound listener at addr: a
// TCP stream as it is, UDP datagrams as the relay's frames.
func relayDNSQueries(addr string, udp bool, c net.Conn) {
	defer c.Close()
	network := "tcp"
	if udp {
		network = "udp"
	}
	up, err := net.DialTimeout(network, addr, 5*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	if !udp {
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
		go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
		<-done
		return
	}
	go func() {
		buf := make([]byte, vmrelay.MaxDatagram)
		for {
			_ = up.SetReadDeadline(time.Now().Add(dnsRelayIdle))
			n, err := up.Read(buf)
			if err != nil {
				_ = c.Close()
				return
			}
			if vmrelay.WriteFrame(c, buf[:n]) != nil {
				return
			}
		}
	}()
	for {
		_ = c.SetReadDeadline(time.Now().Add(dnsRelayIdle))
		b, err := vmrelay.ReadFrame(c)
		if err != nil {
			return
		}
		if _, err := up.Write(b); err != nil {
			return
		}
	}
}
