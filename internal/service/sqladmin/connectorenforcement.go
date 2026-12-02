package sqladmin

// Connector enforcement (#1524), as Google documents it (re-read
// 2026-12-01: https://docs.cloud.google.com/sql/docs/mysql/language-connectors
// and the Admin API's Settings.connectorEnforcement):
//
//   - "With connector enforcement, Cloud SQL rejects direct connections to
//     the database": REQUIRED is "Only allow connections that use Cloud
//     SQL Connectors", NOT_REQUIRED (the default) "Cloud SQL instances can
//     be connected without Cloud SQL Connectors". The Auth Proxy and the
//     language connectors, which reach the instance on 3307, are the
//     connections it allows.
//   - "You can't create read replicas for an instance that has connector
//     enforcement enabled. Similarly, if an instance has read replicas,
//     then you can't enable connector enforcement for the instance. This
//     limitation doesn't apply to the instances that have private service
//     access configured" (re-read 2026-12-01:
//     https://docs.cloud.google.com/sql/docs/postgres/replication; the
//     connectors page names the Private Service Connect case of it). An
//     instance on a VPC network (settings.ipConfiguration.privateNetwork)
//     keeps its replicas and gets new ones.
//
// Here a created instance's host tunnel is Gated (netfwd): its host port,
// the address a direct client dials, refuses each connection while the
// instance's connectorEnforcement is REQUIRED (DirectRefused), and its
// pooler's does too. CloudBurrow's own clients dial kubectl's port behind
// the gate (Engine.Addr): the connectors on 3307 (gcloud sql connect and
// the Auth Proxy among them), the Admin API, Cloud SQL Studio
// (executeSql), imports and exports, which run in the server's container.
// The server's pod takes connections only from the instance servers'
// pods, its replicas and standby among them (the provisioner's
// NetworkPolicy), so its private IP and its Private Service Connect
// endpoints, which a VM's connections reach through the Service, are
// refused too. A connection made before REQUIRED is kept: Google does not
// say it is dropped.

import (
	"context"
	"log"
	"net/http"
	"strings"
)

// Connector enforcement values, Settings.ConnectorEnforcement.
const (
	connectorRequired    = "REQUIRED"
	connectorNotRequired = "NOT_REQUIRED"
)

// ConnectorRequired is whether settings.connectorEnforcement is REQUIRED.
func (s Spec) ConnectorRequired() bool {
	v, _ := s.Settings["connectorEnforcement"].(string)
	return v == connectorRequired
}

// connectorEnforcementRule takes ConnectorEnforcement's values, and
// refuses another as the API's enum decoding does.
var connectorEnforcementRule = fieldRule{how: fieldKept, refuse: func(f string, v any) error {
	if v == nil {
		return nil
	}
	s, ok := v.(string)
	switch {
	case ok && (s == "" || s == "CONNECTOR_ENFORCEMENT_UNSPECIFIED" || s == connectorRequired || s == connectorNotRequired):
		return nil
	}
	return Errorf(http.StatusBadRequest, "Invalid value at 'body.settings.connector_enforcement' "+
		"(type.googleapis.com/google.cloud.sql.v1.ConnectorEnforcement), %v", v)
}}

// enforcementReplicasErr is the refusal of connector enforcement and read
// replicas together on an instance with no private services access. The
// wording is UNVERIFIED (re-read 2026-12-01): Google documents the
// limitation, not its error.
func enforcementReplicasErr(what string) error {
	return Errorf(http.StatusBadRequest, "Invalid request: %s: an instance with connector enforcement "+
		"(settings.connectorEnforcement REQUIRED) and no private services access cannot have read replicas.", what)
}

// enforcementBarsReplicas is whether spec's connector enforcement keeps
// it from having read replicas: it has no private services access.
func enforcementBarsReplicas(spec Spec) bool {
	return spec.ConnectorRequired() && spec.privateNetwork() == ""
}

// checkEnforcementReplica refuses a read replica of a primary that
// requires the connectors and has no private services access.
func checkEnforcementReplica(primary Spec) error {
	if enforcementBarsReplicas(primary) {
		return enforcementReplicasErr("cannot create a read replica of " + primary.Name)
	}
	return nil
}

// checkEnforcementPatchLocked refuses a patch that leaves an instance with
// read replicas requiring the connectors with no private services access.
// Called with emu held.
func (s *Server) checkEnforcementPatchLocked(cur, next Spec) error {
	if !enforcementBarsReplicas(next) || enforcementBarsReplicas(cur) {
		return nil
	}
	for _, c := range s.writes.byName {
		if c.spec.Project == cur.Project && c.spec.MasterInstanceName == cur.Name {
			return enforcementReplicasErr(cur.Name + " has read replicas (" + c.spec.Name + ")")
		}
	}
	return nil
}

// ConnectorEnforcer is a Provisioner that also keeps the cluster's side
// of connector enforcement: the NetworkPolicy that lets only the instance
// servers' pods reach a server that requires the connectors.
type ConnectorEnforcer interface {
	// EnforceConnectors makes server's policy what DirectRefused says.
	EnforceConnectors(ctx context.Context, server string) error
}

// noteEnforcementLocked records which servers require the connectors, for
// DirectRefused, and has the provisioner apply each change. Called with
// emu held, by every save.
func (s *Server) noteEnforcementLocked() {
	if s.writes == nil {
		return
	}
	seen := map[string]bool{}
	all := map[string]bool{}
	for _, c := range s.writes.byName {
		all[c.spec.ServerName()] = true
		if c.spec.ConnectorRequired() {
			seen[c.spec.ServerName()] = true
		}
	}
	var changed []string
	s.enforced.Range(func(k, _ any) bool {
		if !seen[k.(string)] {
			s.enforced.Delete(k)
			if all[k.(string)] {
				changed = append(changed, k.(string))
			}
		}
		return true
	})
	for k := range seen {
		if _, had := s.enforced.LoadOrStore(k, true); !had {
			changed = append(changed, k)
		}
	}
	e, ok := s.writes.prov.(ConnectorEnforcer)
	if !ok || len(changed) == 0 {
		return
	}
	s.goBackground(func() {
		for _, srv := range changed {
			if err := e.EnforceConnectors(s.lifetime(), srv); err != nil {
				log.Printf("cloudsql: connector enforcement of %s: %v", srv, err)
			}
		}
	})
}

// DirectRefused is whether a direct connection to server (a created
// instance's ServerName) is refused: its instance's connectorEnforcement
// is REQUIRED. It takes no lock the instances' writes hold, so a tunnel's
// gate can ask it as each connection arrives.
func (s *Server) DirectRefused(server string) bool {
	_, ok := s.enforced.Load(server)
	return ok
}

// publicAddr is the address a direct client reaches e at: its tunnel's
// host port, which refuses it while the instance requires the connectors.
func publicAddr(e Engine) string {
	if p, ok := e.(interface{ PublicAddr() string }); ok {
		if a := p.PublicAddr(); a != "" {
			return a
		}
	}
	return e.Addr()
}

// publicPoolerAddr is the host address of e's managed connection pooler
// a direct client dials, "" while it has none.
func publicPoolerAddr(e Engine) string {
	if p, ok := e.(interface{ PublicPoolerAddr() string }); ok {
		return p.PublicPoolerAddr()
	}
	if p, ok := e.(interface{ PoolerAddr() string }); ok {
		return p.PoolerAddr()
	}
	return ""
}

func orHost(f func() string) string {
	if f == nil {
		return ""
	}
	return strings.TrimSpace(f())
}
