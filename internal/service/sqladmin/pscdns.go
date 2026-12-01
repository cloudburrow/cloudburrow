package sqladmin

// Private Service Connect's DNS names (#2348), and the connectors' PSC
// option (Go cloudsqlconn.WithPSC(), the Auth Proxy's --psc), as Google
// documents them (docs.cloud.google.com/sql/docs/postgres/configure-dns
// and configure-private-service-connect, read 2026-11-30):
//
//   - An instance with Private Service Connect has a per-instance DNS name,
//     INSTANCE_UID.PROJECT_DNS_LABEL.REGION.sql.goog. (dnsName, and a
//     dnsNames entry of connectionType PRIVATE_SERVICE_CONNECT, dnsScope
//     INSTANCE, recordManager CUSTOMER): the customer makes its record,
//     in a private zone of each network an endpoint is in. "The primary
//     instance and each replica instance have different per-instance DNS
//     names"; a read pool is an instance with one of its own.
//   - With DNS automation (pscConfig.pscAutoDnsEnabled, "Defaults to
//     disabled for new instances"; it needs Private Service Connect and
//     at least one pscAutoConnections entry), a second name,
//     INSTANCE_UID.PROJECT_DNS_LABEL.REGION.sql-psc.goog. (recordManager
//     CLOUD_SQL_AUTOMATION): "Cloud SQL provisions a per-instance DNS
//     record in all networks configured with Private Service Connect
//     auto-connections", pointing at the automatic endpoint in each.
//   - connect.get answers pscEnabled and those names, and the connectors
//     with their PSC option dial the name (the CLOUD_SQL_AUTOMATION one
//     first, else the legacy dnsName) at port 3307, where the server-side
//     proxy answers on the endpoint ("TCP port 3307 for connections
//     through Cloud SQL Auth Proxy").
//
//   - Each read pool node has names of its own (PoolNodeConfig and
//     ConnectPoolNodeConfig dnsName and dnsNames, "The list of DNS names
//     used by this read pool node"), as it has its own service attachment
//     and automatic endpoints (#2345): the node's names are made as an
//     instance's are, from the node's name, and its automated name's
//     record points at the node's automatic endpoint.
//   - With pscConfig.pscWriteEndpointDnsEnabled ("only supported for
//     Enterprise Plus instances in which --enable-psc-auto-dns is also
//     set", disabled on a new instance), a global name,
//     UID.PROJECT_DNS_LABEL.global.sql-psc.goog. (dnsScope CLUSTER,
//     recordManager CLOUD_SQL_AUTOMATION), whose record in every network
//     with automatic endpoints "always points to the current primary
//     instance of the replication cluster": it follows a switchover.
//     Here the name is the instance's own (its UID, as configure-dns's
//     describe example has it) and resolves to its cluster's primary:
//     itself while it is one, the primary it replicates from otherwise.
//     Whether a cluster whose two instances both enable it has one name
//     or two is UNVERIFIED (docs re-read 2026-11-30, still unanswered:
//     https://docs.cloud.google.com/sql/docs/postgres/configure-dns).
//
// Here the names are derived from the project and the instance, stable
// across reads and restarts as the service attachment's are. A VM resolves
// an automated name through its /etc/hosts block (Compute Engine's VPC
// model), and its endpoint's port 3307 is sent on to the connector
// listener pods reach. CloudBurrow serves no Cloud DNS, so a customer's
// own record for the legacy name cannot be made: a manual endpoint is
// reached by its address only (docs/gaps.md).

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
)

const (
	// pscLegacySuffix is the domain of the customer-managed name.
	pscLegacySuffix = ".sql.goog"
	// pscAutoSuffix is the domain of the automated name.
	pscAutoSuffix = ".sql-psc.goog"
	// pscGlobalSuffix is the domain of the write endpoint's name.
	pscGlobalSuffix = ".global.sql-psc.goog"
)

// pscAutoDNS is pscConfig.pscAutoDnsEnabled.
func (s Spec) pscAutoDNS() bool {
	pc, _ := s.ipConfig()["pscConfig"].(map[string]any)
	v, _ := pc["pscAutoDnsEnabled"].(bool)
	return v
}

// pscWriteEndpointDNS is pscConfig.pscWriteEndpointDnsEnabled.
func (s Spec) pscWriteEndpointDNS() bool {
	pc, _ := s.ipConfig()["pscConfig"].(map[string]any)
	v, _ := pc["pscWriteEndpointDnsEnabled"].(bool)
	return v
}

// checkPSCAutoDNS refuses DNS automation without Private Service Connect,
// or without an automatic endpoint for its records: "DNS automation can
// only be enabled when Private Service Connect is enabled", and "at least
// one Private Service Connect auto connection" must be specified
// (configure-dns). The wording is UNVERIFIED (re-read 2026-11-30: the
// page quotes no error).
func checkPSCAutoDNS(spec Spec) error {
	if spec.pscWriteEndpointDNS() {
		// "This feature is only supported for Enterprise Plus instances
		// in which --enable-psc-auto-dns is also set."
		if !spec.pscAutoDNS() {
			return Errorf(http.StatusBadRequest, "Invalid request: settings.ipConfiguration.pscConfig.pscWriteEndpointDnsEnabled requires DNS automation: set pscConfig.pscAutoDnsEnabled.")
		}
		if editionOf(spec) != "ENTERPRISE_PLUS" {
			return Errorf(http.StatusBadRequest, "Invalid request: settings.ipConfiguration.pscConfig.pscWriteEndpointDnsEnabled is only supported for the Cloud SQL Enterprise Plus edition (settings.edition ENTERPRISE_PLUS).")
		}
	}
	if !spec.pscAutoDNS() {
		return nil
	}
	if !spec.pscEnabled() {
		return Errorf(http.StatusBadRequest, "Invalid request: settings.ipConfiguration.pscConfig.pscAutoDnsEnabled requires Private Service Connect: set pscConfig.pscEnabled.")
	}
	if len(spec.autoConsumers()) == 0 {
		return Errorf(http.StatusBadRequest, "Invalid request: settings.ipConfiguration.pscConfig.pscAutoDnsEnabled requires at least one pscConfig.pscAutoConnections entry, whose networks get the DNS records.")
	}
	return nil
}

// pscDNSLabel is the project's DNS label: 13 lower-case base32 characters,
// the shape of Google's (2naantchj3tsc).
func pscDNSLabel(project string) string {
	h := sha256.Sum256([]byte("cloudburrow-psc-dns-label:" + project))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(h[:]))[:13]
}

// pscInstanceUID is the instance's 12 hexadecimal characters
// (d73a167a8c3a).
func pscInstanceUID(project, instance string) string {
	h := sha256.Sum256([]byte("cloudburrow-psc-instance:" + project + ":" + instance))
	return hex.EncodeToString(h[:6])
}

// pscNames are spec's Private Service Connect DNS names, without the
// trailing dot: the customer-managed one, and the automated one ("" when
// DNS automation is off). Both are "" without Private Service Connect.
func pscNames(spec Spec) (legacy, auto string) {
	if !spec.pscEnabled() {
		return "", ""
	}
	base := pscInstanceUID(spec.Project, spec.Name) + "." + pscDNSLabel(spec.Project) + "." + spec.region()
	legacy = base + pscLegacySuffix
	if spec.pscAutoDNS() {
		auto = base + pscAutoSuffix
	}
	return legacy, auto
}

// pscWriteEndpointName is spec's global write endpoint name, without the
// trailing dot, "" unless pscWriteEndpointDnsEnabled is on.
func pscWriteEndpointName(spec Spec) string {
	if !spec.pscEnabled() || !spec.pscAutoDNS() || !spec.pscWriteEndpointDNS() {
		return ""
	}
	return pscInstanceUID(spec.Project, spec.Name) + "." + pscDNSLabel(spec.Project) + pscGlobalSuffix
}

// poolNodeSpec is read pool spec's node i as pscNames sees it: the pool's
// settings, under the node's name.
func poolNodeSpec(spec Spec, i int) Spec {
	n := spec
	n.Name = poolNodeName(spec.Name, i)
	return n
}

// pscDNSNamesJSON are spec's dnsNames entries for Private Service Connect,
// the automated one first, as the connectors try it first, then the write
// endpoint's.
func pscDNSNamesJSON(spec Spec) []any {
	out := pscInstanceDNSNamesJSON(spec)
	if w := pscWriteEndpointName(spec); w != "" {
		out = append(out, map[string]any{"name": w + ".", "connectionType": "PRIVATE_SERVICE_CONNECT",
			"dnsScope": "CLUSTER", "recordManager": "CLOUD_SQL_AUTOMATION"})
	}
	return out
}

// pscInstanceDNSNamesJSON are the dnsScope INSTANCE entries of
// pscDNSNamesJSON: an instance's, or a read pool node's.
func pscInstanceDNSNamesJSON(spec Spec) []any {
	legacy, auto := pscNames(spec)
	var out []any
	if auto != "" {
		out = append(out, map[string]any{"name": auto + ".", "connectionType": "PRIVATE_SERVICE_CONNECT",
			"dnsScope": "INSTANCE", "recordManager": "CLOUD_SQL_AUTOMATION"})
	}
	if legacy != "" {
		out = append(out, map[string]any{"name": legacy + ".", "connectionType": "PRIVATE_SERVICE_CONNECT",
			"dnsScope": "INSTANCE", "recordManager": "CUSTOMER"})
	}
	return out
}

// pscInstanceJSON adds a Private Service Connect instance's DNS names to
// its resource, before casInstanceJSON adds a CAS instance's own.
func pscInstanceJSON(in map[string]any, spec Spec) {
	legacy, _ := pscNames(spec)
	if legacy == "" {
		return
	}
	in["dnsName"] = legacy + "."
	in["dnsNames"] = pscDNSNamesJSON(spec)
}

// specOfInstance is a created instance's spec, false for one `up` runs.
func (s *Server) specOfInstance(instance string) (Spec, bool) {
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.writes == nil {
		return Spec{}, false
	}
	c := s.writes.byName[instance]
	if c == nil {
		return Spec{}, false
	}
	return c.spec, true
}

// instanceDNSNames are every name the instance's server certificate
// carries, and its TLS server name may be: its own, and its Private
// Service Connect names.
func (s *Server) instanceDNSNames(project, instance string) []string {
	spec, ok := s.specOfInstance(instance)
	if !ok || spec.Project != project {
		return []string{dnsName(project, instance)}
	}
	// The write endpoints whose cluster's primary it is.
	return append(specDNSNames(spec), s.writeEndpointsOf(instance)...)
}

// specDNSNames are spec's own DNS name, its Private Service Connect names
// and its read pool nodes'.
func specDNSNames(spec Spec) []string {
	out := []string{dnsName(spec.Project, spec.Name)}
	add := func(sp Spec) {
		legacy, auto := pscNames(sp)
		for _, n := range []string{auto, legacy} {
			if n != "" {
				out = append(out, n)
			}
		}
	}
	add(spec)
	// A read pool's nodes are reached through it (#2348).
	for i := 1; i <= spec.NodeCount; i++ {
		add(poolNodeSpec(spec, i))
	}
	return out
}

// clusterPrimaryLocked is the primary of spec's replication cluster:
// spec itself, or the primary its replication chain starts at. The caller
// holds s.emu.
func (s *Server) clusterPrimaryLocked(spec Spec) Spec {
	for range 8 {
		m := s.writes.byName[spec.MasterInstanceName]
		if spec.MasterInstanceName == "" || m == nil {
			break
		}
		spec = m.spec
	}
	return spec
}

// writeEndpointsLocked maps each instance to the write endpoint names
// that resolve to it: those of the instances whose cluster primary it is.
// The caller holds s.emu.
func (s *Server) writeEndpointsLocked() map[string][]string {
	out := map[string][]string{}
	for _, c := range s.writes.byName {
		if w := pscWriteEndpointName(c.spec); w != "" {
			p := s.clusterPrimaryLocked(c.spec).Name
			out[p] = append(out[p], w)
		}
	}
	for _, v := range out {
		sort.Strings(v)
	}
	return out
}

// writeEndpointsOf are the write endpoint names resolving to instance.
func (s *Server) writeEndpointsOf(instance string) []string {
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.writes == nil {
		return nil
	}
	return s.writeEndpointsLocked()[instance]
}

// pscInstanceByName is the instance a Private Service Connect DNS name
// (with or without its trailing dot) is the name of, and the read pool
// node (from 1) a node's name names; a write endpoint's name names its
// cluster's current primary.
func (s *Server) pscInstanceByName(name string) (project, instance string, node int, ok bool) {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	if !strings.HasSuffix(name, pscLegacySuffix) && !strings.HasSuffix(name, pscAutoSuffix) {
		return "", "", 0, false
	}
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.writes == nil {
		return "", "", 0, false
	}
	is := func(sp Spec) bool {
		legacy, auto := pscNames(sp)
		return (legacy != "" && name == legacy) || (auto != "" && name == auto)
	}
	for _, c := range s.writes.byName {
		if is(c.spec) {
			return c.spec.Project, c.spec.Name, 0, true
		}
		for i := 1; i <= c.spec.NodeCount; i++ {
			if is(poolNodeSpec(c.spec, i)) {
				return c.spec.Project, c.spec.Name, i, true
			}
		}
		if w := pscWriteEndpointName(c.spec); w != "" && name == w {
			p := s.clusterPrimaryLocked(c.spec)
			return p.Project, p.Name, 0, true
		}
	}
	return "", "", 0, false
}

// serverNameInstance resolves a TLS server name to the instance it names
// (its own DNS name, or one of its Private Service Connect names), and the
// read pool node a node's name names (0 for the pool's read endpoint).
func (s *Server) serverNameInstance(name string) (project, instance string, node int, ok bool) {
	if project, instance, ok = parseDNSName(name); ok {
		return project, instance, 0, true
	}
	return s.pscInstanceByName(name)
}

// poolNodeDNSJSON sets read pool spec's node i's Private Service Connect
// names on its PoolNodeConfig or ConnectPoolNodeConfig (#2348): its
// customer-managed name as its dnsName, and its dnsNames.
func poolNodeDNSJSON(node map[string]any, spec Spec, i int) {
	ns := poolNodeSpec(spec, i)
	legacy, _ := pscNames(ns)
	if legacy == "" {
		return
	}
	node["dnsName"] = legacy + "."
	node["dnsNames"] = pscInstanceDNSNamesJSON(ns)
}

// connectPoolNodesJSON are a read pool's connectSettings nodes: each
// node's name, addresses and DNS names (ConnectPoolNodeConfig).
func (s *Server) connectPoolNodesJSON(spec Spec, host string) []any {
	var out []any
	for i := 1; i <= spec.NodeCount; i++ {
		name := poolNodeName(spec.Name, i)
		node := map[string]any{"name": name, "ipAddresses": ipAddressesJSON(spec.nodeSpec(i), host),
			"dnsName": dnsName(spec.Project, name) + "."}
		poolNodeDNSJSON(node, spec, i)
		out = append(out, node)
	}
	return out
}
