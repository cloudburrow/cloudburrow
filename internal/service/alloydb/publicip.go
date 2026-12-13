package alloydb

// Public IP's rules (#2548), from docs.cloud.google.com/alloydb/docs/
// connect-public-ip (re-read 2026-12-05):
//
//   - "Public IP must be enabled before you can set authorized external
//     networks", each entry "must be in CIDR format", and "you can't
//     specify a private network as an authorized external network";
//   - "Disabling public IP through the AlloyDB API does not clear the
//     authorized networks list": the request must also set
//     network_config.authorized_external_networks to an empty list, and
//     name it in the update mask, or it "fails with an INVALID_ARGUMENT
//     error" (the console and gcloud's NO_PUBLIC_IP clear it themselves);
//   - "You can only enable outbound public IP for primary and secondary
//     instances", which get "two static outbound public IP addresses";
//   - the list restricts direct connections, and "Authorized external
//     networks aren't required when you connect by using the AlloyDB
//     Language Connectors or the AlloyDB Auth Proxy".
//
// Managed connection pooling (#2574), from docs.cloud.google.com/alloydb/
// docs/configure-managed-connection-pooling (re-read 2026-12-07): its
// Limitations say "Managed connection pooling isn't supported for public
// IP connections", and "You can access the stats console on port 6432
// through a private IP address using private services access or Private
// Service Connect". Here a connection to 6432 at an instance's public IP
// is refused, from every address, authorized or not, before anything is
// read: it is reset at once (resetConn), so the client's connect fails
// with "connection reset by peer". The pooler is reached at the instance's
// private IP (HostPorts), and through the connectors.
//
// UNVERIFIED (2026-12-07; configure-managed-connection-pooling,
// connect-public-ip and connection-overview say nothing more): how
// Google's public IP answers on 6432. No message, error code or timeout
// is documented; the reset is the answer of a port nothing listens on.
// The connectors keep their own pool ("Managed connection pooling also
// supports connections with the AlloyDB Auth Proxy or AlloyDB Language
// Connectors"), whichever address they dial: whether Google pools a
// connector's connection made over public IP is not said.
//
// Here a direct connection (5432, and the pooler's 6432) that reaches an
// instance at its public IP address is accepted only from an address of
// one of its authorized external networks; the connectors' port (5433)
// is not checked, and neither is a connection at the instance's private
// IP (its private services access listeners, privateip.go). An instance
// whose ip_address is its public address too (no private services access
// here: Compute Engine not served) has no public connection to tell
// apart, and is not checked.
//
// UNVERIFIED (re-read 2026-12-05, connect-public-ip and configure-connectivity
// say nothing more):
//   - Google's error messages; ours name the field and the rule;
//   - a public IP instance with no authorized external networks takes
//     direct connections from nowhere, only the connectors' and the Auth
//     Proxy's, as Cloud SQL's public IP does;
//   - a refused connection is closed at once; Google's firewall drops it,
//     and the client waits for its connect timeout;
//   - "private network" is RFC 1918's 10/8, 172.16/12 and 192.168/16;
//     loopback is accepted, since every client of this machine reaches an
//     instance's public IP from it (the console's Use my IP fills
//     127.0.0.1/32);
//   - IPv6 ranges are refused: the instance's public IP is an IPv4
//     address ("Assigns a public IPv4 address"), and Use my IP "isn't
//     available for clients that use IPv6 addresses";
//   - the outbound addresses are from 192.0.2.0/24, a documentation range
//     (no address here is reachable from the internet; Compute Engine's
//     external addresses here are 203.0.113.0/24 and 198.51.100.0/24).
//     Connections the instance's PostgreSQL makes leave through this
//     machine's own network whether or not outbound public IP is enabled
//     (open work, #2548's follow-up).

import (
	"fmt"
	"net"
	"strings"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// outboundPool is where outbound public IP addresses are taken from.
var outboundPool = func() *net.IPNet { _, n, _ := net.ParseCIDR("192.0.2.0/24"); return n }()

// checkNetworkConfig checks the instance network configuration of in, a
// new instance or one an update made.
func checkNetworkConfig(in *alloydbpb.Instance) error {
	nc := in.GetNetworkConfig()
	if len(nc.GetAuthorizedExternalNetworks()) > 0 && !nc.GetEnablePublicIp() {
		return apierror.InvalidArgument("network_config.authorized_external_networks requires network_config.enable_public_ip: " +
			"public IP must be enabled before you can set authorized external networks; to disable public IP, also set " +
			"network_config.authorized_external_networks to an empty list and include it in the update mask")
	}
	for i, n := range nc.GetAuthorizedExternalNetworks() {
		if err := checkAuthorizedNetwork(n.GetCidrRange()); err != nil {
			return apierror.InvalidArgument("network_config.authorized_external_networks[%d].cidr_range: %v", i, err)
		}
	}
	if nc.GetEnableOutboundPublicIp() && in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
		return apierror.InvalidArgument("network_config.enable_outbound_public_ip: you can only enable outbound public IP for primary and secondary instances")
	}
	return nil
}

// checkAuthorizedNetwork checks one authorized external network.
func checkAuthorizedNetwork(cidr string) error {
	ip, _, err := net.ParseCIDR(strings.TrimSpace(cidr))
	switch {
	case err != nil:
		return fmt.Errorf("%q is not in CIDR format, such as 64.233.160.0/16", cidr)
	case ip.To4() == nil:
		return fmt.Errorf("%q is not an IPv4 range: an instance's public IP address is an IPv4 address", cidr)
	case ip.IsPrivate():
		return fmt.Errorf("%q is a private network: you can't specify a private network as an authorized external network", cidr)
	}
	return nil
}

// setNetworkConfigField sets one field of network_config (an update mask
// path network_config.<field>) on dst from src.
func setNetworkConfigField(dst, src *alloydbpb.Instance, field string) error {
	if dst.NetworkConfig == nil {
		dst.NetworkConfig = &alloydbpb.Instance_InstanceNetworkConfig{}
	}
	s, d := src.GetNetworkConfig(), dst.NetworkConfig
	switch field {
	case "authorized_external_networks":
		d.AuthorizedExternalNetworks = s.GetAuthorizedExternalNetworks()
	case "enable_public_ip":
		d.EnablePublicIp = s.GetEnablePublicIp()
	case "enable_outbound_public_ip":
		d.EnableOutboundPublicIp = s.GetEnableOutboundPublicIp()
	case "network":
		d.Network = s.GetNetwork()
	case "allocated_ip_range_override":
		d.AllocatedIpRangeOverride = s.GetAllocatedIpRangeOverride()
	default:
		return apierror.InvalidArgument("update_mask path %q is not a field UpdateInstance can change", "network_config."+field)
	}
	return nil
}

// stampOutboundLocked gives in its outbound public IP addresses when it
// has outbound public IP, keeping those it had, and takes them away when
// not; the caller holds mu.
func (s *Server) stampOutboundLocked(in *alloydbpb.Instance) {
	if !in.GetNetworkConfig().GetEnableOutboundPublicIp() || in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
		in.OutboundPublicIpAddresses = nil
		return
	}
	if len(in.GetOutboundPublicIpAddresses()) == 2 {
		return
	}
	taken := map[string]bool{}
	for k, o := range s.instances {
		if k == in.GetName() {
			continue
		}
		for _, a := range o.GetOutboundPublicIpAddresses() {
			taken[a] = true
		}
	}
	var out []string
	base := outboundPool.IP.To4()
	for i := 1; i < 255 && len(out) < 2; i++ {
		a := net.IPv4(base[0], base[1], base[2], byte(i)).String()
		if !taken[a] {
			out = append(out, a)
		}
	}
	in.OutboundPublicIpAddresses = out
}

// publicConn is whether a direct connection that reached the listener of
// address ip is one at in's public IP address: in has one, and ip is not
// its private IP (whose listeners pass that address).
func publicConn(in *alloydbpb.Instance, ip string) bool {
	return in.GetPublicIpAddress() != "" && ip != in.GetIpAddress()
}

// resetConn closes conn with a reset (SO_LINGER 0), as a port nothing
// listens on answers a connection: the pooler's 6432 at a public IP
// (#2574).
func resetConn(conn net.Conn) {
	if t, ok := conn.(*net.TCPConn); ok {
		_ = t.SetLinger(0)
	}
	_ = conn.Close()
}

// authorizedSource is whether a direct connection from remote may reach
// in at its public IP address: remote is in one of in's authorized
// external networks.
func authorizedSource(in *alloydbpb.Instance, remote net.Addr) bool {
	host, _, err := net.SplitHostPort(remote.String())
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range in.GetNetworkConfig().GetAuthorizedExternalNetworks() {
		if _, block, err := net.ParseCIDR(strings.TrimSpace(n.GetCidrRange())); err == nil && block.Contains(ip) {
			return true
		}
	}
	return false
}
