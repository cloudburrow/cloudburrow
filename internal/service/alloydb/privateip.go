package alloydb

// Private IP on the cluster's VPC network (#2448). On Google a cluster
// reached through private services access is on its consumer network:
// "AlloyDB uses private services access to let internal resources in
// your VPC communicate with AlloyDB resources", and each instance's IP
// address is taken from the range allocated for the network's private
// services access connection, or from the range the cluster's
// network_config.allocated_ip_range names (docs.cloud.google.com/alloydb/
// docs/about-private-services-access and configure-connectivity, read
// 2026-12-03). The network's Compute Engine VMs and Dataflow workers then
// connect to it on 5432 (and the pooler's 6432, the connectors' 5433);
// another network does not reach it: private services access is a VPC
// peering, which is not transitive.
//
// Here, when Compute Engine is served and the cluster's network has such
// a range, the instance's ip_address is an address of it, and its
// listeners stay on the host: its own loopback address (or the shared
// one), which public IP answers, and one host port each for its private
// IP's 5432, 6432 and 5433 (PrivateEndpoints), which the network's VMs'
// rulesets and Dataflow jobs' relays send that address's connections on
// to. A connection there is served as one at the instance's address is:
// SSL required unless ALLOW_UNENCRYPTED_AND_ENCRYPTED, refused under
// require_connectors, with a certificate for the private IP.
//
// The address is taken from the top of the range down: Cloud SQL's
// instances here take theirs from .3 up (sqladmin/privateip.go), and a
// range Google shares between its producers never gives two the same
// address.
//
// A cluster whose network has no range is refused, as Google refuses it
// (#2455): NETWORK_NOT_PEERED, "you haven't created a VPC peering with
// Service Networking" (alloydb/docs/troubleshoot/
// troubleshoot-network-configuration-errors, read 2026-12-03), and so is
// an instance of a cluster whose network has lost its range since. Only
// when Compute Engine is served (with no networks to look at, nothing is
// checked), and never for a Private Service Connect cluster, which needs
// no private services access.

import (
	"encoding/binary"
	"net"
	"sort"
	"strings"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// Networks are Compute Engine's networks' private services access
// ranges: the VPC_PEERING global addresses of a network (projects/P/
// global/networks/N), by name.
type Networks interface {
	AllocatedRanges(network string) map[string]*net.IPNet
}

// PrivateEndpoint is an instance's private IP on its cluster's network,
// and the host addresses (host:port) its ports are served at.
type PrivateEndpoint struct {
	// Instance is the instance's name (projects/P/locations/L/clusters/C/
	// instances/I); Network the cluster's (projects/P/global/networks/N).
	Instance, Network string
	// IP is its ip_address.
	IP string
	// Direct, Pooler and Connector serve its 5432, 6432 and 5433.
	Direct, Pooler, Connector string
}

// clusterNetwork is a cluster's VPC network's relative name.
func clusterNetwork(c *alloydbpb.Cluster) string {
	if n := c.GetNetworkConfig().GetNetwork(); n != "" {
		return n
	}
	return c.GetNetwork()
}

// checkPeered refuses a cluster whose VPC network has no private services
// access range (#2455). Google's code is NETWORK_NOT_PEERED; the wording
// around it is UNVERIFIED: Google documents the code, not the message
// (re-read 2026-12-03: docs.cloud.google.com/alloydb/docs/troubleshoot/troubleshoot-network-configuration-errors).
func (s *Server) checkPeered(c *alloydbpb.Cluster) error {
	if s.opts.Networks == nil || c.GetPscConfig().GetPscEnabled() {
		return nil
	}
	nets := s.opts.Networks()
	network := clusterNetwork(c)
	if nets == nil || network == "" {
		return nil
	}
	if len(nets.AllocatedRanges(network)) > 0 {
		return nil
	}
	return apierror.FailedPrecondition("NETWORK_NOT_PEERED: the network %s has no private services access connection. "+
		"Set up private services access on it (allocate an IP range of purpose VPC_PEERING and connect it to Service Networking) "+
		"before creating an AlloyDB cluster or instance on it: https://cloud.google.com/alloydb/docs/configure-connectivity", network)
}

// privateIPLocked is a free address of the private services access range
// of c's network for a new instance, "" when Compute Engine is not served
// or the network has none; the caller holds mu.
func (s *Server) privateIPLocked(c *alloydbpb.Cluster) string {
	if s.opts.Networks == nil || c.GetPscConfig().GetPscEnabled() {
		return ""
	}
	nets := s.opts.Networks()
	network := clusterNetwork(c)
	if nets == nil || network == "" {
		return ""
	}
	ranges := nets.AllocatedRanges(network)
	var names []string
	if n := c.GetNetworkConfig().GetAllocatedIpRange(); n != "" {
		if _, ok := ranges[n]; ok {
			names = []string{n}
		}
	} else {
		for n := range ranges {
			names = append(names, n)
		}
		sort.Strings(names)
	}
	used := map[string]bool{}
	for _, in := range s.instances {
		used[in.GetIpAddress()] = true
	}
	for _, n := range names {
		r := ranges[n]
		if r.IP.To4() == nil {
			continue
		}
		base := binary.BigEndian.Uint32(r.IP.To4())
		ones, bits := r.Mask.Size()
		size := uint32(1) << uint(bits-ones)
		// The last address is the range's broadcast; .0 to .2 are
		// left as Cloud SQL leaves them.
		for off := size - 2; off >= 3 && off < size; off-- {
			b := make(net.IP, 4)
			binary.BigEndian.PutUint32(b, base+off)
			if !used[b.String()] {
				return b.String()
			}
		}
	}
	return ""
}

// isPrivateIP is whether ip is an address of a private services access
// range, not one of the host's: not loopback, nor the shared address, nor
// one of Options.InstanceAddresses.
func (s *Server) isPrivateIP(ip string) bool {
	a := net.ParseIP(ip)
	if a == nil || a.IsLoopback() || a.IsUnspecified() || ip == s.connectorHost() {
		return false
	}
	for _, x := range s.opts.InstanceAddresses {
		if x == ip {
			return false
		}
	}
	return true
}

// hostAddrLocked is the host address the instance named name is served
// at: its loopback address, or its ip_address when that is one; the
// caller holds mu.
func (s *Server) hostAddrLocked(name string, in *alloydbpb.Instance) string {
	if a, ok := s.listen[name]; ok {
		return a
	}
	return in.GetIpAddress()
}

// placePrivateLocked gives an instance with a private IP its host
// address and its private IP's listeners; the caller holds mu.
func (s *Server) placePrivateLocked(name string, in *alloydbpb.Instance) {
	if !s.isPrivateIP(in.GetIpAddress()) {
		return
	}
	if s.listen == nil {
		s.listen = map[string]string{}
	}
	if _, ok := s.listen[name]; !ok {
		s.listen[name] = s.allocateAddress()
	}
	if s.conn != nil {
		if err := s.conn.listenPrivate(in.GetIpAddress()); err != nil {
			s.logf("alloydb: serving the private IP %s of %s: %v", in.GetIpAddress(), name, err)
		}
	}
}

// listenPrivate listens on the shared address's host, one port for each
// of the private IP ip's 5433, 5432 and 6432.
func (c *Connector) listenPrivate(ip string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.private[ip]; ok {
		return nil
	}
	host, _, err := net.SplitHostPort(c.shared.Addr().String())
	if err != nil || net.ParseIP(host) == nil || net.ParseIP(host).IsUnspecified() {
		host = c.s.connectorHost()
	}
	var lns []net.Listener
	for _, k := range []listenKind{kindConnector, kindDirect, kindPooler} {
		ln, err := portrange.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			for _, l := range lns {
				_ = l.Close()
			}
			return err
		}
		lns = append(lns, ln)
		c.wg.Add(1)
		go c.accept(ln, k, ip, "")
	}
	if c.private == nil {
		c.private = map[string][]net.Listener{}
	}
	c.private[ip] = lns
	return nil
}

// releasePrivate stops the private IP ip's listeners.
func (c *Connector) releasePrivate(ip string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	lns := c.private[ip]
	delete(c.private, ip)
	c.mu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
}

// privateAddrs are the host addresses of the private IP ip's 5433, 5432
// and 6432; nil when it is not served.
func (c *Connector) privateAddrs(ip string) []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, ln := range c.private[ip] {
		out = append(out, ln.Addr().String())
	}
	return out
}

// PrivateEndpoints are the instances' private IPs on their clusters'
// networks, with the host addresses that serve them.
func (s *Server) PrivateEndpoints() []PrivateEndpoint {
	s.mu.Lock()
	type one struct{ name, network, ip string }
	var all []one
	for _, k := range sortedKeys(s.instances, "") {
		in := s.instances[k]
		if !s.isPrivateIP(in.GetIpAddress()) {
			continue
		}
		c := s.clusters[k[:max(strings.Index(k, "/instances/"), 0)]]
		all = append(all, one{k, clusterNetwork(c), in.GetIpAddress()})
	}
	conn := s.conn
	s.mu.Unlock()
	var out []PrivateEndpoint
	for _, o := range all {
		a := conn.privateAddrs(o.ip)
		if len(a) != 3 || o.network == "" {
			continue
		}
		out = append(out, PrivateEndpoint{Instance: o.name, Network: o.network, IP: o.ip, Connector: a[0], Direct: a[1], Pooler: a[2]})
	}
	return out
}

// PrivateServiceAccessServers are the servers (every node's) of each
// instance with a private IP on its cluster's network, by server name, to
// that network (projects/P/global/networks/N): Service Networking's
// producer workloads on that network's connection (#2507). A Private
// Service Connect cluster has no network and is none.
func (s *Server) PrivateServiceAccessServers() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for k, in := range s.instances {
		if !s.isPrivateIP(in.GetIpAddress()) {
			continue
		}
		network := clusterNetwork(s.clusters[k[:max(strings.Index(k, "/instances/"), 0)]])
		if network == "" {
			continue
		}
		for _, srv := range serversOf(in) {
			out[srv] = network
		}
	}
	return out
}
