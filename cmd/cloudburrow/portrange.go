package main

import (
	"net"
	"net/url"
	"os"
	"regexp"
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
	claimClusterAPIPort(cfg)
}

// claimClusterAPIPort keeps the port of the instance's kind cluster's API
// server, which its kubeconfig names, from being handed out again: the
// cluster was made by an earlier `up`, which picked that port from the
// range, and keeps it for as long as it exists. On this machine the
// node's published port is bound and the allocator skips it, but on a
// compute host it is the host's until remote compute forwards it here,
// after the cluster starts; before that, the Session Manager tunnel to an
// AWS VM took it from the range in a moved instance's `up`, so kubectl
// reached sshd and the move failed with "instance failed to start" (PR #2456's
// run 47148810910, TestByocFirstRunWalkThrough and its two siblings).
func claimClusterAPIPort(cfg config.Config) {
	if p := kubeconfigServerPort(cfg.KubeconfigPath()); p > 0 {
		portrange.Claim(p)
	}
}

var kubeconfigServerRE = regexp.MustCompile(`(?m)^\s*server:\s*(\S+)`)

// kubeconfigServerPort is the port of the first server the kubeconfig at
// path names on a loopback address, or 0.
func kubeconfigServerPort(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	m := kubeconfigServerRE.FindSubmatch(b)
	if m == nil {
		return 0
	}
	u, err := url.Parse(string(m[1]))
	if err != nil {
		return 0
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return 0
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		return 0
	}
	return p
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
