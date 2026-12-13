package compute

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync/atomic"
)

// What Cloud DNS's round 4 (#2350) asks Compute Engine for.
//
// Global internal DNS names (compute/docs/internal-dns and
// compute/docs/networking/migrate-to-zonal-dns, read 2026-12-02): a VM's
// global name is INSTANCE.c.PROJECT.internal, its zonal one
// INSTANCE.ZONE.c.PROJECT.internal. "The default internal DNS type is
// zonal DNS"; the metadata key VmDnsSetting, GlobalDefault ("the project
// has global DNS enabled") or ZonalOnly, set in the project's metadata or
// an instance's, which "overrides any vmDnsSetting setting inherited from
// the project metadata for that instance", chooses. Under ZonalOnly an
// instance "can use global DNS names to access only other instances in
// the same region and same project". The search path is
// "ZONE.c.PROJECT_ID.internal. c.PROJECT_ID.internal. google.internal."
// for zonal DNS and "c.PROJECT_ID.internal google.internal." for global.

// vmDNSSettingKey is the metadata key that chooses a VM's internal DNS.
const vmDNSSettingKey = "VmDnsSetting"

// globalDNSLocked is whether the VM o of project uses global DNS: its own
// VmDnsSetting, else its project's, GlobalDefault.
func (s *Server) globalDNSLocked(project string, o obj) bool {
	if v, ok := metadataItems(o["metadata"])[vmDNSSettingKey]; ok && v != "" {
		return v == "GlobalDefault"
	}
	return s.projectGlobalDNSLocked(project)
}

// projectGlobalDNSLocked is whether project's metadata sets GlobalDefault.
func (s *Server) projectGlobalDNSLocked(project string) bool {
	po, ok := s.res[projectRel(project)]
	return ok && metadataItems(po["commonInstanceMetadata"])[vmDNSSettingKey] == "GlobalDefault"
}

// globalFQDN is the VM's global internal DNS name.
func (v vmNet) globalFQDN() string { return v.name + ".c." + v.project + ".internal" }

// searchDomains are the guest's resolv.conf search domains.
func (v vmNet) searchDomains(global bool) string {
	if global {
		return "c." + v.project + ".internal google.internal"
	}
	return v.zone + ".c." + v.project + ".internal c." + v.project + ".internal google.internal"
}

// InternalAsker is who asks Compute Engine's internal DNS: a VM (Project,
// Zone and Name set), or another pod of the network (all empty).
type InternalAsker struct {
	Project, Zone, Name string
	// GKEPod is a Kubernetes Engine pod's query through its node's Cloud
	// DNS data plane (#2350, round 7).
	GKEPod bool
}

// InternalGlobalHost is the address of the VM whose global internal name
// is fqdn (INSTANCE.c.PROJECT.internal.) on network, as asker resolves it:
// a VM with global DNS reaches every VM of the project by it, one with
// zonal DNS only those of its own region; another asker (a pod) as its
// project's setting says. ok is false when no VM of network has the name
// or the asker may not use it.
func (s *Server) InternalGlobalHost(network, fqdn string, asker InternalAsker) (InternalHost, bool) {
	want := Rel(network, "")
	fqdn = strings.TrimSuffix(strings.ToLower(fqdn), ".")
	s.mu.Lock()
	defer s.mu.Unlock()
	global := false
	askerRegion := ""
	// vm: the asker is a VM. A Kubernetes Engine pod's query reaches its
	// node's metadata server, and the node is a VM of the cluster's
	// project in its zone, under its project's setting (#2851): under
	// zonal DNS the pod reaches the global names of the project's VMs in
	// its region, which its search path's c.PROJECT.internal asks
	// (kubernetes-engine/docs/concepts/kube-dns, compute/docs/internal-dns,
	// re-read 2026-12-13; UNVERIFIED for pods: Google states the rule for
	// instances).
	vm := asker.Name != ""
	switch {
	case vm:
		if o, ok := s.res[zoneRel(asker.Project, asker.Zone, "instances", asker.Name)]; ok {
			global = s.globalDNSLocked(asker.Project, o)
		}
		askerRegion = regionOfZone(asker.Zone)
	case asker.GKEPod && asker.Project != "" && asker.Zone != "":
		vm = true
		global = s.projectGlobalDNSLocked(asker.Project)
		askerRegion = regionOfZone(asker.Zone)
	}
	var rels []string
	for rel := range s.res {
		if strings.Contains(rel, "/instances/") && strings.Count(rel, "/") == 5 {
			rels = append(rels, rel)
		}
	}
	sort.Strings(rels)
	for _, rel := range rels {
		v, ok := vmNetAny(rel, s.res[rel])
		if !ok || v.gateway || v.speaker || Rel(v.network, "") != want || v.globalFQDN() != fqdn {
			continue
		}
		switch {
		case !vm:
			global = s.projectGlobalDNSLocked(v.project)
		case asker.Project != v.project:
			// Another project's global name: as its own project's setting.
			global = global && s.projectGlobalDNSLocked(v.project)
		}
		if !global && (!vm || asker.Project != v.project || regionOfZone(v.zone) != askerRegion) {
			return InternalHost{}, false
		}
		return InternalHost{FQDN: fqdn + ".", IP: v.ip, IP6: v.ip6}, true
	}
	return InternalHost{}, false
}

// PSCRecord is a DNS record Cloud SQL's DNS automation keeps for one of
// its automatic Private Service Connect endpoints (#2348): Name resolves
// to IP on Network.
type PSCRecord struct {
	Network, Project, Name, IP string
}

// AutomatedPSCRecords are the records of every accepted automatic
// endpoint (service connectivity automation's) whose producer names it
// (PrivateService.DNSNames), on its network whatever the asker's region:
// DNS automation "provisions a universal DNS record across all networks
// configured with" automatic connections (sql/docs/postgres/configure-
// private-service-connect, read 2026-12-02). Sorted by name.
func (s *Server) AutomatedPSCRecords() []PSCRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opts.ServiceAttachment == nil {
		return nil
	}
	var out []PSCRecord
	for k, o := range s.res {
		if !strings.Contains(k, "/forwardingRules/") || !s.automated[k] || net.ParseIP(str(o, "IPAddress")) == nil {
			continue
		}
		project := strings.Split(k, "/")[1]
		t, accepted, ok := s.opts.ServiceAttachment(str(o, "target"), project)
		if !ok || !accepted {
			continue
		}
		for _, n := range t.DNSNames {
			out = append(out, PSCRecord{Network: Rel(str(o, "network"), ""), Project: project, Name: strings.TrimSuffix(strings.ToLower(n), ".") + ".", IP: str(o, "IPAddress")})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Network+out[i].IP < out[j].Network+out[j].IP
	})
	return out
}

// ilbDNSNext spreads forwarded queries over an internal load balancer's
// backends.
var ilbDNSNext atomic.Uint64

// ilbDNSBackendLocked is the backend a query to an internal passthrough
// Network Load Balancer's forwarding rule at ip on network goes to, as a
// Cloud DNS forwarding target or alternative name server
// (dns/docs/zones/forwarding-zones, read 2026-12-02: "Type 1 ... An
// internal IP address of ... an internal passthrough Network Load
// Balancer"): a healthy backend VM of the rule's backend service, or any
// when none is healthy (a passthrough load balancer then sends to them
// all). The rule must take port 53 (its ports, or all ports). found is
// false for no such rule; an error is a rule with no backend VM, or whose
// backend's firewall rules do not let source in on port 53.
func (s *Server) ilbDNSBackendLocked(network, ip, source string) (lbEndpoint, bool, error) {
	want := Rel(network, "")
	var rels []string
	for rel, o := range s.res {
		if strings.Contains(rel, "/forwardingRules/") && str(o, "IPAddress") == ip && str(o, "loadBalancingScheme") == "INTERNAL" &&
			str(o, "backendService") != "" && Rel(str(o, "network"), "") == want {
			rels = append(rels, rel)
		}
	}
	sort.Strings(rels)
	for _, rel := range rels {
		o := s.res[rel]
		if ports := rulePorts(o); ports != nil {
			has := false
			for _, p := range ports {
				has = has || p == 53
			}
			if !has {
				continue
			}
		}
		set, ok := s.backendSetLocked(str(o, "backendService"))
		if !ok {
			continue
		}
		var healthy, all []lbEndpoint
		for _, g := range set.groups {
			for _, ep := range g.endpoints {
				if ep.hasVM && ep.running {
					all = append(all, ep)
				}
			}
			for _, ep := range g.healthy {
				if ep.hasVM && ep.running {
					healthy = append(healthy, ep)
				}
			}
		}
		pick := healthy
		if len(pick) == 0 {
			pick = all
		}
		if len(pick) == 0 {
			return lbEndpoint{}, true, fmt.Errorf("the internal load balancer %s has no running backend VM", lastSeg(rel))
		}
		ep := pick[int(ilbDNSNext.Add(1)%uint64(len(pick)))]
		v, ok := vmNetOf(ep.instance, s.res[ep.instance])
		if !ok {
			return lbEndpoint{}, true, ErrNoDNSTarget
		}
		if !s.firewallAllowsLocked(v, source, 53) {
			return lbEndpoint{}, true, fmt.Errorf("the firewall rules of %s do not allow %s on port 53", lastSeg(network), source)
		}
		ep.ip = v.ip
		return ep, true, nil
	}
	return lbEndpoint{}, false, nil
}

// dialILBDNS dials port 53 of the backend VM ep, at its own address.
func (s *Server) dialILBDNS(ctx context.Context, ep lbEndpoint) (net.Conn, error) {
	if d, ok := s.opts.LB.(InstanceDialer); ok {
		return d.InstanceDial(ctx, ep.vm, net.JoinHostPort(ep.ip, "53"))
	}
	addr, err := s.opts.LB.InstanceAddr(ctx, ep.vm, 53)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}
