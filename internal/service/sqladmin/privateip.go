package sqladmin

// Zones and private IP (#2141), as the Admin API reference and
// https://docs.cloud.google.com/sql/docs/postgres/configure-private-ip
// (read 2026-11-22) describe them:
//
//   - settings.locationPreference.zone is "the preferred Compute Engine
//     zone" and secondaryZone "the preferred Compute Engine zone for the
//     secondary/failover"; gceZone is the zone the instance serves from
//     and secondaryGceZone its standby's, swapped by a failover. Each must
//     be a zone of the instance's region. Unset, the region's first zone
//     serves and its second holds the standby.
//   - settings.ipConfiguration.privateNetwork puts the instance on a VPC
//     network through private services access: its private IP is taken
//     from the range allocatedIpRange names, or else from any VPC_PEERING
//     range allocated on the network, and answered as an ipAddresses entry
//     of type PRIVATE ("Private IP used when using private IPs and network
//     peering"). A network with no allocated range has no private services
//     connection, and the instance is refused as Google refuses it
//     (NETWORK_NOT_PEERED). ipv4Enabled false drops the PRIMARY address.
//   - The address is reachable from the network's VMs (PrivateEndpoints):
//     Compute Engine's VPC model sends a VM's connections to it on to the
//     instance's server.

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"net"
	"net/http"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// zones are a region's zones, as Compute Engine lists them.
func zonesOf(region string) []string { return locations.Zones(region) }

// zone is the zone of a server, by index: node 0's is
// locationPreference.zone (else the region's first), node 1's its
// secondaryZone (else the region's next zone after node 0's).
func (s Spec) zone(node int) string {
	zs := zonesOf(s.region())
	primary, secondary := s.preferredZones()
	if primary == "" {
		primary = zs[0]
	}
	if node == 0 {
		return primary
	}
	if secondary != "" {
		return secondary
	}
	for _, z := range zs {
		if z != primary {
			return z
		}
	}
	return primary
}

// preferredZones are settings.locationPreference's zone and secondaryZone.
func (s Spec) preferredZones() (zone, secondary string) {
	lp, _ := s.Settings["locationPreference"].(map[string]any)
	zone, _ = lp["zone"].(string)
	secondary, _ = lp["secondaryZone"].(string)
	return strings.TrimSpace(zone), strings.TrimSpace(secondary)
}

// checkZones refuses a zone outside the instance's region, and a
// secondary zone that is the primary's. The wording is UNVERIFIED
// (re-read 2026-11-22: https://docs.cloud.google.com/sql/docs/postgres/high-availability).
func checkZones(spec Spec) error {
	zone, secondary := spec.preferredZones()
	in := func(z string) bool {
		for _, x := range zonesOf(spec.region()) {
			if x == z {
				return true
			}
		}
		return false
	}
	if zone != "" && !in(zone) {
		return Errorf(http.StatusBadRequest, "Invalid request: Invalid value for settings.locationPreference.zone: %s is not a zone of the instance's region, %s.", zone, spec.region())
	}
	if secondary != "" && !in(secondary) {
		return Errorf(http.StatusBadRequest, "Invalid request: Invalid value for settings.locationPreference.secondaryZone: %s is not a zone of the instance's region, %s.", secondary, spec.region())
	}
	if secondary != "" && secondary == zone {
		return Errorf(http.StatusBadRequest, "Invalid request: settings.locationPreference.secondaryZone must be a different zone from zone, %s.", zone)
	}
	return nil
}

// ipConfig is settings.ipConfiguration.
func (s Spec) ipConfig() map[string]any {
	ic, _ := s.Settings["ipConfiguration"].(map[string]any)
	return ic
}

// privateNetwork is the instance's private IP network, relative
// (projects/P/global/networks/N), or "".
func (s Spec) privateNetwork() string {
	pn, _ := s.ipConfig()["privateNetwork"].(string)
	pn = strings.TrimSpace(pn)
	if pn == "" {
		return ""
	}
	if rel, ok := networkName(pn, s.Project); ok {
		return rel
	}
	return pn
}

// networkName is the relative name (projects/P/global/networks/N) of a
// network reference in project (a full URL, projects/P/..., global/... or
// a bare name), and false when it names none, as Compute Engine reads it.
func networkName(ref, project string) (string, bool) {
	rel := ref
	if i := strings.Index(rel, "/projects/"); i >= 0 && strings.Contains(rel, "://") {
		rel = rel[i+1:]
	} else if strings.HasPrefix(rel, "global/") {
		rel = "projects/" + project + "/" + rel
	} else if !strings.Contains(rel, "/") {
		rel = "projects/" + project + "/global/networks/" + rel
	}
	parts := strings.Split(rel, "/")
	if len(parts) != 5 || parts[0] != "projects" || parts[2] != "global" || parts[3] != "networks" {
		return "", false
	}
	return rel, true
}

// publicIP is whether ipConfiguration.ipv4Enabled is not false.
func (s Spec) publicIP() bool {
	v, ok := s.ipConfig()["ipv4Enabled"].(bool)
	return !ok || v
}

// pscEnabled is ipConfiguration.pscConfig.pscEnabled.
func (s Spec) pscEnabled() bool {
	pc, _ := s.ipConfig()["pscConfig"].(map[string]any)
	v, _ := pc["pscEnabled"].(bool)
	return v
}

// fallbackPrivateRange is where a private IP is taken from when Compute
// Engine is not served, so no allocated range can be read.
var fallbackPrivateRange = &net.IPNet{IP: net.IPv4(10, 112, 0, 0).To4(), Mask: net.CIDRMask(16, 32)}

// assignNetworkingLocked checks next's zones and connectivity and gives it
// its private IP: kept while its network and range keep it, else the first
// free address (from .3, as Cloud SQL's first instance in a range has) of
// the range. The caller holds s.emu.
func (s *Server) assignNetworkingLocked(next *Spec) error {
	if err := checkZones(*next); err != nil {
		return err
	}
	if err := checkAutoConnections(*next); err != nil {
		return err
	}
	if err := checkPSCAutoDNS(*next); err != nil {
		return err
	}
	pn := next.privateNetwork()
	if !next.publicIP() && pn == "" && !next.pscEnabled() {
		// UNVERIFIED wording (re-read 2026-11-22:
		// https://docs.cloud.google.com/sql/docs/postgres/configure-ip).
		return Errorf(http.StatusBadRequest, "Invalid request: At least one of Public IP or Private IP or PSC connectivity must be enabled.")
	}
	if pn == "" {
		next.PrivateIP, next.PrivateNetwork = "", ""
		return nil
	}
	ranges, names, err := s.privateRangesLocked(*next, pn)
	if err != nil {
		return err
	}
	if next.PrivateIP != "" && next.PrivateNetwork == pn {
		if ip := net.ParseIP(next.PrivateIP); ip != nil {
			for _, n := range names {
				if ranges[n].Contains(ip) {
					return nil
				}
			}
		}
	}
	next.PrivateIP = ""
	ip, err := s.freePrivateIPLocked(*next)
	if err != nil {
		return err
	}
	next.PrivateIP, next.PrivateNetwork = ip, pn
	return nil
}

// privateRangesLocked are the allocated ranges spec's private IP on
// network pn is taken from, by name, and their names in order.
func (s *Server) privateRangesLocked(spec Spec, pn string) (map[string]*net.IPNet, []string, error) {
	ranges := map[string]*net.IPNet{}
	var nets Networks
	if s.networks != nil {
		nets = s.networks()
	}
	named, _ := spec.ipConfig()["allocatedIpRange"].(string)
	switch {
	case nets == nil:
		ranges[""] = fallbackPrivateRange
	case named != "":
		if r, ok := nets.AllocatedRange(pn, named); ok {
			ranges[named] = r
		}
	default:
		ranges = nets.AllocatedRanges(pn)
	}
	if len(ranges) == 0 {
		// The network has no private services access connection: Google's
		// failure is NETWORK_NOT_PEERED (configure-private-ip). The
		// wording around it is UNVERIFIED (re-read 2026-11-22:
		// https://docs.cloud.google.com/sql/docs/postgres/configure-private-ip).
		return nil, nil, Errorf(http.StatusBadRequest, "Invalid request: Incorrect Service Networking config for instance: %s:%s:NETWORK_NOT_PEERED. "+
			"Allocate an IP range for private services access on %s (a global address with purpose VPC_PEERING) and connect it to "+
			"Service Networking (services.connections.create): a range with no connection is not peered (#2476).", spec.Project, spec.Name, pn)
	}
	names := make([]string, 0, len(ranges))
	for n := range ranges {
		names = append(names, n)
	}
	sort.Strings(names)
	return ranges, names, nil
}

// freePrivateIPLocked is the first free address (from .3, as Cloud SQL's
// first instance in a range has) of spec's private ranges: one no other
// instance, nor a read pool node (#1524), nor spec itself already has.
// The caller holds s.emu.
func (s *Server) freePrivateIPLocked(spec Spec) (string, error) {
	pn := spec.privateNetwork()
	ranges, names, err := s.privateRangesLocked(spec, pn)
	if err != nil {
		return "", err
	}
	used := map[string]bool{}
	if spec.PrivateNetwork == pn && spec.PrivateIP != "" {
		used[spec.PrivateIP] = true
	}
	for _, ip := range spec.NodeIPs {
		used[ip] = true
	}
	if s.writes != nil {
		for name, c := range s.writes.byName {
			if name == spec.Name || c.spec.PrivateNetwork != pn {
				continue
			}
			if c.spec.PrivateIP != "" {
				used[c.spec.PrivateIP] = true
			}
			for _, ip := range c.spec.NodeIPs {
				used[ip] = true
			}
		}
	}
	for _, n := range names {
		r := ranges[n]
		base := binary.BigEndian.Uint32(r.IP.To4())
		ones, bits := r.Mask.Size()
		size := uint32(1) << uint(bits-ones)
		for off := uint32(3); off+1 < size; off++ {
			b := make(net.IP, 4)
			binary.BigEndian.PutUint32(b, base+off)
			if !used[b.String()] {
				return b.String(), nil
			}
		}
	}
	return "", Errorf(http.StatusBadRequest, "Invalid request: Couldn't find free blocks in allocated IP ranges on %s.", pn)
}

// ipAddressesJSON is the instance's ipAddresses: PRIMARY unless
// ipv4Enabled is false, then PRIVATE when it has a private IP.
func ipAddressesJSON(spec Spec, host string) []any {
	out := []any{}
	if spec.publicIP() {
		out = append(out, map[string]any{"type": "PRIMARY", "ipAddress": host})
	}
	if spec.PrivateIP != "" {
		out = append(out, map[string]any{"type": "PRIVATE", "ipAddress": spec.PrivateIP})
	}
	return out
}

// PrivateEndpoint is a created instance's private IP on a VPC network.
type PrivateEndpoint struct {
	// Network is projects/P/global/networks/N.
	Network, IP string
	// Instance and Server name the instance and its server in the
	// cluster; DatabaseVersion says which port it serves.
	Instance, Server, DatabaseVersion string
	// PoolerPort, when set, is the port of the instance's managed
	// connection pooler beside its server's, which its private IP and its
	// Private Service Connect endpoints serve too (#2141).
	PoolerPort int
	// HostAddr is the host address the instance's server is reached at
	// ("" while its tunnel is down), and PoolerHostAddr its pooler's: what
	// a Dataflow job's private services relay sends the private IP's
	// connections to (#2215).
	HostAddr, PoolerHostAddr string
	// AutoDNSNames are the names Private Service Connect's DNS automation
	// records for the instance's automatic endpoints (#2348): "a
	// per-instance DNS record in all networks configured with Private
	// Service Connect auto-connections". Only a service attachment's
	// endpoint has them.
	AutoDNSNames []string
}

// PrivateEndpoints are every created instance's private IPs, for Compute
// Engine's VPC model, which makes them reachable from the network's VMs.
func (s *Server) PrivateEndpoints() []PrivateEndpoint {
	return s.endpointSnapshot().private
}

// PSCAttachment resolves a service attachment for a Private Service
// Connect endpoint of consumer (#2141): the instance publishing it, and
// whether consumer is on its pscConfig.allowedConsumerProjects.
func (s *Server) PSCAttachment(link, consumer string) (ep PrivateEndpoint, accepted, ok bool) {
	a, ok := s.endpointSnapshot().psc[link]
	if !ok {
		return PrivateEndpoint{}, false, false
	}
	for _, p := range a.allowed {
		if p == consumer {
			accepted = true
		}
	}
	return a.ep, accepted, true
}

// PSCPublisher is the instance that publishes a service attachment.
type PSCPublisher struct {
	Project, Instance, DNSName, DatabaseVersion string
}

// PSCInstance resolves a Private Service Connect instance's service
// attachment (pscServiceAttachmentLink) to the instance (#2257), for a
// Database Migration Service destination profile that reaches it so.
func (s *Server) PSCInstance(link string) (PSCPublisher, bool) {
	a, ok := s.endpointSnapshot().psc[link]
	if !ok {
		return PSCPublisher{}, false
	}
	return PSCPublisher{Project: a.project, Instance: a.ep.Instance, DNSName: a.dnsName,
		DatabaseVersion: a.ep.DatabaseVersion}, true
}

type pscAttachment struct {
	ep      PrivateEndpoint
	allowed []string
	project string
	// dnsName is the instance's (or the read pool node's) dnsName, with
	// its trailing dot: its Private Service Connect name (#2348), which
	// a Database Migration Service profile's host must be (#2257).
	dnsName string
}

type endpoints struct {
	private []PrivateEndpoint
	psc     map[string]pscAttachment
}

// endpointSnapshot is the instances' private endpoints. Compute Engine
// asks for them under its own lock, while an instance's write holds the
// instances' lock and asks Compute Engine for its networks: so it never
// waits on the instances' lock, and answers the last snapshot taken while
// a write holds it.
func (s *Server) endpointSnapshot() endpoints {
	if !s.emu.TryRLock() {
		s.epMu.Lock()
		defer s.epMu.Unlock()
		return s.epLast
	}
	var out endpoints
	if s.writes != nil {
		out.psc = map[string]pscAttachment{}
		// The write endpoint names (#2348), recorded at their cluster
		// primary's automatic endpoints.
		writeNames := s.writeEndpointsLocked()
		for _, c := range s.writes.byName {
			sp := c.spec
			if sp.Stopped() {
				continue
			}
			ep := PrivateEndpoint{Network: sp.PrivateNetwork, IP: sp.PrivateIP, Instance: sp.Name, Server: sp.ServerName(),
				DatabaseVersion: sp.DatabaseVersion}
			if sp.PGPooling() {
				ep.PoolerPort = PoolerPort
			}
			if c.engine != nil {
				// A Dataflow job's connection to the private IP is a direct
				// client's (#1524).
				ep.HostAddr = publicAddr(c.engine)
				if ep.PoolerPort != 0 {
					ep.PoolerHostAddr = publicPoolerAddr(c.engine)
				}
			}
			if sp.PrivateIP != "" {
				out.private = append(out.private, ep)
			}
			// Each read pool node's own private IP reaches its server
			// alone (#1524), and its pooler (#2345); the pool's, its read
			// endpoint's Service.
			var nodes []PrivateEndpoint
			if pe, ok := c.engine.(*poolEngine); ok {
				for i := 1; i <= sp.NodeCount; i++ {
					nep := PrivateEndpoint{Network: sp.PrivateNetwork, Instance: sp.Name,
						Server: poolNodeServer(sp.ServerName(), i), DatabaseVersion: sp.DatabaseVersion, PoolerPort: ep.PoolerPort}
					if i-1 < len(sp.NodeIPs) {
						nep.IP = sp.NodeIPs[i-1]
					}
					if ne := pe.node(i); ne != nil {
						nep.HostAddr = ne.Addr()
						if p, ok := ne.(interface{ PoolerAddr() string }); ok && nep.PoolerPort != 0 {
							nep.PoolerHostAddr = p.PoolerAddr()
						}
					}
					nodes = append(nodes, nep)
					if nep.IP != "" {
						out.private = append(out.private, nep)
					}
				}
			}
			if sp.pscEnabled() {
				pc, _ := sp.ipConfig()["pscConfig"].(map[string]any)
				var allowed []string
				projects, _ := pc["allowedConsumerProjects"].([]any)
				for _, p := range projects {
					if v, ok := p.(string); ok {
						allowed = append(allowed, v)
					}
				}
				// The projects of its automatic endpoints, which the
				// instance asked for.
				allowed = append(allowed, sp.autoConsumerProjects()...)
				ep.Network, ep.IP = "", ""
				if _, auto := pscNames(sp); auto != "" {
					ep.AutoDNSNames = []string{auto}
				}
				ep.AutoDNSNames = append(ep.AutoDNSNames, writeNames[sp.Name]...)
				legacy, _ := pscNames(sp)
				out.psc[pscServiceAttachment(sp)] = pscAttachment{ep: ep, allowed: allowed, project: sp.Project, dnsName: legacy + "."}
				// A read pool's nodes each publish their own (#2345), with
				// their own automated names (#2348).
				for i, nep := range nodes {
					nep.Network, nep.IP = "", ""
					legacy, auto := pscNames(poolNodeSpec(sp, i+1))
					if auto != "" {
						nep.AutoDNSNames = []string{auto}
					}
					out.psc[poolNodeAttachment(sp, i+1)] = pscAttachment{ep: nep, allowed: allowed, project: sp.Project, dnsName: legacy + "."}
				}
			}
		}
	}
	s.emu.RUnlock()
	sort.Slice(out.private, func(i, j int) bool { return out.private[i].IP < out.private[j].IP })
	s.epMu.Lock()
	s.epLast = out
	s.epMu.Unlock()
	return out
}

// pscServiceAttachment is a Private Service Connect instance's service
// attachment, projects/TENANT_PROJECT/regions/REGION/serviceAttachments/NAME
// as the Admin API reference gives its form: the tenant project and the
// name derived from the instance, stable across reads.
// poolNodeAttachment is the service attachment of read pool spec's node
// i (#2345): "The Private Service Connect (PSC) service attachment of the
// read pool node" (PoolNodeConfig.pscServiceAttachmentLink), one per node
// as each node is a server of its own, its name derived from the node's.
func poolNodeAttachment(spec Spec, i int) string {
	n := spec
	n.Name = poolNodeName(spec.Name, i)
	return pscServiceAttachment(n)
}

func pscServiceAttachment(spec Spec) string {
	h := crc32.ChecksumIEEE([]byte(spec.Project + ":" + spec.Name))
	return fmt.Sprintf("projects/%d/regions/%s/serviceAttachments/a-%08x-psc-service-attachment-%04x",
		100000000000+uint64(h)%900000000000, spec.region(), h, h>>16)
}
