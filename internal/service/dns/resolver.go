package dns

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	mdns "github.com/miekg/dns"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// The private zones' path (#2350). A VM or a Kubernetes Engine pod asks
// its cluster's CoreDNS, which forwards each private zone's names here,
// over TCP, marked with who asked:
//   - the instance's cluster (where VMs are pods) adds the asking pod's
//     address as an EDNS Client Subnet option, which PodNetwork maps to
//     the network of the VM whose pod has it;
//   - a Kubernetes Engine cluster adds an EDNS local option ViewOption
//     with "gke=" and its kind cluster's name, which Cluster maps to the
//     cluster and its network.
// The query is then answered from the most specific private zone visible
// to that network or cluster, as Google's resolver puts private zones
// before public DNS; with none, it is forwarded to this machine's own
// resolver, as the cluster's CoreDNS forwards every other name. A query
// carrying neither is a public query, answered authoritatively from the
// public zones or refused.

// ViewOption is the EDNS0 local option code a Kubernetes Engine cluster's
// CoreDNS marks its forwarded queries with (65518, in RFC 6891's local
// range).
const ViewOption = 0xffee

// GKEView is the ViewOption value of a cluster: GKEView + its kind name.
const GKEView = "gke="

// MaxUDPSize is "Largest UDP DNS response: 1,440 bytes"
// (https://docs.cloud.google.com/dns/quotas).
const MaxUDPSize = 1440

// ResolverOptions configure a Resolver.
type ResolverOptions struct {
	// Addr is host:port to listen on, UDP and TCP.
	Addr string
	// PodNetwork is the network (projects/P/global/networks/N) of the VM
	// whose pod in the instance's cluster has ip; false for any other.
	PodNetwork func(ip net.IP) (string, bool)
	// Cluster is the Kubernetes Engine cluster (projects/P/locations/L/
	// clusters/C) whose kind cluster is kind, and its network.
	Cluster func(kind string) (name, network string, ok bool)
	// Upstream are the servers (host:port) a private query no private zone
	// answers is forwarded to; empty reads /etc/resolv.conf.
	Upstream []string
}

// Resolver serves the zones over DNS.
type Resolver struct {
	s    *Server
	opts ResolverOptions

	mu   sync.Mutex
	udp  *mdns.Server
	tcp  *mdns.Server
	addr string
}

// NewResolver returns a Resolver of s's zones.
func (s *Server) NewResolver(opts ResolverOptions) *Resolver {
	return &Resolver{s: s, opts: opts}
}

// Start listens on UDP and TCP.
func (r *Resolver) Start() error {
	pc, err := portrange.ListenPacket("udp", r.opts.Addr)
	if err != nil {
		return fmt.Errorf("cloud dns: %w", err)
	}
	// TCP on the same port UDP took, when it was OS-assigned.
	ln, err := portrange.Listen("tcp", pc.LocalAddr().String())
	if err != nil {
		_ = pc.Close()
		return fmt.Errorf("cloud dns: %w", err)
	}
	h := mdns.HandlerFunc(r.ServeDNS)
	r.mu.Lock()
	r.udp = &mdns.Server{PacketConn: pc, Handler: h, UDPSize: MaxUDPSize}
	r.tcp = &mdns.Server{Listener: ln, Handler: h}
	r.addr = pc.LocalAddr().String()
	udp, tcp := r.udp, r.tcp
	r.mu.Unlock()
	go func() { _ = udp.ActivateAndServe() }()
	go func() { _ = tcp.ActivateAndServe() }()
	return nil
}

// Addr is the bound address, host:port.
func (r *Resolver) Addr() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.addr
}

// Stop closes the listeners.
func (r *Resolver) Stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	udp, tcp := r.udp, r.tcp
	r.mu.Unlock()
	var errs []error
	if udp != nil {
		errs = append(errs, udp.ShutdownContext(ctx))
	}
	if tcp != nil {
		errs = append(errs, tcp.ShutdownContext(ctx))
	}
	return errors.Join(errs...)
}

// identity is who asked, from the query's EDNS options.
type identity struct {
	private bool
	network string
	cluster string
}

func (r *Resolver) identify(req *mdns.Msg) identity {
	opt := req.IsEdns0()
	if opt == nil {
		return identity{}
	}
	var ecs net.IP
	for _, o := range opt.Option {
		switch v := o.(type) {
		case *mdns.EDNS0_LOCAL:
			if v.Code == ViewOption && strings.HasPrefix(string(v.Data), GKEView) {
				id := identity{private: true}
				if r.opts.Cluster != nil {
					if name, network, ok := r.opts.Cluster(strings.TrimPrefix(string(v.Data), GKEView)); ok {
						id.cluster, id.network = name, network
					}
				}
				return id
			}
		case *mdns.EDNS0_SUBNET:
			ecs = v.Address
		}
	}
	if ecs == nil {
		return identity{}
	}
	id := identity{private: true}
	if r.opts.PodNetwork != nil {
		if n, ok := r.opts.PodNetwork(ecs); ok {
			id.network = n
		}
	}
	return id
}

// ServeDNS answers one query.
func (r *Resolver) ServeDNS(w mdns.ResponseWriter, req *mdns.Msg) {
	m := r.Answer(req)
	size := 512
	if opt := req.IsEdns0(); opt != nil {
		size = int(opt.UDPSize())
		if size > MaxUDPSize {
			size = MaxUDPSize
		}
		m.SetEdns0(uint16(size), false)
	}
	if _, udp := w.RemoteAddr().(*net.UDPAddr); udp {
		m.Truncate(size)
	} else {
		m.Truncate(mdns.MaxMsgSize)
	}
	_ = w.WriteMsg(m)
}

// Answer is the response to req, without its size limits.
func (r *Resolver) Answer(req *mdns.Msg) *mdns.Msg {
	m := new(mdns.Msg)
	m.SetReply(req)
	if len(req.Question) != 1 || req.Opcode != mdns.OpcodeQuery {
		m.SetRcode(req, mdns.RcodeFormatError)
		if req.Opcode != mdns.OpcodeQuery {
			m.SetRcode(req, mdns.RcodeNotImplemented)
		}
		return m
	}
	q := req.Question[0]
	id := r.identify(req)
	views := r.s.views()
	if !id.private {
		return r.public(m, views, q)
	}
	m.RecursionAvailable = true
	m.Authoritative = false
	r.private(m, views, id, q.Name, q.Qtype, 0)
	return m
}

// public answers q authoritatively from the public zones, or refuses it.
func (r *Resolver) public(m *mdns.Msg, views []*zoneView, q mdns.Question) *mdns.Msg {
	var pub []*zoneView
	for _, z := range views {
		if z.public {
			pub = append(pub, z)
		}
	}
	z := mostSpecific(pub, strings.ToLower(q.Name))
	if z == nil {
		m.Rcode = mdns.RcodeRefused
		return m
	}
	res := z.answer(q.Name, q.Qtype)
	m.Authoritative = res.authority
	m.Rcode = res.rcode
	m.Answer, m.Ns, m.Extra = res.answer, res.ns, res.extra
	return m
}

// private answers name from the private zones id sees, else upstream,
// following a CNAME out of a zone as a recursive resolver does.
func (r *Resolver) private(m *mdns.Msg, views []*zoneView, id identity, name string, qtype uint16, depth int) {
	if depth > 8 {
		m.Rcode = mdns.RcodeServerFailure
		return
	}
	var seen []*zoneView
	for _, z := range views {
		if z.public {
			continue
		}
		vis := false
		for _, n := range z.nets {
			vis = vis || (id.network != "" && n == id.network)
		}
		for _, c := range z.clus {
			vis = vis || (id.cluster != "" && c == id.cluster)
		}
		if vis {
			seen = append(seen, z)
		}
	}
	z := mostSpecific(seen, strings.ToLower(name))
	if z == nil {
		r.forward(m, name, qtype)
		return
	}
	res := z.answer(name, qtype)
	m.Answer = append(m.Answer, res.answer...)
	m.Rcode = res.rcode
	if res.cnameChase != "" {
		r.private(m, views, id, res.cnameChase, qtype, depth+1)
		return
	}
	if len(res.ns) > 0 && !res.authority {
		// A delegation inside a private zone is not followed: Cloud DNS
		// answers private zones' names from the zone itself.
		m.Ns = append(m.Ns, res.ns...)
		return
	}
	m.Ns = append(m.Ns, res.ns...)
	m.Extra = append(m.Extra, res.extra...)
}

// forward asks the upstream resolver, without the query's EDNS marks.
func (r *Resolver) forward(m *mdns.Msg, name string, qtype uint16) {
	q := new(mdns.Msg)
	q.SetQuestion(name, qtype)
	q.RecursionDesired = true
	q.SetEdns0(1232, false)
	ups := r.opts.Upstream
	if len(ups) == 0 {
		ups = systemResolvers()
	}
	c := &mdns.Client{Timeout: 4 * time.Second}
	for _, u := range ups {
		resp, _, err := c.Exchange(q, u)
		if err == nil && resp != nil && resp.Truncated {
			tc := &mdns.Client{Net: "tcp", Timeout: 4 * time.Second}
			resp, _, err = tc.Exchange(q, u)
		}
		if err != nil || resp == nil {
			continue
		}
		m.Answer = append(m.Answer, resp.Answer...)
		m.Ns = append(m.Ns, resp.Ns...)
		for _, e := range resp.Extra {
			if e.Header().Rrtype != mdns.TypeOPT {
				m.Extra = append(m.Extra, e)
			}
		}
		m.Rcode = resp.Rcode
		return
	}
	m.Rcode = mdns.RcodeServerFailure
}

// systemResolvers are this machine's resolvers, from /etc/resolv.conf.
func systemResolvers() []string {
	conf, err := mdns.ClientConfigFromFile("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range conf.Servers {
		out = append(out, net.JoinHostPort(s, conf.Port))
	}
	return out
}

// PrivateZones are the DNS names of the private zones bound to network
// or to cluster (either may be empty), sorted, for a cluster's CoreDNS to
// forward here.
func (s *Server) PrivateZones(network, cluster string) []string {
	set := map[string]bool{}
	for _, z := range s.views() {
		if z.public {
			continue
		}
		for _, n := range z.nets {
			if network != "" && n == network {
				set[z.apex] = true
			}
		}
		for _, c := range z.clus {
			if cluster != "" && c == cluster {
				set[z.apex] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// BoundPrivateZones are the DNS names of every private zone bound to at
// least one network, sorted: the instance's cluster, where every VM is a
// pod, forwards them all here and the asking VM's network decides.
func (s *Server) BoundPrivateZones() []string {
	set := map[string]bool{}
	for _, z := range s.views() {
		if !z.public && len(z.nets) > 0 {
			set[z.apex] = true
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
