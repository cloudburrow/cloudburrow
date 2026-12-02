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
// server — takes a port from it, never one of the instance's fixed ports,
// which are left out whether or not their service is enabled, so turning
// one on later finds its port free.
func confinePorts(cfg config.Config) {
	r, ok := cfg.ListenerRange()
	if !ok {
		return
	}
	portrange.Configure(r, fixedPorts(cfg))
}

// fixedPorts are the instance's fixed host ports: every endpoint's, and the
// Cloud SQL connectors' listener.
func fixedPorts(cfg config.Config) []int {
	var out []int
	for _, np := range cfg.Endpoints.Named() {
		if np.Port > 0 {
			out = append(out, np.Port)
		}
	}
	if _, p, err := net.SplitHostPort(cfg.CloudSQLConnectorAddr()); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}
