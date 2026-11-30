package redisadmin

import (
	"fmt"
	"net"
	"strings"
	"sync"

	"cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// User-registered Private Service Connect connections (#1578), of a
// Memorystore for Valkey instance (endpoints[].connections[].psc_connection)
// and of a Memorystore for Redis Cluster (cluster_endpoints[].connections[]
// .psc_connection), as Google documents them
// (https://docs.cloud.google.com/memorystore/docs/valkey/multiple-vpcs-user-registered-psc-connection,
// https://docs.cloud.google.com/memorystore/docs/cluster/about-multiple-vpc-networking
// and .../cluster/multiple-vpcs-user-registered-psc-connection, read
// 2026-11-30): an instance created without --network or --endpoints has
// no connections; its service attachments (psc_attachment_details,
// psc_service_attachments) are the targets of forwarding rules the user
// creates in their consumer networks (Compute Engine
// forwardingRules.insert with --target-service-attachment), and the user
// then registers each forwarding rule with the instance (an update of
// endpoints or cluster_endpoints) by its psc_connection_id, IP address,
// forwarding rule, network and service attachment. Each network needs
// "two Private Service Connect connections": the discovery one and one
// "reserved for internal usage by the ... backend" (which "doesn't accept
// connections on port 6379"); an instance has "between 1 and 20 VPC
// networks" and "no more than 40 Private Service Connect connections in
// total"; and "to delete a Memorystore instance connected with
// user-registered Private Service Connect connections, you must delete and
// deregister the connections first". Automatically registered
// connections may stay beside user-registered ones.
//
// The service attachments: a CLUSTER mode instance's and a Redis
// cluster's are the discovery one (connection_type
// CONNECTION_TYPE_DISCOVERY) and the internal one (no connection type, as
// the guide's sample describe shows it); a CLUSTER_DISABLED instance's
// are its primary's and, with replicas, its reader's. Their names are
// this instance's own (Google's are in a tenant project, whose name it
// does not document).
//
// Checks where Google documents none (UNVERIFIED, re-read 2026-11-30, each
// INVALID_ARGUMENT): psc_connection_id, the IP address, forwarding_rule,
// network and service_attachment are required; the service attachment is
// one of the instance's; and, when this instance serves Compute Engine,
// the forwarding rule exists, targets that attachment, and has that IP
// address, network and pscConnectionId. connection_type is the
// attachment's, project_id the forwarding rule's project unless given.
// psc_connection_status is ACTIVE while the forwarding rule exists and
// targets the attachment, NOT_FOUND once it does not (the enum's two
// values). A connection carries a consumer VM's connections at the
// endpoint's address to the instance's nodes: Compute Engine resolves the
// attachment through PSCAttachment.

// ForwardingRules is what a user-registered connection is checked
// against: Compute Engine's forwarding rules. internal/service/compute's
// Server is one; a Networks without it checks no forwarding rule.
type ForwardingRules interface {
	// ForwardingRule describes the forwarding rule ref: its network and
	// target (relative names), IP address and pscConnectionId.
	ForwardingRule(ref string) (network, ip, target, pscConnectionID string, ok bool)
}

// maxPSCNetworks and maxPSCConnections are Google's limits.
const (
	maxPSCNetworks    = 20
	maxPSCConnections = 40
)

// userConn is one user-registered connection, as it is kept.
type userConn struct {
	ID         string `json:"id"`
	IP         string `json:"ip"`
	Rule       string `json:"forwardingRule"`
	Project    string `json:"project"`
	Network    string `json:"network"`
	Attachment string `json:"attachment"`
	// Kind is the attachment's connection type's name, "" for none.
	Kind string `json:"kind,omitempty"`
}

// pscAttachment is one service attachment of an instance: its link, its
// connection type's name ("" for the internal one), and the cluster
// Service and port its connections are carried to ("" for none).
type pscAttachment struct {
	Link    string
	Kind    string
	Service string
	Port    int
}

// attachmentsOf are r's service attachments, once its nodes are made.
func attachmentsOf(r *clusterRecord) []pscAttachment {
	m := nodesOwnerRE.FindStringSubmatch(r.Name)
	if m == nil || r.state == clusterpb.Cluster_CREATING {
		return nil
	}
	link := func(j int) string {
		if r.Valkey != nil {
			return fmt.Sprintf("projects/%s/regions/%s/serviceAttachments/%s-%d", m[1], m[2], m[3], j)
		}
		return fmt.Sprintf("projects/%s/regions/%s/serviceAttachments/%s-rc-%d", m[1], m[2], m[3], j)
	}
	if r.standalone() {
		base := ValkeyServerBase(r.Name)
		out := []pscAttachment{{Link: link(0), Kind: memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY.String(),
			Service: base + "-primary", Port: rolePort(r)}}
		for _, n := range r.Nodes {
			if !n.Primary {
				out = append(out, pscAttachment{Link: link(1), Kind: memorystorepb.ConnectionType_CONNECTION_TYPE_READER.String(),
					Service: base + "-reader", Port: rolePort(r)})
				break
			}
		}
		return out
	}
	disc := pscAttachment{Link: link(0), Kind: memorystorepb.ConnectionType_CONNECTION_TYPE_DISCOVERY.String()}
	if n := r.firstPrimary(); n != nil && n.port > 0 {
		// Any node answers CLUSTER SLOTS, and the nodes announce their
		// Services' cluster IPs, which a VM's pod reaches.
		disc.Service, disc.Port = n.Server, n.port
	}
	return []pscAttachment{disc, {Link: link(1)}}
}

// pscRegistry is every instance's service attachments, by link, which
// Compute Engine reads under its own lock: it has a lock of its own,
// never held while calling out.
type pscRegistry struct {
	mu    sync.Mutex
	links map[string]pscAttachment
	owner map[string]string
}

func (s *Server) pscReg() *pscRegistry {
	s.pscOnce.Do(func() { s.psc = &pscRegistry{links: map[string]pscAttachment{}, owner: map[string]string{}} })
	return s.psc
}

// publishAttachments records owner's attachments, replacing those it had.
func (s *Server) publishAttachments(owner string, atts []pscAttachment) {
	if s == nil {
		return
	}
	g := s.pscReg()
	g.mu.Lock()
	defer g.mu.Unlock()
	for l, o := range g.owner {
		if o == owner {
			delete(g.links, l)
			delete(g.owner, l)
		}
	}
	for _, a := range atts {
		g.links[a.Link], g.owner[a.Link] = a, owner
	}
}

// dropAttachments forgets a deleted instance's attachments.
func (s *Server) dropAttachments(owner string) { s.publishAttachments(owner, nil) }

// PSCAttachment resolves a Memorystore service attachment
// (projects/P/regions/R/serviceAttachments/N) for Compute Engine: the
// cluster Service and port its endpoints' connections go to ("" when
// none, as for the internal attachment), and ok when an instance has it.
// It takes no lock but its own, so it may be called under Compute
// Engine's.
func (s *Server) PSCAttachment(link string) (service string, port int, ok bool) {
	if s == nil {
		return "", 0, false
	}
	g := s.pscReg()
	g.mu.Lock()
	defer g.mu.Unlock()
	a, ok := g.links[link]
	return a.Service, a.Port, ok
}

// pscIn is one connection of a request, either API's.
type pscIn struct {
	auto bool
	conn userConn
}

// checkUserEndpoints checks the user-registered connections asked (each
// endpoint's, in order) against r's attachments and Compute Engine, and
// returns them as kept, with their connection types and projects filled
// in. autoNets is the number of networks automatically registered beside
// them. Call with c.mu held.
func (c *clusters) checkUserEndpoints(r *clusterRecord, eps [][]pscIn, autoNets int, field string) ([][]userConn, error) {
	byLink := map[string]pscAttachment{}
	for _, a := range attachmentsOf(r) {
		byLink[a.Link] = a
	}
	var rules ForwardingRules
	if nets := c.api.vpc(); nets != nil {
		rules, _ = nets.(ForwardingRules)
	}
	var out [][]userConn
	seen := map[string]bool{}
	networks := map[string]bool{}
	total := autoNets * 2
	for i, ep := range eps {
		var group []userConn
		for j, in := range ep {
			if in.auto {
				continue
			}
			u := in.conn
			at := fmt.Sprintf("%s[%d].connections[%d].psc_connection", field, i, j)
			for _, f := range [][2]string{{"psc_connection_id", u.ID}, {"ip_address", u.IP}, {"forwarding_rule", u.Rule},
				{"network", u.Network}, {"service_attachment", u.Attachment}} {
				if f[1] == "" {
					return nil, apierror.InvalidArgument("%s.%s is required", at, f[0])
				}
			}
			if net.ParseIP(u.IP) == nil {
				return nil, apierror.InvalidArgument("%s.ip_address %q is not an IP address", at, u.IP)
			}
			u.Rule, u.Network, u.Attachment = relName(u.Rule), relName(u.Network), relName(u.Attachment)
			a, ok := byLink[u.Attachment]
			if !ok {
				return nil, apierror.InvalidArgument("%s.service_attachment %q is not a service attachment of %s", at, u.Attachment, r.Name)
			}
			u.Kind = a.Kind
			p := strings.Split(u.Rule, "/")
			if len(p) != 6 || p[0] != "projects" || p[2] != "regions" || p[4] != "forwardingRules" {
				return nil, apierror.InvalidArgument("%s.forwarding_rule %q is not projects/{project}/regions/{region}/forwardingRules/{forwarding_rule}", at, u.Rule)
			}
			if u.Project == "" {
				u.Project = p[1]
			}
			if rules != nil {
				nw, ip, target, id, ok := rules.ForwardingRule(u.Rule)
				switch {
				case !ok:
					return nil, apierror.InvalidArgument("%s.forwarding_rule %q does not exist", at, u.Rule)
				case target != u.Attachment:
					return nil, apierror.InvalidArgument("%s.forwarding_rule %q targets %q, not service attachment %q", at, u.Rule, target, u.Attachment)
				case nw != u.Network:
					return nil, apierror.InvalidArgument("%s.network %q is not forwarding rule %q's network %q", at, u.Network, u.Rule, nw)
				case ip != u.IP:
					return nil, apierror.InvalidArgument("%s.ip_address %q is not forwarding rule %q's address %q", at, u.IP, u.Rule, ip)
				case id != u.ID:
					return nil, apierror.InvalidArgument("%s.psc_connection_id %q is not forwarding rule %q's pscConnectionId %q", at, u.ID, u.Rule, id)
				}
			}
			if seen[u.Rule] {
				return nil, apierror.InvalidArgument("%s.forwarding_rule %q is registered twice", at, u.Rule)
			}
			seen[u.Rule], networks[u.Network] = true, true
			total++
			group = append(group, u)
		}
		if len(group) > 0 {
			out = append(out, group)
		}
	}
	if len(networks)+autoNets > maxPSCNetworks {
		return nil, apierror.InvalidArgument("an instance is connected to at most %d VPC networks, not %d", maxPSCNetworks, len(networks)+autoNets)
	}
	if total > maxPSCConnections {
		return nil, apierror.InvalidArgument("an instance has at most %d Private Service Connect connections, not %d", maxPSCConnections, total)
	}
	return out, nil
}

// relName is a link's relative name (projects/...).
func relName(link string) string {
	if i := strings.Index(link, "/projects/"); i >= 0 && strings.Contains(link, "://") {
		return link[i+1:]
	}
	return link
}

// userConnActive reports whether u's forwarding rule still exists and
// targets its attachment. Call with c.mu held.
func (c *clusters) userConnActive(u userConn) bool {
	nets := c.api.vpc()
	if nets == nil {
		return true
	}
	rules, ok := nets.(ForwardingRules)
	if !ok {
		return true
	}
	_, _, target, _, found := rules.ForwardingRule(u.Rule)
	return found && target == u.Attachment
}

// valkeyUserEndpoints are r's user-registered connections, as
// memorystore.v1 returns them.
func (c *clusters) valkeyUserEndpoints(r *clusterRecord) []*memorystorepb.Instance_InstanceEndpoint {
	var out []*memorystorepb.Instance_InstanceEndpoint
	for _, group := range r.UserEndpoints {
		ie := &memorystorepb.Instance_InstanceEndpoint{}
		for _, u := range group {
			st := memorystorepb.PscConnectionStatus_ACTIVE
			if !c.userConnActive(u) {
				st = memorystorepb.PscConnectionStatus_NOT_FOUND
			}
			pc := &memorystorepb.PscConnection{PscConnectionId: u.ID, IpAddress: u.IP, ForwardingRule: u.Rule, ProjectId: u.Project,
				Network: u.Network, ServiceAttachment: u.Attachment, PscConnectionStatus: st,
				ConnectionType: memorystorepb.ConnectionType(memorystorepb.ConnectionType_value[u.Kind])}
			if u.Kind != "" {
				pc.Ports = &memorystorepb.PscConnection_Port{Port: 6379}
			}
			ie.Connections = append(ie.Connections, &memorystorepb.Instance_ConnectionDetail{
				Connection: &memorystorepb.Instance_ConnectionDetail_PscConnection{PscConnection: pc}})
		}
		out = append(out, ie)
	}
	return out
}

// clusterUserEndpoints are r's user-registered connections, as
// redis.cluster.v1 returns them.
func (c *clusters) clusterUserEndpoints(r *clusterRecord) []*clusterpb.ClusterEndpoint {
	var out []*clusterpb.ClusterEndpoint
	for _, group := range r.UserEndpoints {
		ce := &clusterpb.ClusterEndpoint{}
		for _, u := range group {
			st := clusterpb.PscConnectionStatus_PSC_CONNECTION_STATUS_ACTIVE
			if !c.userConnActive(u) {
				st = clusterpb.PscConnectionStatus_PSC_CONNECTION_STATUS_NOT_FOUND
			}
			ce.Connections = append(ce.Connections, &clusterpb.ConnectionDetail{Connection: &clusterpb.ConnectionDetail_PscConnection{
				PscConnection: &clusterpb.PscConnection{PscConnectionId: u.ID, Address: u.IP, ForwardingRule: u.Rule, ProjectId: u.Project,
					Network: u.Network, ServiceAttachment: u.Attachment, PscConnectionStatus: st,
					ConnectionType: clusterpb.ConnectionType(clusterpb.ConnectionType_value[u.Kind])}}})
		}
		out = append(out, ce)
	}
	return out
}

// valkeyPSCIn reads memorystore.v1 endpoints.
func valkeyPSCIn(eps []*memorystorepb.Instance_InstanceEndpoint) [][]pscIn {
	var out [][]pscIn
	for _, e := range eps {
		var group []pscIn
		for _, cn := range e.GetConnections() {
			pc := cn.GetPscConnection()
			if pc == nil {
				group = append(group, pscIn{auto: true})
				continue
			}
			group = append(group, pscIn{conn: userConn{ID: pc.GetPscConnectionId(), IP: pc.GetIpAddress(), Rule: pc.GetForwardingRule(),
				Project: pc.GetProjectId(), Network: pc.GetNetwork(), Attachment: pc.GetServiceAttachment()}})
		}
		out = append(out, group)
	}
	return out
}

// clusterPSCIn reads redis.cluster.v1 cluster_endpoints.
func clusterPSCIn(eps []*clusterpb.ClusterEndpoint) [][]pscIn {
	var out [][]pscIn
	for _, e := range eps {
		var group []pscIn
		for _, cn := range e.GetConnections() {
			pc := cn.GetPscConnection()
			if pc == nil {
				group = append(group, pscIn{auto: true})
				continue
			}
			group = append(group, pscIn{conn: userConn{ID: pc.GetPscConnectionId(), IP: pc.GetAddress(), Rule: pc.GetForwardingRule(),
				Project: pc.GetProjectId(), Network: pc.GetNetwork(), Attachment: pc.GetServiceAttachment()}})
		}
		out = append(out, group)
	}
	return out
}

// errUserConnections refuses deleting an instance with user-registered
// connections.
func errUserConnections(kind, name string) error {
	return apierror.FailedPrecondition("%s %s has user-registered Private Service Connect connections: delete and deregister them first", kind, name)
}
