package sqladmin

import (
	"net/http"
	"strconv"
	"strings"
)

// Private Service Connect's automatic endpoints (#2141): an instance with
// Private Service Connect may ask for endpoints in consumer networks,
// settings.ipConfiguration.pscConfig.pscAutoConnections, each a
// consumerNetwork (projects/P/global/networks/N) and an optional
// consumerProject. Cloud SQL makes each endpoint through the consumer
// network's service connection policy for the google-cloud-sql service
// class (the Network Connectivity API): the endpoint's address is
// answered as the entry's ipAddress, its connection state as status
// (ACTIVE once made) and the policy's as consumerNetworkStatus (VALID, or
// CONNECTION_POLICY_MISSING while the network has no policy, when "the
// endpoint won't be created" until one is). The endpoint's project is
// accepted by the instance's service attachment, as the consumer the
// instance asked for.
// (https://docs.cloud.google.com/sql/docs/postgres/configure-private-service-connect,
// re-read 2026-11-22.)

// AutoConsumer is one pscAutoConnections entry.
// CreatePolicy is pscConfig.pscAutoConnectionPolicyEnabled (#2348): the
// network is given a service connection policy when it has none.
type AutoConsumer struct {
	Network, Project string
	CreatePolicy     bool
}

// AutoConnection is one automatic endpoint's state.
// Policy and PolicyResult are the policy made for the network by
// pscAutoConnectionPolicyEnabled and the creation's result (#2348).
type AutoConnection struct {
	Network, Project, IP, Status, NetworkStatus, ForwardingRule string
	Policy, PolicyResult                                        string
}

// AutoConnector makes the automatic endpoints: the Network Connectivity
// API's service connectivity automation. It is never called with the
// instances' lock held.
type AutoConnector interface {
	// SetAutoConnections makes the endpoints of attachment those
	// consumers ask for; none removes them.
	SetAutoConnections(attachment, project, instance string, consumers []AutoConsumer) error
	// AutoConnections are the attachment's endpoints, in consumer order.
	AutoConnections(attachment string) []AutoConnection
}

// SetAutoConnector makes pscAutoConnections real through a; nil (no
// Compute Engine) leaves every entry without an endpoint.
func (s *Server) SetAutoConnector(a AutoConnector) {
	s.emu.Lock()
	s.autoConn = a
	s.emu.Unlock()
}

// SetAPIEnabled has DNS automation's status read whether the Cloud DNS
// API is enabled in a consumer project through f (#2348); nil takes every
// API as enabled.
func (s *Server) SetAPIEnabled(f func(project, api string) bool) {
	s.emu.Lock()
	s.apiEnabled = f
	s.emu.Unlock()
}

// The status of DNS automation's records in a consumer network (#2348),
// pscAutoConnections[].instanceAutoDnsStatus and, for the write endpoint,
// writeEndpointAutoDnsStatus: "If the Cloud DNS API isn't enabled, or the
// Private Service Connect service connection policy is missing, DNS
// automation can fail to create a per-instance DNS record or a global
// write endpoint DNS name" (configure-dns, read 2026-12-02), and both
// fields answer AUTO_DNS_OK or AUTO_DNS_FAILED (the Admin API reference's
// AutoDnsStatus). A network's records are made while its automatic
// endpoint is ACTIVE and the Cloud DNS API is enabled in the endpoint's
// project, which is what Cloud DNS serves (cmd/cloudburrow's
// refreshAutomated); they come back by themselves once the cause is
// fixed, where Google has you reconcile the networking
// (reconcilePscNetworking, accepted on patch; whether Google's come back
// without it is UNVERIFIED, re-read 2026-12-02).
const (
	autoDNSOK     = "AUTO_DNS_OK"
	autoDNSFailed = "AUTO_DNS_FAILED"
	dnsAPI        = "dns.googleapis.com"
)

// autoDNSStatus is the status of DNS automation's records at g, an
// automatic endpoint (nil when none is made) of consumer project.
func (s *Server) autoDNSStatus(project string, g *AutoConnection) string {
	if g == nil || g.IP == "" || g.Status != "ACTIVE" {
		return autoDNSFailed
	}
	s.emu.RLock()
	f := s.apiEnabled
	s.emu.RUnlock()
	if f != nil && !f(project, dnsAPI) {
		return autoDNSFailed
	}
	return autoDNSOK
}

// autoConsumers are spec's pscAutoConnections.
func (s Spec) autoConsumers() []AutoConsumer {
	pc, _ := s.ipConfig()["pscConfig"].(map[string]any)
	list, _ := pc["pscAutoConnections"].([]any)
	policy, _ := pc["pscAutoConnectionPolicyEnabled"].(bool)
	var out []AutoConsumer
	for _, e := range list {
		m, _ := e.(map[string]any)
		n, _ := m["consumerNetwork"].(string)
		p, _ := m["consumerProject"].(string)
		out = append(out, AutoConsumer{Network: strings.TrimSpace(n), Project: strings.TrimSpace(p), CreatePolicy: policy})
	}
	return out
}

// consumerProjects are the projects spec's automatic endpoints are made
// in, which its service attachment accepts.
func (s Spec) autoConsumerProjects() []string {
	var out []string
	for _, c := range s.autoConsumers() {
		if c.Project != "" {
			out = append(out, c.Project)
		} else if p := strings.Split(c.Network, "/"); len(p) > 1 {
			out = append(out, p[1])
		}
	}
	return out
}

// checkAutoConnections refuses pscAutoConnections without Private
// Service Connect, and an entry whose consumerNetwork is not a network's
// path ("This must be a resource path that includes both the host project
// and the network name", the Admin API reference). The wording is
// UNVERIFIED (re-read 2026-11-22: the reference quotes no error).
func checkAutoConnections(spec Spec) error {
	cs := spec.autoConsumers()
	if len(cs) == 0 {
		return nil
	}
	if !spec.pscEnabled() {
		return Errorf(http.StatusBadRequest, "Invalid request: settings.ipConfiguration.pscConfig.pscAutoConnections requires Private Service Connect: set pscConfig.pscEnabled.")
	}
	seen := map[string]bool{}
	for i, c := range cs {
		p := strings.Split(c.Network, "/")
		if len(p) != 5 || p[0] != "projects" || p[2] != "global" || p[3] != "networks" || p[1] == "" || p[4] == "" {
			return Errorf(http.StatusBadRequest, "Invalid request: pscAutoConnections[%d].consumerNetwork %q must be projects/{project}/global/networks/{network}.", i, c.Network)
		}
		k := c.Network + "|" + c.Project
		if seen[k] {
			return Errorf(http.StatusBadRequest, "Invalid request: pscAutoConnections[%d] repeats the consumer network %s.", i, c.Network)
		}
		seen[k] = true
	}
	return nil
}

// syncAutoConnections makes spec's automatic endpoints, or removes them
// when gone is set (the instance deleted) or none is asked for.
func (s *Server) syncAutoConnections(spec Spec, gone bool) {
	s.emu.RLock()
	a := s.autoConn
	s.emu.RUnlock()
	if a == nil {
		return
	}
	var cs []AutoConsumer
	if !gone && spec.pscEnabled() {
		cs = spec.autoConsumers()
	}
	_ = a.SetAutoConnections(pscServiceAttachment(spec), spec.Project, spec.Name, cs)
	if spec.ReadPool() {
		// Each node's (#2345): those of nodes a scale-in removed go.
		syncNodeAutoConnections(a, spec, maxPoolNodes, gone)
	}
}

// syncNodeAutoConnections makes the automatic endpoints of read pool
// spec's nodes 1 to upTo (#2345): a node's service attachment is given
// the pool's pscAutoConnections, each node an endpoint in every consumer
// network ("The list of settings for requested automatically-setup
// Private Service Connect (PSC) consumer endpoints that can be used to
// connect to this read pool node", PoolNodeConfig.pscAutoConnections); a
// node past nodeCount, or every node when gone, has none.
func syncNodeAutoConnections(a AutoConnector, spec Spec, upTo int, gone bool) {
	for i := 1; i <= upTo; i++ {
		var cs []AutoConsumer
		if !gone && spec.pscEnabled() && i <= spec.NodeCount {
			cs = spec.autoConsumers()
		}
		_ = a.SetAutoConnections(poolNodeAttachment(spec, i), spec.Project, poolNodeName(spec.Name, i), cs)
	}
}

// clearNodeAutoConnections removes the automatic endpoints of every node
// of spec, a read pool made a read replica (#2345).
func (s *Server) clearNodeAutoConnections(spec Spec) {
	s.emu.RLock()
	a := s.autoConn
	s.emu.RUnlock()
	if a != nil && spec.ReadPool() {
		syncNodeAutoConnections(a, spec, maxPoolNodes, true)
	}
}

// autoConnectionsJSON is pscConfig.pscAutoConnections with each entry's
// endpoint state, or nil when there are none.
func (s *Server) autoConnectionsJSON(spec Spec) []any {
	return s.autoConnectionsOf(spec, pscServiceAttachment(spec))
}

// autoConnectionsOf is spec's pscAutoConnections with the state of the
// endpoints of attachment, its own or a read pool node's (#2345), or nil
// when there are none.
func (s *Server) autoConnectionsOf(spec Spec, attachment string) []any {
	cs := spec.autoConsumers()
	if len(cs) == 0 {
		return nil
	}
	s.emu.RLock()
	a := s.autoConn
	s.emu.RUnlock()
	var got []AutoConnection
	if a != nil && spec.pscEnabled() {
		got = a.AutoConnections(attachment)
	}
	out := make([]any, 0, len(cs))
	for _, c := range cs {
		e := map[string]any{"consumerNetwork": c.Network}
		if c.Project != "" {
			e["consumerProject"] = c.Project
		}
		var made *AutoConnection
		for i, g := range got {
			if g.Network != c.Network || (c.Project != "" && g.Project != c.Project) {
				continue
			}
			made = &got[i]
			if g.NetworkStatus != "" && g.NetworkStatus != "STATE_UNSPECIFIED" {
				e["consumerNetworkStatus"] = g.NetworkStatus
			}
			if g.Status != "" {
				e["status"] = g.Status
			}
			if g.IP != "" {
				e["ipAddress"] = g.IP
			}
			if g.Policy != "" {
				e["serviceConnectionPolicy"] = g.Policy
			}
			if g.PolicyResult != "" {
				e["serviceConnectionPolicyCreationResult"] = g.PolicyResult
			}
		}
		if spec.pscEnabled() && spec.pscAutoDNS() {
			project := c.Project
			if made != nil && made.Project != "" {
				project = made.Project
			} else if project == "" {
				project = strings.Split(c.Network, "/")[1]
			}
			st := s.autoDNSStatus(project, made)
			e["instanceAutoDnsStatus"] = st
			if spec.pscWriteEndpointDNS() && attachment == pscServiceAttachment(spec) {
				e["writeEndpointAutoDnsStatus"] = st
			}
		}
		out = append(out, e)
	}
	return out
}

// withAutoConnections is settings with ipConfiguration.pscConfig's
// pscAutoConnections answered with their state, copying what it changes.
func (s *Server) withAutoConnections(st map[string]any, spec Spec) {
	list := s.autoConnectionsJSON(spec)
	if list == nil {
		return
	}
	ic, _ := st["ipConfiguration"].(map[string]any)
	pc, _ := ic["pscConfig"].(map[string]any)
	if pc == nil {
		return
	}
	nic := make(map[string]any, len(ic))
	for k, v := range ic {
		nic[k] = v
	}
	npc := make(map[string]any, len(pc))
	for k, v := range pc {
		npc[k] = v
	}
	npc["pscAutoConnections"] = list
	nic["pscConfig"] = npc
	st["ipConfiguration"] = nic
}

// checkReconcilePSC checks instances.patch's reconcilePscNetworking and
// reconcilePscNetworkingForce ("Set PSC config to the same value as the
// existing config to reconcile the PSC networking", the Admin API
// reference; configure-dns has a failed DNS automation fixed by
// reconciling, read 2026-12-02): booleans, as the API's query decoding
// answers another value. Every patch makes the instance's automatic
// endpoints and their records what its pscConfig asks for
// (syncAutoConnections), so a reconcile, forced or not, is that patch.
func checkReconcilePSC(r *http.Request) error {
	for _, q := range []string{"reconcilePscNetworking", "reconcilePscNetworkingForce"} {
		v := r.URL.Query().Get(q)
		if v == "" {
			continue
		}
		if _, err := strconv.ParseBool(v); err != nil || (v != "true" && v != "false") {
			return Errorf(http.StatusBadRequest, "Invalid value at '%s' (TYPE_BOOL), %q", q, v)
		}
	}
	return nil
}
