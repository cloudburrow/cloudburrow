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

	"github.com/cloudburrow/cloudburrow/internal/locations"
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
	// Pod, when set, is used instead and also says who the pod is.
	PodNetwork func(ip net.IP) (string, bool)
	Pod        func(ip net.IP) (PodInfo, bool)
	// Cluster is the Kubernetes Engine cluster (projects/P/locations/L/
	// clusters/C) whose kind cluster is kind, and its network.
	Cluster func(kind string) (name, network string, ok bool)
	// PodZone is the Google Cloud zone of the node of cluster's pod ip
	// (#2350, round 7): whose zonal Cloud DNS service the pod's queries
	// see. "" when it is not known.
	PodZone func(cluster string, ip net.IP) string
	// Upstream are the servers (host:port) a private query no private zone
	// answers is forwarded to; empty reads /etc/resolv.conf.
	Upstream []string
	// CloseUnanswered closes the TCP connection of a query a cluster's
	// CoreDNS forwarded (marked with who asked) that nothing of Cloud
	// DNS's answers, rather than asking Upstream: that CoreDNS then asks
	// its next server, the cluster's own resolver, as Google's resolver
	// goes on to internal and public DNS. A Kubernetes Engine cluster's
	// query (marked with its view) is answered REFUSED instead, which
	// its CoreDNS's forward hands to the node's resolver with next
	// REFUSED (internal/cluster, forwardViewTo): a closed connection
	// there is a failed exchange, retried against Cloud DNS, so that a
	// connection CoreDNS's reload cut never sends a bound zone's name
	// to public DNS.
	CloseUnanswered bool
	// Exchange sends a forwarded query to a forwarding zone's target or a
	// server policy's alternative name server; nil sends one not Private
	// over UDP (TCP when truncated) to port 53 and fails a Private one.
	Exchange func(ctx context.Context, m *mdns.Msg, t Target) (*mdns.Msg, error)
	// Log, when set, is given each query that query logging covers: of a
	// network whose server policy has enableLogging, and to a public zone
	// whose cloudLoggingConfig has.
	Log func(QueryLog)
	// InboundHost is the host inbound forwarding's listeners bind to.
	InboundHost string
	// Healthy is whether a routing policy's health-checked target is
	// healthy; nil takes every one as healthy.
	Healthy func(HealthTarget) bool
	// Internal answers Compute Engine's internal DNS for network
	// (internal.go): a VM's INSTANCE.ZONE.c.PROJECT.internal names, and
	// the PTR records of its primary internal IPv4 address, in RFC 1918's
	// reverse zones or, for a managed reverse lookup zone (anyAddress), in
	// any. ok is false for a name internal DNS does not hold.
	Internal func(network, name string, qtype uint16, anyAddress bool) (rrs []mdns.RR, rcode int, ok bool)
	// InternalFrom, when set, is Internal given who asks (#2350, round
	// 4): a VM's global internal DNS names resolve as its VmDnsSetting
	// says.
	InternalFrom func(asker PodInfo, network, name string, qtype uint16, anyAddress bool) (rrs []mdns.RR, rcode int, ok bool)
}

// PodInfo is who a pod of the instance's cluster is.
type PodInfo struct {
	// Network is projects/P/global/networks/N.
	Network string
	// Instance, Zone, Project and ID name a VM; empty for a Cloud Run
	// pod.
	Instance, Zone, Project, ID string
	// Region is the pod's region: a VM's zone's, a Cloud Run resource's.
	Region string
	// IPv6Only is a VM whose interface has no IPv4 address, which DNS64
	// applies to.
	IPv6Only bool
	// GKECluster is a Kubernetes Engine pod's cluster (round 7), "" for
	// any other asker.
	GKECluster string
}

// Resolver serves the zones over DNS.
type Resolver struct {
	s    *Server
	opts ResolverOptions

	mu   sync.Mutex
	udp  *mdns.Server
	tcp  *mdns.Server
	addr string
	// inbound are inbound forwarding's listeners, by network.
	inbound map[string]*inboundListener
}

// NewResolver returns a Resolver of s's zones.
func (s *Server) NewResolver(opts ResolverOptions) *Resolver {
	return &Resolver{s: s, opts: opts}
}

// Start listens on UDP and TCP.
func (r *Resolver) Start() error {
	pc, ln, err := listenUDPAndTCP(r.opts.Addr)
	if err != nil {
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

// osAssignedTries bounds listenUDPAndTCP's attempts at a port free for
// both UDP and TCP.
const osAssignedTries = 20

// listenPacket is portrange.ListenPacket (an OS-assigned port comes from
// the instance's port range, #2376); a test makes it hand out a port whose
// TCP side is taken.
var listenPacket = portrange.ListenPacket

// listenUDPAndTCP listens on addr over UDP and TCP, on one port. An
// OS-assigned port (port 0) is the UDP socket's, and TCP then takes the same
// number; the two protocols' ports are separate, so another process may
// hold it over TCP, and a fresh UDP port is tried instead (two of cli-1's
// unit tests failed "bind: address already in use", main CI 46831933133).
// The resolver, inbound forwarding's listeners and the tests' upstreams
// all listen through it.
func listenUDPAndTCP(addr string) (net.PacketConn, net.Listener, error) {
	_, port, err := net.SplitHostPort(addr)
	tries := 1
	if err == nil && port == "0" {
		tries = osAssignedTries
	}
	for i := 0; ; i++ {
		pc, err := listenPacket("udp", addr)
		if err != nil {
			return nil, nil, err
		}
		ln, err := portrange.Listen("tcp", pc.LocalAddr().String())
		if err == nil {
			return pc, ln, nil
		}
		_ = pc.Close()
		if i+1 >= tries {
			return nil, nil, err
		}
	}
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
	r.SetInbound(nil)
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

// identity is who asked, from the query's EDNS options or the listener.
type identity struct {
	private bool
	network string
	cluster string
	// viaCluster is a query a cluster's CoreDNS forwarded; viaView, one a
	// Kubernetes Engine cluster's marked with its view.
	viaCluster bool
	viaView    bool
	// source is the log's source_type: gce-vm, inbound-forwarding,
	// peering-zone or internet.
	source  string
	pod     PodInfo
	srcIP   string
	project string // the asking network's project
	// peerHops counts the peering zones followed.
	peerHops int
	// region is the asker's region, for geolocation routing; do is the
	// query's DO bit.
	region string
	do     bool
	// zone is a Kubernetes Engine pod's node's Google Cloud zone, whose
	// zonal Cloud DNS service it sees (zonal.go), "" for none.
	zone string
}

func (r *Resolver) identify(req *mdns.Msg) identity {
	opt := req.IsEdns0()
	if opt == nil {
		return identity{source: "internet"}
	}
	var ecs net.IP
	view := ""
	for _, o := range opt.Option {
		switch v := o.(type) {
		case *mdns.EDNS0_LOCAL:
			if v.Code == ViewOption && strings.HasPrefix(string(v.Data), GKEView) {
				view = strings.TrimPrefix(string(v.Data), GKEView)
			}
		case *mdns.EDNS0_SUBNET:
			ecs = v.Address
		}
	}
	if view != "" {
		id := identity{private: true, viaCluster: true, viaView: true, source: "gce-vm"}
		if r.opts.Cluster != nil {
			if name, network, ok := r.opts.Cluster(view); ok {
				id.cluster, id.network = name, network
				if p := strings.Split(name, "/"); len(p) > 3 {
					id.region = regionOf(p[3])
					if isZonalLocation(p[3]) {
						id.zone = p[3]
					}
				}
				// A pod's node's zone, from the pod's address the
				// node's DNS adds (cluster scope's data plane).
				if ecs != nil && r.opts.PodZone != nil {
					if z := r.opts.PodZone(name, ecs); z != "" {
						id.zone = z
					}
				}
				if ecs != nil {
					id.srcIP = ecs.String()
				}
				id.pod = PodInfo{Network: network, Zone: id.zone, Project: projectOf(name), GKECluster: name}
			}
		}
		id.project = projectOf(id.network)
		return id
	}
	if ecs == nil {
		return identity{source: "internet"}
	}
	id := identity{private: true, viaCluster: true, source: "gce-vm", srcIP: ecs.String()}
	switch {
	case r.opts.Pod != nil:
		if p, ok := r.opts.Pod(ecs); ok {
			id.network, id.pod = p.Network, p
			id.region = p.Region
			if id.region == "" {
				id.region = regionOf(p.Zone)
			}
		}
	case r.opts.PodNetwork != nil:
		if n, ok := r.opts.PodNetwork(ecs); ok {
			id.network = n
		}
	}
	id.project = projectOf(id.network)
	return id
}

// regionOf is a zone's region (us-central1-a's us-central1), a region
// itself otherwise.
func regionOf(loc string) string {
	if i := strings.LastIndex(loc, "-"); i > 0 && len(loc)-i == 2 {
		return loc[:i]
	}
	return loc
}

// projectOf is the project of a relative name (projects/P/...).
func projectOf(rel string) string {
	p := strings.Split(rel, "/")
	if len(p) > 1 && p[0] == "projects" {
		return p[1]
	}
	return ""
}

// ServeDNS answers one query.
func (r *Resolver) ServeDNS(w mdns.ResponseWriter, req *mdns.Msg) {
	r.serve(w, req, nil)
}

func (r *Resolver) serve(w mdns.ResponseWriter, req *mdns.Msg, inbound *identity) {
	_, udp := w.RemoteAddr().(*net.UDPAddr)
	proto := "TCP"
	if udp {
		proto = "UDP"
	}
	var id identity
	if inbound != nil {
		id = *inbound
		if a, ok := w.RemoteAddr().(*net.UDPAddr); ok {
			id.srcIP = a.IP.String()
		} else if a, ok := w.RemoteAddr().(*net.TCPAddr); ok {
			id.srcIP = a.IP.String()
		}
	} else {
		id = r.identify(req)
		if !id.private {
			if a, ok := w.RemoteAddr().(*net.UDPAddr); ok {
				id.srcIP = a.IP.String()
			} else if a, ok := w.RemoteAddr().(*net.TCPAddr); ok {
				id.srcIP = a.IP.String()
			}
		}
	}
	m, answered := r.answer(req, id, proto, r.opts.CloseUnanswered && id.viaCluster && !udp)
	if !answered {
		// The cluster's CoreDNS asks its next server: on REFUSED for a
		// Kubernetes Engine cluster's, on the closed connection for
		// another's.
		if !id.viaView {
			_ = w.Close()
			return
		}
		m = new(mdns.Msg)
		m.SetRcode(req, mdns.RcodeRefused)
	}
	size := 512
	if opt := req.IsEdns0(); opt != nil {
		size = int(opt.UDPSize())
		if size > MaxUDPSize {
			size = MaxUDPSize
		}
		m.SetEdns0(uint16(size), opt.Do())
	}
	if udp {
		m.Truncate(size)
	} else {
		m.Truncate(mdns.MaxMsgSize)
	}
	_ = w.WriteMsg(m)
}

// Answer is the response to req, without its size limits.
func (r *Resolver) Answer(req *mdns.Msg) *mdns.Msg {
	m, _ := r.answer(req, r.identify(req), "UDP", false)
	return m
}

// answer is the response to req from id; false when closeUnanswered and
// nothing of Cloud DNS's answers it.
func (r *Resolver) answer(req *mdns.Msg, id identity, proto string, closeUnanswered bool) (*mdns.Msg, bool) {
	m := new(mdns.Msg)
	m.SetReply(req)
	if len(req.Question) != 1 || req.Opcode != mdns.OpcodeQuery {
		m.SetRcode(req, mdns.RcodeFormatError)
		if req.Opcode != mdns.OpcodeQuery {
			m.SetRcode(req, mdns.RcodeNotImplemented)
		}
		return m, true
	}
	q := req.Question[0]
	sn := r.s.snapshot()
	if opt := req.IsEdns0(); opt != nil {
		id.do = opt.Do()
	}
	if !id.private {
		r.public(m, sn, q, id, proto)
		return m, true
	}
	m.RecursionAvailable = true
	m.Authoritative = false
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	res := r.resolve(ctx, sn, id, q.Name, q.Qtype, 0)
	dns64 := q.Qtype == mdns.TypeAAAA && r.dns64Applies(sn, id)
	if !res.handled {
		if closeUnanswered && !dns64 {
			return nil, false
		}
		res = r.upstream(ctx, q.Name, q.Qtype)
	}
	if dns64 {
		res = r.synthesize64(ctx, sn, id, q.Name, res)
	}
	m.Rcode = res.rcode
	m.Answer, m.Ns, m.Extra = res.answer, res.ns, res.extra
	if pol := sn.policyByNet[id.network]; pol != nil && pol.logging && id.network != "" {
		r.log(id, proto, q, m, res, id.project)
	} else if res.logZone != nil {
		r.log(id, proto, q, m, res, res.logZone.project)
	}
	return m, true
}

// resolution is the outcome of one step of the resolution order.
type resolution struct {
	handled            bool
	rcode              int
	answer, ns, extra  []mdns.RR
	authoritative      bool
	targetType, target string
	dest, egressErr    string
	// logZone is a public zone with query logging that answered.
	logZone *zoneView
}

func servfail(why string) resolution {
	return resolution{handled: true, rcode: mdns.RcodeServerFailure, egressErr: why}
}

// resolve follows Cloud DNS's name resolution order for a VPC network
// (https://docs.cloud.google.com/dns/docs/vpc-name-res-order, read
// 2026-12-01). A Kubernetes Engine cluster's pods first see the cluster's
// response policy and private zones; then, for the asking network:
//  1. the server policy's alternative name servers, which take every
//     query (SERVFAIL when none answers);
//  2. the network's response policy, longest suffix first;
//  3. the most specific private zone bound to the network: a private zone
//     answers from its records (NXDOMAIN when it has none), a forwarding
//     zone asks its targets (SERVFAIL when none answers), a peering zone
//     starts over as its target network;
//  4. internal DNS names, which a VM's /etc/hosts answers here;
//  5. public DNS, whose Cloud DNS public zones are answered here.
//
// Unhandled is the rest of public DNS.
func (r *Resolver) resolve(ctx context.Context, sn *snapshot, id identity, name string, qtype uint16, depth int) resolution {
	if depth > 8 {
		return servfail("CNAME chain too long")
	}
	lname := strings.ToLower(name)
	if id.cluster != "" {
		// The zonal service of the pod's node's zone first (#2350, round
		// 7): its response policy, then the most specific of its and the
		// global service's private zones, the zonal one on a tie
		// (UNVERIFIED, re-read 2026-12-02: zones-overview does not give
		// the order between a zonal and a global resource).
		zsn := r.zonalSnapshot(id)
		if zsn != nil {
			if rp := zsn.rpByCluster[id.cluster]; rp != nil {
				if res, ok := r.byRule(ctx, zsn, id, rp, name, qtype, depth); ok {
					return res
				}
			}
		}
		if rp := sn.rpByCluster[id.cluster]; rp != nil {
			if res, ok := r.byRule(ctx, sn, id, rp, name, qtype, depth); ok {
				return res
			}
		}
		gz := mostSpecific(sn.zonesOf("", id.cluster), lname)
		if zsn != nil {
			if zz := mostSpecific(zsn.zonesOf("", id.cluster), lname); zz != nil && (gz == nil || len(zz.apex) >= len(gz.apex)) {
				return r.fromZone(ctx, zsn, id, zz, name, qtype, depth)
			}
		}
		if gz != nil {
			return r.fromZone(ctx, sn, id, gz, name, qtype, depth)
		}
	}
	if id.network != "" {
		if pol := sn.policyByNet[id.network]; pol != nil && len(pol.alt) > 0 {
			res := r.exchange(ctx, sn, id, withSource(pol.alt, sn, pol.altEndpoints), name, qtype)
			res.targetType, res.target = "forwarding-policy", pol.name
			return res
		}
		if rp := sn.rpByNet[id.network]; rp != nil {
			if res, ok := r.byRule(ctx, sn, id, rp, name, qtype, depth); ok {
				return res
			}
		}
		z := mostSpecific(sn.zonesOf(id.network, ""), lname)
		// Compute Engine's PTR records for RFC 1918 addresses win over a
		// private zone less specific than their reverse zone
		// (10.in-addr.arpa., 168.192.in-addr.arpa., 16-31.172.in-addr.arpa.):
		// dns/docs/zones/zones-overview.
		if rz := rfc1918Reverse(lname); rz != "" && (z == nil || len(z.apex) < len(rz)) && (qtype == mdns.TypePTR || qtype == mdns.TypeANY) {
			if res, ok := r.internal(id, lname, qtype, false); ok && len(res.answer) > 0 {
				return res
			}
		}
		if z != nil {
			return r.fromZone(ctx, sn, id, z, name, qtype, depth)
		}
		// An unbound automated record (automated.go): a public cluster's
		// name for a network it is not connected to; NXDOMAIN for a
		// private cluster's.
		if uz := mostSpecific(sn.unbound, lname); uz != nil {
			if uz.anyNet {
				return r.fromZone(ctx, sn, id, uz, name, qtype, depth)
			}
			return resolution{handled: true, rcode: mdns.RcodeNameError, targetType: "private-zone", target: uz.name}
		}
		// 4. Compute Engine's internal DNS.
		if res, ok := r.internal(id, lname, qtype, false); ok {
			return res
		}
	}
	// The instance's own pods, on no network: unbound automated records.
	if id.network == "" && id.cluster == "" {
		if uz := mostSpecific(sn.unbound, lname); uz != nil {
			return r.fromZone(ctx, sn, id, uz, name, qtype, depth)
		}
	}
	if z := mostSpecific(sn.public, lname); z != nil {
		res := r.records(ctx, sn, id, z, name, qtype, depth)
		res.targetType, res.target = "external", z.name
		if z.logging {
			res.logZone = z
		}
		return res
	}
	// Names that never leave the VPC, or that public DNS answers
	// NXDOMAIN (localnames.go, #2755).
	if LocalNXDomain(lname) {
		return resolution{handled: true, rcode: mdns.RcodeNameError}
	}
	// Names under a top-level domain the root never delegates, which
	// public DNS answers NXDOMAIN (Undelegated, #2839).
	if Undelegated(lname) {
		return resolution{handled: true, rcode: mdns.RcodeNameError}
	}
	return resolution{}
}

// zonalSnapshot is the snapshot of the zonal service a cluster's pod
// sees: its node's zone's; when the node's zone is not known (a node not
// on the network), the first zone of the cluster's region whose service
// has a zone or response policy bound to the cluster. Nil for none.
func (r *Resolver) zonalSnapshot(id identity) *snapshot {
	if id.zone != "" {
		if zs := r.s.zonalIfAny(id.zone); zs != nil {
			return zs.snapshot()
		}
		return nil
	}
	p := strings.Split(id.cluster, "/")
	if len(p) < 4 {
		return nil
	}
	for _, loc := range locations.Zones(regionOf(p[3])) {
		zs := r.s.zonalIfAny(loc)
		if zs == nil {
			continue
		}
		sn := zs.snapshot()
		if sn.rpByCluster[id.cluster] != nil || len(sn.zonesOf("", id.cluster)) > 0 {
			return sn
		}
	}
	return nil
}

// byRule answers from rp's rule for name, if one applies and is not a
// bypass.
func (r *Resolver) byRule(ctx context.Context, sn *snapshot, id identity, rp *rpView, name string, qtype uint16, depth int) (resolution, bool) {
	rule := rp.match(strings.ToLower(name))
	if rule == nil || rule.bypass {
		return resolution{}, false
	}
	res := resolution{handled: true, targetType: "response-policy", target: rp.name}
	owner := name
	if qtype == mdns.TypeANY {
		for _, rrs := range rule.data {
			res.answer = append(res.answer, copyRRs(rrs, owner)...)
		}
		return res, true
	}
	if rrs := rule.data[qtype]; len(rrs) > 0 {
		res.answer = copyRRs(rrs, owner)
		return res, true
	}
	if c := rule.data[mdns.TypeCNAME]; len(c) > 0 {
		res.answer = copyRRs(c, owner)
		next := r.resolve(ctx, sn, id, c[0].(*mdns.CNAME).Target, qtype, depth+1)
		if !next.handled {
			next = r.upstream(ctx, c[0].(*mdns.CNAME).Target, qtype)
		}
		res.answer = append(res.answer, next.answer...)
		res.rcode = next.rcode
		return res, true
	}
	// NODATA: the name is the rule's, with no records of the type.
	return res, true
}

// fromZone answers name from a private, forwarding or peering zone.
func (r *Resolver) fromZone(ctx context.Context, sn *snapshot, id identity, z *zoneView, name string, qtype uint16, depth int) resolution {
	switch {
	case len(z.fwd) > 0:
		res := r.exchange(ctx, sn, id, withSource(z.fwd, sn, z.fwdEndpoints), name, qtype)
		res.targetType, res.target = "forwarding-zone", z.name
		return res
	case z.peer != "":
		// "Transitive DNS peering is supported, but only through a single
		// transitive hop": three networks at most.
		if id.peerHops >= 2 {
			res := servfail("DNS peering goes through one transitive hop at most")
			res.targetType, res.target = "peering-zone", z.name
			return res
		}
		next := id
		next.network, next.cluster, next.peerHops = z.peer, "", id.peerHops+1
		res := r.resolve(ctx, sn, next, name, qtype, depth)
		if res.targetType == "" || res.targetType == "external" {
			res.targetType, res.target = "peering-zone", z.name
		}
		return res
	}
	if z.reverse && (qtype == mdns.TypePTR || qtype == mdns.TypeANY) {
		// A managed reverse lookup zone answers PTR queries from Compute
		// Engine's internal DNS, for any address of its networks.
		if res, ok := r.internal(id, strings.ToLower(name), qtype, true); ok && len(res.answer) > 0 {
			res.targetType, res.target = "private-zone", z.name
			return res
		}
	}
	res := r.records(ctx, sn, id, z, name, qtype, depth)
	res.targetType, res.target = "private-zone", z.name
	return res
}

// internal is Compute Engine's internal DNS answer for name, from the
// asking network.
func (r *Resolver) internal(id identity, name string, qtype uint16, anyAddress bool) (resolution, bool) {
	if (r.opts.Internal == nil && r.opts.InternalFrom == nil) || id.network == "" {
		return resolution{}, false
	}
	var rrs []mdns.RR
	var rcode int
	var ok bool
	if r.opts.InternalFrom != nil {
		rrs, rcode, ok = r.opts.InternalFrom(id.pod, id.network, name, qtype, anyAddress)
	} else {
		rrs, rcode, ok = r.opts.Internal(id.network, name, qtype, anyAddress)
	}
	if !ok {
		return resolution{}, false
	}
	return resolution{handled: true, rcode: rcode, answer: rrs, targetType: "internal"}, true
}

// rfc1918Reverse is the reverse zone of RFC 1918's that holds name, "" for
// none.
func rfc1918Reverse(name string) string {
	switch {
	case strings.HasSuffix(name, ".10.in-addr.arpa.") || name == "10.in-addr.arpa.":
		return "10.in-addr.arpa."
	case strings.HasSuffix(name, ".168.192.in-addr.arpa.") || name == "168.192.in-addr.arpa.":
		return "168.192.in-addr.arpa."
	}
	for b := 16; b <= 31; b++ {
		z := fmt.Sprintf("%d.172.in-addr.arpa.", b)
		if strings.HasSuffix(name, "."+z) || name == z {
			return z
		}
	}
	return ""
}

// records answers name from z's records, following a CNAME out of the
// zone through the whole resolution order, and past it to public DNS.
func (r *Resolver) records(ctx context.Context, sn *snapshot, id identity, z *zoneView, name string, qtype uint16, depth int) resolution {
	zr := z.answer(name, qtype, r.answerCtx(id))
	if zr.alias != "" {
		zr = r.alias(ctx, sn, z, zr, qtype)
	}
	if id.do {
		zr = z.secure(zr)
	}
	res := resolution{handled: true, rcode: zr.rcode, answer: zr.answer, ns: zr.ns, extra: zr.extra}
	if zr.cnameChase != "" {
		next := r.resolve(ctx, sn, id, zr.cnameChase, qtype, depth+1)
		if !next.handled {
			next = r.upstream(ctx, zr.cnameChase, qtype)
		}
		res.answer = append(res.answer, next.answer...)
		res.ns, res.extra, res.rcode = next.ns, next.extra, next.rcode
	}
	return res
}

// exchange asks targets in turn and answers with the first response,
// whatever its code; SERVFAIL when none answers.
func (r *Resolver) exchange(ctx context.Context, sn *snapshot, id identity, targets []Target, name string, qtype uint16) resolution {
	q := new(mdns.Msg)
	q.SetQuestion(mdns.Fqdn(name), qtype)
	q.RecursionDesired = true
	q.SetEdns0(1232, false)
	var expanded []Target
	for _, t := range targets {
		if t.Domain == "" {
			expanded = append(expanded, t)
			continue
		}
		// A domain name target is resolved as the network resolves, but
		// "FQDN target resolution through another forwarding zone is not
		// supported"; "An FQDN target can resolve to up to 50 associated IP
		// addresses".
		for _, addr := range r.addressesOf(ctx, sn, id, t.Domain) {
			nt := targetOf(addr, "", "")
			nt.Private = nt.Private || t.Private
			nt.Source = t.Source
			expanded = append(expanded, nt)
			if len(expanded) == 50 {
				break
			}
		}
	}
	why := "no target"
	for _, t := range expanded {
		t.Network = id.network
		tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		resp, err := r.send(tctx, q, t)
		cancel()
		if err != nil || resp == nil {
			if err != nil {
				why = err.Error()
			}
			continue
		}
		res := resolution{handled: true, rcode: resp.Rcode, answer: resp.Answer, ns: resp.Ns, dest: t.Addr}
		for _, e := range resp.Extra {
			if e.Header().Rrtype != mdns.TypeOPT {
				res.extra = append(res.extra, e)
			}
		}
		return res
	}
	res := servfail(why)
	if len(expanded) > 0 {
		res.dest = expanded[0].Addr
	}
	return res
}

// addressesOf resolves a domain name target.
func (r *Resolver) addressesOf(ctx context.Context, sn *snapshot, id identity, domain string) []string {
	var out []string
	noFwd := *sn
	noFwd.zones = nil
	for _, z := range sn.zones {
		if len(z.fwd) == 0 {
			noFwd.zones = append(noFwd.zones, z)
		}
	}
	for _, t := range []uint16{mdns.TypeA, mdns.TypeAAAA} {
		res := r.resolve(ctx, &noFwd, id, mdns.Fqdn(domain), t, 1)
		if !res.handled {
			res = r.upstream(ctx, mdns.Fqdn(domain), t)
		}
		for _, a := range res.answer {
			switch v := a.(type) {
			case *mdns.A:
				out = append(out, v.A.String())
			case *mdns.AAAA:
				out = append(out, v.AAAA.String())
			}
		}
	}
	return out
}

// send sends q to t.
func (r *Resolver) send(ctx context.Context, q *mdns.Msg, t Target) (*mdns.Msg, error) {
	if r.opts.Exchange != nil {
		return r.opts.Exchange(ctx, q, t)
	}
	if t.Private {
		return nil, fmt.Errorf("%s is reached through a VPC network, which is not served here", t.Addr)
	}
	addr := net.JoinHostPort(t.Addr, "53")
	c := &mdns.Client{}
	resp, _, err := c.ExchangeContext(ctx, q, addr)
	if err == nil && resp != nil && resp.Truncated {
		resp, _, err = (&mdns.Client{Net: "tcp"}).ExchangeContext(ctx, q, addr)
	}
	return resp, err
}

// public answers q authoritatively from the public zones, or refuses it.
func (r *Resolver) public(m *mdns.Msg, sn *snapshot, q mdns.Question, id identity, proto string) {
	z := mostSpecific(sn.public, strings.ToLower(q.Name))
	if z == nil {
		m.Rcode = mdns.RcodeRefused
		return
	}
	res := z.answer(q.Name, q.Qtype, r.answerCtx(id))
	if res.alias != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		res = r.alias(ctx, sn, z, res, q.Qtype)
		cancel()
	}
	if id.do {
		res = z.secure(res)
	}
	m.Authoritative = res.authority
	m.Rcode = res.rcode
	m.Answer, m.Ns, m.Extra = res.answer, res.ns, res.extra
	if z.logging {
		r.log(id, proto, q, m, resolution{targetType: "external", target: z.name}, z.project)
	}
}

// upstream asks this machine's resolver: the rest of public DNS.
func (r *Resolver) upstream(ctx context.Context, name string, qtype uint16) resolution {
	m := new(mdns.Msg)
	r.forward(m, name, qtype)
	return resolution{handled: true, rcode: m.Rcode, answer: m.Answer, ns: m.Ns, extra: m.Extra, targetType: "external"}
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

// QueryLog is one logged query, with the fields of Cloud DNS's query
// logs (https://docs.cloud.google.com/dns/docs/monitoring, read
// 2026-12-01).
type QueryLog struct {
	// Project is the project the entry is written to: the asking
	// network's, or a public zone's.
	Project                                           string
	Time                                              time.Time
	QueryName, QueryType                              string
	ResponseCode                                      int
	Rdata                                             string
	SourceIP, SourceNetwork                           string
	VMInstanceID, VMInstanceName, VMProjectID, VMZone string
	AuthAnswer                                        bool
	Protocol                                          string
	DestinationIP, EgressError                        string
	TargetType, TargetName, SourceType                string
}

func (r *Resolver) log(id identity, proto string, q mdns.Question, m *mdns.Msg, res resolution, project string) {
	if r.opts.Log == nil || project == "" {
		return
	}
	var rd []string
	for _, a := range m.Answer {
		rd = append(rd, strings.ReplaceAll(a.String(), "\t", " "))
	}
	rdata := strings.Join(rd, "\n")
	if len(rdata) > 260 {
		// "Answer in presentation format, truncated to 260 bytes".
		rdata = rdata[:260]
	}
	e := QueryLog{Project: project, Time: time.Now(), QueryName: q.Name, QueryType: mdns.TypeToString[q.Qtype],
		ResponseCode: m.Rcode, Rdata: rdata, SourceIP: id.srcIP, AuthAnswer: m.Authoritative, Protocol: proto,
		DestinationIP: res.dest, EgressError: res.egressErr, TargetType: res.targetType, TargetName: res.target, SourceType: id.source}
	if id.network != "" {
		e.SourceNetwork = id.network[strings.LastIndex(id.network, "/")+1:]
	}
	if id.pod.Instance != "" {
		e.VMInstanceID, e.VMInstanceName, e.VMProjectID, e.VMZone = id.pod.ID, id.pod.Instance, id.pod.Project, id.pod.Zone
	}
	r.opts.Log(e)
}

// inboundListener is inbound forwarding's entry point for a network: a
// UDP and TCP listener on this machine that answers as the network
// resolves.
type inboundListener struct {
	udp, tcp *mdns.Server
	addr     string
}

// SetInbound runs one listener for each of networks and stops the rest.
func (r *Resolver) SetInbound(networks []string) {
	want := map[string]bool{}
	for _, n := range networks {
		want[n] = true
	}
	r.mu.Lock()
	if r.inbound == nil {
		r.inbound = map[string]*inboundListener{}
	}
	var stop []*inboundListener
	for n, l := range r.inbound {
		if !want[n] {
			stop = append(stop, l)
			delete(r.inbound, n)
		}
	}
	var start []string
	for n := range want {
		if _, ok := r.inbound[n]; !ok {
			start = append(start, n)
		}
	}
	r.mu.Unlock()
	for _, l := range stop {
		_ = l.udp.Shutdown()
		_ = l.tcp.Shutdown()
	}
	for _, n := range start {
		l, err := r.listenInbound(n)
		if err != nil {
			continue
		}
		r.mu.Lock()
		r.inbound[n] = l
		r.mu.Unlock()
	}
}

func (r *Resolver) listenInbound(network string) (*inboundListener, error) {
	host := r.opts.InboundHost
	if host == "" {
		host = "127.0.0.1"
	}
	pc, ln, err := listenUDPAndTCP(net.JoinHostPort(host, "0"))
	if err != nil {
		return nil, err
	}
	id := &identity{private: true, network: network, project: projectOf(network), source: "inbound-forwarding"}
	h := mdns.HandlerFunc(func(w mdns.ResponseWriter, req *mdns.Msg) { r.serve(w, req, id) })
	l := &inboundListener{udp: &mdns.Server{PacketConn: pc, Handler: h, UDPSize: MaxUDPSize},
		tcp: &mdns.Server{Listener: ln, Handler: h}, addr: pc.LocalAddr().String()}
	go func() { _ = l.udp.ActivateAndServe() }()
	go func() { _ = l.tcp.ActivateAndServe() }()
	return l, nil
}

// InboundAddrs are inbound forwarding's listeners (host:port), by
// network.
func (r *Resolver) InboundAddrs() map[string]string {
	out := map[string]string{}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for n, l := range r.inbound {
		out[n] = l.addr
	}
	return out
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
