package redisadmin

import (
	"fmt"
	"strings"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Memorystore for Valkey's PSC auto-created endpoints as service
// connectivity automation makes them (#2543), when this instance serves
// Compute Engine and the Network Connectivity API.
//
// Google (https://docs.cloud.google.com/memorystore/docs/valkey/networking,
// read 2026-12-07): "The service connection policy must exist for your
// project, network, region, and gcp-memorystore service class"; "For
// each consumer VPC network, Memorystore for Valkey creates a separate
// pair of Private Service Connect endpoints", which "are resources
// (forwarding rules)" in the consumer project, their addresses on the
// consumer network; a policy's connection limit is "the number of
// instances that you want to create in the region" times two, and once
// reached it is increased "by updating the service connection policy".
// Network Connectivity
// (https://docs.cloud.google.com/vpc/docs/about-service-connection-policies,
// read 2026-12-07): "Endpoint IP addresses come from the policy's
// subnets"; "IPv4-only subnets support IPv4 endpoints. Dual-stack
// subnets support both IPv4 and IPv6 endpoints. IPv6-only subnets support
// IPv6 endpoints."; "If the service connection policy doesn't have a
// compatible subnet, the request fails, and no endpoint is created"; an
// IPv6 endpoint to an IPv4 service attachment is supported, "Private
// Service Connect automatically translates between the two IP versions";
// and a creation "blocked by an issue is retried periodically until the
// issue is resolved".
//
// So each of an instance's service attachments (userpsc.go: discovery and
// internal in CLUSTER mode, primary and reader in CLUSTER_DISABLED mode)
// is a producer of service class gcp-memorystore, whose consumers are the
// instance's networks, each with its connections' ip_version
// (networkconnectivity.SetProducer). An endpoint made answers its
// forwarding rule, address (an IPv6 endpoint's /96 at its first address)
// and pscConnectionId; a VM of the network reaches the instance there
// (Compute Engine's guest data plane: nftables for IPv4, relay6 for IPv6,
// to the node's or role's Service).
//
// Checked at create and at an endpoints update (INVALID_ARGUMENT,
// wording UNVERIFIED, re-read 2026-12-07): a network whose policy in the
// instance's region has no subnetwork that supports the connections'
// ip_version.
//
// UNVERIFIED (named in docs/gaps.md, re-read 2026-12-07), as Google
// documents neither:
//   - a network with no gcp-memorystore policy: here the connection
//     answers the host address the instance's clients reach (127.0.0.1,
//     ::1 for IPV6, #2505, #2513), as before, and gets its endpoint once a
//     policy is made;
//   - an endpoint automation has not made (the policy's limit reached, its
//     subnetworks out of addresses): no ip_address, forwarding_rule or
//     psc_connection_id, psc_connection_status NOT_FOUND, until it is.

// AutoConsumer is one network an instance's endpoints are asked in.
type AutoConsumer struct {
	Network, Project, IPVersion string
}

// AutoEndpoint is one endpoint's state: Status is ACTIVE once made,
// NetworkStatus the consumer network's policy state (VALID,
// CONNECTION_POLICY_MISSING, POLICY_LIMIT_REACHED, ...), Port the port
// a client dials at IP (what the endpoint carries to the instance).
type AutoEndpoint struct {
	Network, Project, IP, Status, NetworkStatus, ForwardingRule, PSCConnectionID string
	Port                                                                         int32
}

// PSCAutomation is service connectivity automation for the
// gcp-memorystore service class. It never calls back into this package
// but for PSCAttachment.
type PSCAutomation interface {
	// CompatibleSubnetworks are the subnetworks of network's policy in
	// region that give an endpoint of ipVersion its address, and false
	// when the network has no policy.
	CompatibleSubnetworks(network, region, ipVersion string) ([]string, bool)
	// SetAutoEndpoints makes attachment's endpoints those consumers ask
	// for; none removes them.
	SetAutoEndpoints(attachment, project, instance string, consumers []AutoConsumer) error
	// AutoEndpoints are attachment's endpoints, in consumer order.
	AutoEndpoints(attachment string) []AutoEndpoint
}

// SetPSCAutomation makes Valkey's PSC auto-created endpoints through a();
// a nil a, or nil from it, makes none.
func (s *Server) SetPSCAutomation(a func() PSCAutomation) { s.pscAuto = a }

func (s *Server) automation() PSCAutomation {
	if s == nil || s.pscAuto == nil {
		return nil
	}
	return s.pscAuto()
}

// checkPolicySubnets refuses a network of nets whose gcp-memorystore
// policy in region has no subnetwork for its ip_version, and answers
// whether each network has a policy.
func (s *MemorystoreServer) checkPolicySubnets(nets []valkeyNetwork, region string) (map[string]bool, error) {
	a := s.api.automation()
	if a == nil {
		return nil, nil
	}
	has := map[string]bool{}
	for _, n := range nets {
		v := n.ipVersion().String()
		subs, ok := a.CompatibleSubnetworks(n.Network, region, v)
		if !ok {
			continue
		}
		has[n.Network] = true
		if len(subs) == 0 {
			return nil, apierror.InvalidArgument("psc_auto_connections: the gcp-memorystore service connection policy of network %s in %s has no subnetwork that supports an %s endpoint (IPv4-only subnets support IPv4 endpoints, dual-stack subnets both, IPv6-only subnets IPv6 endpoints, from an internal IPv6 range)", n.Network, region, v)
		}
	}
	return has, nil
}

// valkeyAttachmentLink is a Valkey instance's j-th service attachment.
func valkeyAttachmentLink(name string, j int) (string, bool) {
	m := nodesOwnerRE.FindStringSubmatch(name)
	if m == nil {
		return "", false
	}
	return fmt.Sprintf("projects/%s/regions/%s/serviceAttachments/%s-%d", m[1], m[2], m[3], j), true
}

// valkeyAttachments is how many service attachments a Valkey instance
// has at most (userpsc.go's attachmentsOf).
const valkeyAttachments = 2

// syncAutoEndpoints asks automation for r's endpoints, when what it asks
// changed since it last did. Call with c.mu held.
func (c *clusters) syncAutoEndpoints(r *clusterRecord) {
	a := c.api.automation()
	if a == nil || r.Valkey == nil {
		return
	}
	m := nodesOwnerRE.FindStringSubmatch(r.Name)
	if m == nil {
		return
	}
	var cs []AutoConsumer
	for _, n := range r.Valkey.Networks {
		cs = append(cs, AutoConsumer{Network: n.Network, Project: n.Project, IPVersion: n.ipVersion().String()})
	}
	have := map[string]bool{}
	for _, at := range attachmentsOf(r) {
		have[at.Link] = true
	}
	key := fmt.Sprint(cs, have)
	if c.autoSynced[r.Name] == key {
		return
	}
	for j := 0; j < valkeyAttachments; j++ {
		link, _ := valkeyAttachmentLink(r.Name, j)
		var want []AutoConsumer
		if have[link] {
			want = cs
		}
		if err := a.SetAutoEndpoints(link, m[1], m[3], want); err != nil {
			return // asked again at the next read
		}
	}
	if c.autoSynced == nil {
		c.autoSynced = map[string]string{}
	}
	c.autoSynced[r.Name] = key
}

// dropAutoEndpoints removes a deleted Valkey instance's endpoints. Call
// with c.mu held.
func (c *clusters) dropAutoEndpoints(name string) {
	delete(c.autoSynced, name)
	a := c.api.automation()
	if a == nil || !c.valkey {
		return
	}
	m := nodesOwnerRE.FindStringSubmatch(name)
	if m == nil {
		return
	}
	for j := 0; j < valkeyAttachments; j++ {
		link, _ := valkeyAttachmentLink(name, j)
		_ = a.SetAutoEndpoints(link, m[1], m[3], nil)
	}
}

// autoEndpointsOf are the endpoints automation made for r, by attachment
// link and network; nil without automation.
func (c *clusters) autoEndpointsOf(r *clusterRecord) map[string]AutoEndpoint {
	a := c.api.automation()
	if a == nil {
		return nil
	}
	out := map[string]AutoEndpoint{}
	for j := 0; j < valkeyAttachments; j++ {
		link, ok := valkeyAttachmentLink(r.Name, j)
		if !ok {
			return nil
		}
		for _, e := range a.AutoEndpoints(link) {
			out[link+"|"+e.Network] = e
		}
	}
	return out
}

// withAutoEndpoint makes pac, the j-th connection of network n, the
// endpoint automation made for it (#2543): its forwarding rule, address,
// port and pscConnectionId. A network without a policy keeps the host address
// pac has (UNVERIFIED, re-read 2026-12-07, see above); one whose endpoint is not made
// answers none, NOT_FOUND.
func withAutoEndpoint(pac *memorystorepb.PscAutoConnection, made map[string]AutoEndpoint, attachment string) {
	e, ok := made[attachment+"|"+pac.GetNetwork()]
	if !ok || e.NetworkStatus == "CONNECTION_POLICY_MISSING" || e.NetworkStatus == "" || e.NetworkStatus == "STATE_UNSPECIFIED" {
		return
	}
	if e.Status != "ACTIVE" || e.IP == "" {
		pac.IpAddress, pac.ForwardingRule, pac.PscConnectionId = "", "", ""
		pac.PscConnectionStatus = memorystorepb.PscConnectionStatus_NOT_FOUND
		return
	}
	pac.IpAddress = e.IP
	if e.Port > 0 {
		pac.Ports = &memorystorepb.PscAutoConnection_Port{Port: e.Port}
	}
	pac.ForwardingRule = "https://www.googleapis.com/compute/v1/" + strings.TrimPrefix(e.ForwardingRule, "/")
	pac.PscConnectionId = e.PSCConnectionID
	if e.Project != "" {
		pac.ProjectId = e.Project
	}
	pac.PscConnectionStatus = memorystorepb.PscConnectionStatus_ACTIVE
}
