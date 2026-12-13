package alloydb

// Ports of their own for the instances with no address of their own
// (#2386). On Google every instance serves PostgreSQL on 5432 and its
// managed connection pooler, with the statistics console, on 6432 at an
// address of its own, a private services access or a Private Service
// Connect one (docs.cloud.google.com/alloydb/docs/configure-managed-
// connection-pooling: "You can access the stats console on port 6432
// through a private IP address", re-read 2026-12-02). Here an instance
// that found no loopback address of its own (listeners.go: on macOS
// until an administrator aliases more onto lo0) shares the connectors'
// address, and an instance of a Private Service Connect cluster has none;
// neither can have 5432 and 6432 there. Each such instance takes two
// ports of its own at the shared address instead, its 5432 and its 6432,
// which serve exactly what the instance address's 5432 and 6432 do (TLS
// as PostgreSQL negotiates it, ssl_mode, require_connectors, the pooler
// and its statistics consoles). They are taken in order from
// Options.InstancePorts (CLOUDBURROW_ALLOYDB_INSTANCE_PORTS), or are
// ports the system picks when it is empty; an instance keeps its ports
// across restarts while they are free, and frees them when deleted. The
// console's Connectivity shows them (HostPorts).

import (
	"errors"
	"net"
	"strconv"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// errNoInstancePort is the error of an instance whose ports
// Options.InstancePorts has none left for.
var errNoInstancePort = errors.New("every port of CLOUDBURROW_ALLOYDB_INSTANCE_PORTS is taken")

// HostPorts are the address of instance name's 5432 and 6432 (host:port):
// its own address's, or, for an instance with none of its own, its ports
// at the shared address; "" for an instance that is not served here.
//
// An instance with public IP is reached at those addresses at its public
// IP, where its pooler takes no connections (#2574: "Managed connection
// pooling isn't supported for public IP connections", publicip.go), so
// pooler is then its private IP's 6432 (privateip.go), where this machine
// serves the pooler as the instance's network reaches it, or "" without
// one (a Private Service Connect cluster's). PublicPooler is the public
// IP's.
func (s *Server) HostPorts(name string) (direct, pooler string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.instances[name]
	if !ok {
		return "", ""
	}
	direct, pooler = s.addressPortsLocked(name, in)
	if direct != "" && in.GetPublicIpAddress() != "" && in.GetPublicIpAddress() != in.GetIpAddress() {
		pooler = ""
		if s.isPrivateIP(in.GetIpAddress()) {
			if a := s.conn.privateAddrs(in.GetIpAddress()); len(a) == 3 {
				pooler = a[2]
			}
		}
	}
	return direct, pooler
}

// PublicPooler is where this machine serves the 6432 of instance name's
// public IP (host:port), which refuses every connection (#2574); "" for
// an instance without public IP, or one whose public IP is its only
// address here (publicConn).
func (s *Server) PublicPooler(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.instances[name]
	if !ok || in.GetPublicIpAddress() == "" || in.GetPublicIpAddress() == in.GetIpAddress() {
		return ""
	}
	_, pooler := s.addressPortsLocked(name, in)
	return pooler
}

// addressPortsLocked are the host addresses of the 5432 and 6432 of
// instance name's address (HostPorts before #2574); the caller holds mu.
func (s *Server) addressPortsLocked(name string, in *alloydbpb.Instance) (direct, pooler string) {
	if s.conn == nil {
		return "", ""
	}
	if ip := s.hostAddrLocked(name, in); ip != "" && ip != s.connectorHost() {
		return net.JoinHostPort(ip, strconv.Itoa(s.conn.ports[kindDirect])), net.JoinHostPort(ip, strconv.Itoa(s.conn.ports[kindPooler]))
	}
	if p := s.hostPorts[name]; len(p) == 2 {
		host := s.connectorHost()
		return net.JoinHostPort(host, strconv.Itoa(p[0])), net.JoinHostPort(host, strconv.Itoa(p[1]))
	}
	return "", ""
}

// sharesAddress is whether in has no address of its own on this host: its
// host address (hostAddrLocked: a private IP's is the one it was given
// here) is the shared address, or none (a Private Service Connect
// cluster's); the caller holds mu.
func (s *Server) sharesAddress(in *alloydbpb.Instance) bool {
	a := s.hostAddrLocked(in.GetName(), in)
	return a == "" || a == s.connectorHost()
}

// syncHostPorts gives each instance with no address of its own its ports,
// and frees those of instances deleted or given an address; the caller
// holds mu.
func (s *Server) syncHostPorts() {
	c := s.conn
	if c == nil {
		return
	}
	if s.hostPorts == nil {
		s.hostPorts = map[string][]int{}
	}
	taken := map[int]bool{}
	for name, p := range s.hostPorts {
		if in, ok := s.instances[name]; !ok || !s.sharesAddress(in) {
			c.releaseNamed(name)
			delete(s.hostPorts, name)
			continue
		}
		for _, port := range p {
			taken[port] = true
		}
	}
	for _, name := range sortedKeys(s.instances, "") {
		if !s.sharesAddress(s.instances[name]) || c.listening(name) {
			continue
		}
		want := s.hostPorts[name]
		for _, port := range want {
			delete(taken, port)
		}
		ports, err := c.listenNamed(name, s.connectorHost(), want, s.opts.InstancePorts, taken)
		if err != nil {
			s.logf("alloydb: instance %s has no ports of its own for 5432 and 6432: %v", name, err)
			delete(s.hostPorts, name)
			continue
		}
		s.hostPorts[name] = ports
		for _, port := range ports {
			taken[port] = true
		}
	}
}

// listening is whether instance name has its ports.
func (c *Connector) listening(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.named[name]
	return ok
}

// listenNamed listens for instance name at host on a port for its 5432
// and one for its 6432: want's, while free, else the first free of
// candidates not taken, else (no candidates) one the system picks.
func (c *Connector) listenNamed(name, host string, want, candidates []int, taken map[int]bool) ([]int, error) {
	var lns []net.Listener
	var ports []int
	fail := func(err error) ([]int, error) {
		for _, ln := range lns {
			_ = ln.Close()
		}
		return nil, err
	}
	for i := 0; i < 2; i++ {
		var ln net.Listener
		var err error
		if i < len(want) && want[i] > 0 {
			ln, err = portrange.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(want[i])))
		}
		if ln == nil && len(candidates) == 0 {
			ln, err = portrange.Listen("tcp", net.JoinHostPort(host, "0"))
		}
		for _, p := range candidates {
			if ln != nil {
				break
			}
			if taken[p] || len(ports) > 0 && ports[0] == p {
				continue
			}
			ln, err = portrange.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p)))
		}
		if ln == nil {
			if err == nil {
				err = errNoInstancePort
			}
			return fail(err)
		}
		lns = append(lns, ln)
		_, p, _ := net.SplitHostPort(ln.Addr().String())
		port, _ := strconv.Atoi(p)
		ports = append(ports, port)
	}
	c.mu.Lock()
	c.named[name] = lns
	c.mu.Unlock()
	for i, ln := range lns {
		kind := kindDirect
		if i == 1 {
			kind = kindPooler
		}
		c.wg.Add(1)
		go c.accept(ln, kind, host, name)
	}
	return ports, nil
}

// releaseNamed stops instance name's ports' listeners.
func (c *Connector) releaseNamed(name string) {
	c.mu.Lock()
	lns := c.named[name]
	delete(c.named, name)
	c.mu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
}
