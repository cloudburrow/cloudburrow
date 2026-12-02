package main

import (
	"net"
	"strconv"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// confinePorts gives this process the instance's port range (#2376), when
// it has one (config.ListenerRange): from then on each endpoint set to 0
// and every internal listener — the local mail sink, the tunnels' kubectl
// ports, the helpers' published container ports, the kind node's API
// server, the AlloyDB connectors' listener — takes a port from it, never
// one of the instance's fixed ports, which are left out whether or not
// their service is enabled, so turning one on later finds its port free.
func confinePorts(cfg config.Config) {
	r, ok := cfg.ListenerRange()
	if !ok {
		return
	}
	portrange.Configure(r, fixedPorts(cfg))
}

// fixedPorts are the ports the range leaves out: the instance's fixed
// host ports (every endpoint's, and the Cloud SQL and an explicit AlloyDB
// connector listener's), and, in a range derived from --port-base, the
// layouts of instances 100, 200, ... ports above it
// (config.LayoutPortsAbove).
func fixedPorts(cfg config.Config) []int {
	var out []int
	for _, np := range cfg.Endpoints.Named() {
		if np.Port > 0 {
			out = append(out, np.Port)
		}
	}
	for _, a := range []string{cfg.CloudSQLConnectorAddr(), cfg.AlloyDBConnector} {
		if _, p, err := net.SplitHostPort(a); err == nil {
			if n, err := strconv.Atoi(p); err == nil && n > 0 {
				out = append(out, n)
			}
		}
	}
	return append(out, cfg.LayoutPortsAbove()...)
}
