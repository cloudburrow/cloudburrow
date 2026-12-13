package cluster

import (
	"context"
	"fmt"
	"sort"
	"sync/atomic"
)

// registryHosts are the containerd hosts.toml files every node of the
// instance gets, by registry (a directory of /etc/containerd/certs.d):
// the image mirror's (#2754) and Artifact Registry's. Set by `up` once
// they listen; nil before.
var registryHosts atomic.Pointer[func() map[string]string]

// SetRegistryHosts sets what RegistryHosts returns: the hosts.toml of
// each registry a node pulls from the machine.
func SetRegistryHosts(fn func() map[string]string) { registryHosts.Store(&fn) }

// RegistryHosts are the instance's hosts.toml files by registry, or nil.
func RegistryHosts() map[string]string {
	if fn := registryHosts.Load(); fn != nil {
		return (*fn)()
	}
	return nil
}

// WriteRegistryHosts writes each registry's hosts.toml into the node's
// /etc/containerd/certs.d, which containerd reads on every pull, so the
// next pull is sent where they say. Nothing is restarted.
func WriteRegistryHosts(ctx context.Context, r Runner, node string, hosts map[string]string) error {
	if len(hosts) == 0 {
		return nil
	}
	regs := make([]string, 0, len(hosts))
	for reg := range hosts {
		regs = append(regs, reg)
	}
	sort.Strings(regs)
	args := []string{"exec", node, "sh", "-c", `set -e
while [ $# -gt 1 ]; do
  mkdir -p "/etc/containerd/certs.d/$1"
  printf '%s' "$2" > "/etc/containerd/certs.d/$1/hosts.toml"
  shift 2
done`, "sh"}
	for _, reg := range regs {
		args = append(args, reg, hosts[reg])
	}
	if _, err := r.Run(ctx, "docker", args...); err != nil {
		return fmt.Errorf("configure node %s's registry mirrors: %w", node, err)
	}
	return nil
}

// writeRegistryHosts is WriteRegistryHosts with the instance's hosts, for
// a Kubernetes Engine node as it is made.
func (g *GKE) writeRegistryHosts(ctx context.Context, node string) error {
	return WriteRegistryHosts(ctx, g.runner(), node, RegistryHosts())
}
