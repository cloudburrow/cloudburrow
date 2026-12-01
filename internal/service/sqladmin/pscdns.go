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
	"strings"
)

const (
	// pscLegacySuffix is the domain of the customer-managed name.
	pscLegacySuffix = ".sql.goog"
	// pscAutoSuffix is the domain of the automated name.
	pscAutoSuffix = ".sql-psc.goog"
)

// pscAutoDNS is pscConfig.pscAutoDnsEnabled.
func (s Spec) pscAutoDNS() bool {
	pc, _ := s.ipConfig()["pscConfig"].(map[string]any)
	v, _ := pc["pscAutoDnsEnabled"].(bool)
	return v
}

// checkPSCAutoDNS refuses DNS automation without Private Service Connect,
// or without an automatic endpoint for its records: "DNS automation can
// only be enabled when Private Service Connect is enabled", and "at least
// one Private Service Connect auto connection" must be specified
// (configure-dns). The wording is UNVERIFIED (re-read 2026-11-30: the
// page quotes no error).
func checkPSCAutoDNS(spec Spec) error {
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

// pscDNSNamesJSON are spec's dnsNames entries for Private Service Connect,
// the automated one first, as the connectors try it first.
func pscDNSNamesJSON(spec Spec) []any {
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
	out := []string{dnsName(project, instance)}
	if spec, ok := s.specOfInstance(instance); ok && spec.Project == project {
		legacy, auto := pscNames(spec)
		for _, n := range []string{auto, legacy} {
			if n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// pscInstanceByName is the instance a Private Service Connect DNS name
// (with or without its trailing dot) is the name of.
func (s *Server) pscInstanceByName(name string) (project, instance string, ok bool) {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	if !strings.HasSuffix(name, pscLegacySuffix) && !strings.HasSuffix(name, pscAutoSuffix) {
		return "", "", false
	}
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.writes == nil {
		return "", "", false
	}
	for _, c := range s.writes.byName {
		legacy, auto := pscNames(c.spec)
		if (legacy != "" && name == legacy) || (auto != "" && name == auto) {
			return c.spec.Project, c.spec.Name, true
		}
	}
	return "", "", false
}

// serverNameInstance resolves a TLS server name to the instance it names: its
// own DNS name, or one of its Private Service Connect names.
func (s *Server) serverNameInstance(name string) (project, instance string, ok bool) {
	if project, instance, ok = parseDNSName(name); ok {
		return project, instance, true
	}
	return s.pscInstanceByName(name)
}
