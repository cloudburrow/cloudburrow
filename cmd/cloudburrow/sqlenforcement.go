package main

import (
	"context"
	"fmt"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// Connector enforcement in the cluster (#1524,
// internal/service/sqladmin/connectorenforcement.go).
//
// The host side is the tunnels' gates (sqlProvisioner.refuses). In the
// cluster, a server whose instance requires the connectors takes
// connections only from the pods of instance servers (sqlServerPodLabel):
// its replicas, its standby, and the instances replicating from it as an
// external source. A VM's connection to its private IP or to a Private
// Service Connect endpoint, which reaches the server through its Service,
// comes from the VM's pod and is refused, and so is any other pod's.
// kubectl port-forward, the tunnel's own path, enters the pod's network
// namespace on the node and is not a NetworkPolicy peer, so the
// connectors, the Admin API and Studio are unaffected.

// sqlServerPodLabel marks the pods of created instances' servers.
const sqlServerPodLabel = "cloudburrow.dev/cloudsql-server"

// sqlConnectorPolicyName is the NetworkPolicy of server's pods while its
// instance requires the connectors.
func sqlConnectorPolicyName(server string) string {
	return components.SQLInstancePrefix + server + "-connectors"
}

// sqlConnectorPolicy is the NetworkPolicy that lets only instance
// servers' pods reach server's pods, its primary's and its standby's.
func sqlConnectorPolicy(namespace, instance, server string) string {
	return fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: %s
  namespace: %s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %q
spec:
  podSelector:
    matchExpressions:
      - key: app
        operator: In
        values: [%s, %s]
  policyTypes: [Ingress]
  ingress:
    - from:
        - podSelector:
            matchLabels:
              %s: "true"
`, sqlConnectorPolicyName(server), namespace, instance, components.SQLInstancePrefix+server,
		components.SQLStandbyPrefix+server, sqlServerPodLabel)
}

// EnforceConnectors applies or removes server's NetworkPolicy, as its
// instance's connectorEnforcement now is (sqladmin.ConnectorEnforcer).
func (p *sqlProvisioner) EnforceConnectors(ctx context.Context, server string) error {
	p.enforceMu.Lock()
	defer p.enforceMu.Unlock()
	if p.refused != nil && p.refused(server) {
		return p.inst.Apply(ctx, sqlConnectorPolicy(p.inst.Namespace, p.inst.Instance, server))
	}
	_, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "delete", "networkpolicy/"+sqlConnectorPolicyName(server), "--ignore-not-found")
	return err
}
