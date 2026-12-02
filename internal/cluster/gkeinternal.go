package cluster

import (
	"context"
	"fmt"
	"strconv"
)

// CloudBurrow's own way into a Kubernetes Engine cluster's API server
// (#2365). The endpoint a cluster reports (127.0.0.1 and a published
// port, 6443's or, after an IP rotation, 6444's) is the user's, which a
// private cluster's authorized networks and private endpoint may close to
// this machine, as Google's close its public endpoint. GKE's own
// management never meets them, so CloudBurrow's calls (the kubeconfig in
// the cluster's directory) go to another published port, internalAPIPort,
// redirected in the control plane's network namespace to the API server
// and never filtered. A cluster made before it has no such port and keeps
// its one kubeconfig.

const internalAPIPort = 6446

// internalRedirect is the iptables rule (op -A, -C or -D) that sends the
// internal port to the API server.
func internalRedirect(op string) []string {
	return []string{"iptables", "-t", "nat", op, "PREROUTING", "-p", "tcp", "--dport", strconv.Itoa(internalAPIPort),
		"-j", "REDIRECT", "--to-ports", strconv.Itoa(defaultAPIPort)}
}

// keepInternalPort puts back the internal port's redirect (a restarted
// control plane container loses it) and reports whether the cluster has
// the port.
func (g *GKE) keepInternalPort(ctx context.Context, kind string) (bool, error) {
	if _, err := g.hostPort(ctx, kind, internalAPIPort); err != nil {
		return false, nil // made before the internal port
	}
	cp := kind + "-control-plane"
	r := g.runner()
	if _, err := r.Run(ctx, "docker", append([]string{"exec", cp}, internalRedirect("-C")...)...); err != nil {
		if _, err := r.Run(ctx, "docker", append([]string{"exec", cp}, internalRedirect("-A")...)...); err != nil {
			return true, fmt.Errorf("redirect the internal API port: %w", err)
		}
	}
	return true, nil
}

// HasInternalPort is whether the cluster has the internal port, so that a
// gate on its public endpoint leaves CloudBurrow's own calls through.
func (g *GKE) HasInternalPort(ctx context.Context, kind string) bool {
	_, err := g.hostPort(ctx, kind, internalAPIPort)
	return err == nil
}

// Gateway is the kind network's IPv4 gateway, the address this machine's
// connections through published ports come from.
func (g *GKE) Gateway(ctx context.Context) (string, error) { return g.gateway(ctx) }

// useInternalPort points the cluster's kubeconfig at the internal port,
// once its redirect is in place.
func (g *GKE) useInternalPort(ctx context.Context, kind string) error {
	has, err := g.keepInternalPort(ctx, kind)
	if err != nil || !has {
		return err
	}
	hp, err := g.hostPort(ctx, kind, internalAPIPort)
	if err != nil {
		return err
	}
	if _, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "config", "set-cluster", "kind-"+kind, "--server=https://"+hp); err != nil {
		return fmt.Errorf("point the kubeconfig at %s: %w", hp, err)
	}
	return nil
}
