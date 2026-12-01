package compute

import (
	"fmt"
	"sort"
	"strings"
)

// A Dataflow job's workers on their VPC network (#2266). Dataflow's
// workers are Compute Engine VMs on the job's network and subnetwork
// (dataflow/docs/guides/specifying-networks, read 2026-11-30), with the
// network tag "dataflow" (guides/routes-firewall: "Dataflow worker VMs
// have the dataflow network tag"), running as the job's worker service
// account (concepts/security-and-permissions: "the worker service
// account", by default the Compute Engine default service account), and
// they resolve the network's VMs by their internal DNS names as any VM on
// it does (compute/docs/internal-dns). A server a template reads or writes
// "must be accessible from the Dataflow workers' subnetwork"
// (templates/provided/kafka-to-bigquery).
//
// Here a job's workers are containers in this machine's Docker, not VMs,
// so each job is given a gateway (gateways.go) of its own: a pod on the
// network's VXLAN segment at an address of the job's subnetwork, carrying
// the tag dataflow and the job's service account, through which the
// workers' packets to the network's ranges travel (cmd/cloudburrow's
// dataflowvpc.go carries them; beamrun's cbvpc.py routes them in the
// workers' network namespace). To the network's VMs the workers are one
// more member: their ingress rules decide on the gateway's address, its
// tag and its account (sourceRanges, sourceTags, sourceServiceAccounts)
// in their own guests, as for any VM; the network's egress rules whose
// targets are the workers (targetTags dataflow, targetServiceAccounts the
// job's account, or every instance) are enforced in the gateway; and a
// packet reaches the VM's guest itself, so a server that starts after the
// job, or listens on the VM's internal IP only, is reached as on Google.

// DataflowWorkerTag is the network tag Dataflow's worker VMs carry.
const DataflowWorkerTag = "dataflow"

// WorkerTunnelIP is the address a worker gateway's clients' packets come
// from (their tunnel device's): the gateway translates it to its own
// address on the network.
const WorkerTunnelIP = "169.254.123.1"

// PutWorkerGateway adds (or keeps) the Dataflow gateway g.Key on
// g.Subnetwork (a relative name), with g's tags and service account, and
// answers its state; false when the subnetwork does not exist or has no
// free address.
func (s *Server) PutWorkerGateway(g Gateway) (GatewayState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.res[g.Subnetwork]
	if !ok {
		return GatewayState{}, false
	}
	g.Worker = true
	g.Network = str(sub, "network")
	g.Region = lastSeg(str(sub, "region"))
	if s.gateways == nil {
		s.gateways = map[string]*runGateway{}
	}
	if o, ok := s.gateways[g.Key]; ok && o.Subnetwork == g.Subnetwork && o.Network == g.Network {
		o.Tags, o.ServiceAccount = g.Tags, g.ServiceAccount
		return o.GatewayState, true
	}
	st := GatewayState{Gateway: g, Token: gwToken(g.Key)}
	st.IP = s.gatewayIPLocked(g)
	if st.IP == "" {
		return GatewayState{}, false
	}
	s.gateways[g.Key] = &runGateway{st}
	return st, true
}

// WorkerGateway is the Dataflow gateway key's state, its Pod the pod's IP
// once it has polled (and recently); false when there is none.
func (s *Server) WorkerGateway(key string) (GatewayState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.gateways[key]
	if !ok || !g.Worker {
		return GatewayState{}, false
	}
	st := g.GatewayState
	st.Pod = ""
	if p, ok := s.pods[gwRel(key)]; ok && s.opts.Now().Sub(p.seen) < podFresh {
		st.Pod = p.ip
	}
	return st, true
}

// DropWorkerGateway removes the Dataflow gateway key, whose address is
// then free.
func (s *Server) DropWorkerGateway(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g, ok := s.gateways[key]; ok && g.Worker {
		delete(s.gateways, key)
		delete(s.pods, gwRel(key))
	}
}

// WorkerSubnetwork is the relative name of the subnetwork a job's workers
// in region run on: subnetwork as the job names it (a complete URL,
// regions/R/subnetworks/S, or a name in region), else network's
// subnetwork in region (the first by name); "" when there is none.
func (s *Server) WorkerSubnetwork(project, network, subnetwork, region string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if subnetwork != "" {
		rel := Rel(subnetwork, project)
		if !strings.Contains(rel, "/") {
			rel = "projects/" + project + "/regions/" + region + "/subnetworks/" + rel
		}
		if _, ok := s.res[rel]; ok {
			return rel
		}
		return ""
	}
	var keys []string
	for k, o := range s.res {
		if strings.Contains(k, "/regions/"+region+"/subnetworks/") && str(o, "network") == network {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

// NetworkHasInstances is whether any instance's first interface is on
// network (a relative name), running or not.
func (s *Server) NetworkHasInstances(network string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") {
			continue
		}
		if v, ok := vmNetAny(k, o); ok && v.network == network {
			return true
		}
	}
	return false
}

// WorkerHosts are the internal DNS names a worker on network resolves,
// as a VM's guest gets them (vpcConfigLocked's host lines): "IP FQDN NAME"
// for each instance on the network, sorted.
func (s *Server) WorkerHosts(network string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") {
			continue
		}
		if v, ok := vmNetAny(k, o); ok && v.network == network {
			out = append(out, v.dnsIP()+" "+v.fqdn()+" "+v.name)
		}
	}
	sort.Strings(out)
	return out
}

// workerGatewayNFT is a Dataflow job's gateway's table. Like Cloud Run's
// (gatewayNFT), it sends its clients' packets (from its tunnel device,
// cbtun0) onto the network with its own address as the source; before it
// does, the network's egress rules that apply to the workers (fwRulesFor
// of self, which has their tag and account) decide, as a worker VM's own
// egress rules do. And it is the workers' address on the network: a
// connection to it from the network (vpc0) is sent on to the workers
// (WorkerTunnelIP, through cbtun0) under the network's ingress rules that
// apply to them, matched against members' addresses as a VM's guest
// matches them (writeIngressRules), with the implied deny ingress after;
// Dataflow's workers take connections on TCP 12345 and 12346 when a rule
// allows them (dataflow/docs/guides/routes-firewall, read 2026-12-01).
// The gateway itself takes none.
func workerGatewayNFT(self vmNet, members []vmNet, peerPods []string, rules []obj) string {
	in, eg := fwRulesFor(self, rules)
	var b strings.Builder
	b.WriteString("table inet cloudburrow {\n")
	b.WriteString("  chain ingress {\n    type filter hook input priority filter; policy accept;\n")
	b.WriteString("    iifname \"lo\" accept\n    ct state established,related accept\n    ct state invalid drop\n")
	if len(peerPods) > 0 {
		b.WriteString("    iifname != \"vpc0\" ip saddr " + nftSet(peerPods) + " udp dport 4789 accept\n")
	}
	b.WriteString("    counter drop comment \"a gateway takes no connection\"\n  }\n")
	b.WriteString("  chain to-workers {\n    type nat hook prerouting priority -100; policy accept;\n")
	fmt.Fprintf(&b, "    iifname \"vpc0\" ip daddr %s dnat ip to %s comment \"the workers' address\"\n", self.ip, WorkerTunnelIP)
	b.WriteString("  }\n")
	b.WriteString("  chain forward {\n    type filter hook forward priority filter; policy drop;\n")
	b.WriteString("    ct state established,related accept\n    ct state invalid drop\n")
	b.WriteString("    iifname \"cbtun0\" oifname != \"vpc0\" counter drop comment \"the workers reach only their network here\"\n")
	writeEgressRules(&b, self, eg, "iifname \"cbtun0\" ")
	b.WriteString("    iifname \"cbtun0\" accept comment \"implied allow egress\"\n")
	b.WriteString("    iifname \"vpc0\" oifname != \"cbtun0\" counter drop comment \"nothing but the workers is reached through them\"\n")
	writeIngressRules(&b, members, in, "iifname \"vpc0\" ", true)
	b.WriteString("    counter drop comment \"implied deny ingress\"\n  }\n")
	b.WriteString("  chain postrouting {\n    type nat hook postrouting priority 100; policy accept;\n")
	fmt.Fprintf(&b, "    oifname \"vpc0\" snat ip to %s comment \"the workers' address\"\n", self.ip)
	b.WriteString("  }\n}\n")
	return b.String()
}

func strsToAny(l []string) []any {
	out := make([]any, len(l))
	for i, v := range l {
		out[i] = v
	}
	return out
}
