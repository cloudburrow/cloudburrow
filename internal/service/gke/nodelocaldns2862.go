package gke

import (
	"context"
	"slices"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// NodeLocal DNSCache on an existing Standard cluster (#2862), as Google
// documents it (re-read 2026-12-13:
// https://docs.cloud.google.com/kubernetes-engine/docs/how-to/nodelocal-dns-cache,
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/managing-clusters,
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/maintenance-windows-and-exclusions):
//
//   - `gcloud container clusters update CLUSTER_NAME
//     --update-addons=NodeLocalDNS=ENABLED` (or DISABLED): the cluster's
//     addonsConfig.dnsCacheConfig. "For Autopilot clusters, NodeLocal
//     DNSCache is enabled by default and can't be overridden";
//   - "This change requires recreating the nodes": "Configuring NodeLocal
//     DNSCache" is a manual change that "Does respect maintenance
//     policies", once per change, on all nodes of each Standard node pool,
//     with surge upgrades "regardless of whether blue-green is
//     configured"; "GKE waits for an open maintenance window ... and waits
//     for no active maintenance exclusion preventing node maintenance";
//     "GKE might not update the nodes immediately if the cluster has a
//     configured maintenance window or exclusion";
//   - to apply it at once, "call the gcloud container clusters upgrade
//     command, passing the --cluster-version flag with the same GKE
//     version that the node pool is already running";
//   - the re-created nodes carry addon.gke.io/node-local-dns-ds-ready=true
//     and run a node-local-dns pod (internal/cluster/gkenodelocaldns.go).
//
// Here the update is an UPDATE_CLUSTER operation that records the add-on
// and sets what new nodes are made with; each Standard pool is then due a
// re-creation, which the automatic upgrade loop starts, one pool at a time,
// as an UPGRADE_NODES operation when the maintenance policy allows a node
// upgrade now (no window, or inside it, and no NO_UPGRADES or
// NO_MINOR_OR_NODE_UPGRADES exclusion active). A same-version upgrade of a
// pool that is due one re-creates it at once.
// UNVERIFIED (re-read 2026-12-13): Google names neither operation's type,
// nor which exclusion scopes block this change ("preventing node
// maintenance" is read as the scopes that block node upgrades), nor the
// order or concurrency of the pools' re-creation.

// NodeLocalSyncer is a Backend that applies or removes a cluster's
// NodeLocal DNSCache for the nodes it has (after a re-creation).
type NodeLocalSyncer interface {
	SyncNodeLocalDNS(ctx context.Context, kind string) error
}

// dnsCacheEnabled is whether the add-on config enables NodeLocal DNSCache.
func dnsCacheEnabled(a *containerpb.AddonsConfig) bool {
	return a.GetDnsCacheConfig().GetEnabled()
}

// setDNSCacheLocked is an add-ons update that changes NodeLocal DNSCache:
// next is the cluster's add-ons once it is done. s.mu is held.
func (s *Server) setDNSCacheLocked(p parsed, e *entry, next *containerpb.AddonsConfig) (*containerpb.Operation, error) {
	c := e.cluster
	enabled := dnsCacheEnabled(next)
	if c.GetAutopilot().GetEnabled() {
		// UNVERIFIED wording (re-read 2026-12-13, kubernetes-engine/docs/how-to/nodelocal-dns-cache: it gives none); the rule is documented.
		return nil, status.Error(codes.InvalidArgument, "NodeLocal DNSCache is enabled by default on Autopilot clusters and cannot be disabled.")
	}
	kind, project, dc := e.kind, e.project, c.GetNetworkConfig().GetDnsConfig()
	var pools []string
	for _, np := range c.NodePools {
		pools = append(pools, np.Name)
	}
	return s.startSettingLocked(p, e, containerpb.Operation_UPDATE_CLUSTER, func(ctx context.Context) error {
		// The nodes made from now on (the re-created ones) have it.
		return s.setNodeDNS(ctx, kind, dc, enabled, project, false)
	}, func() {
		c.AddonsConfig = next
		e.extra.NodeLocalPending = pools
	}), nil
}

// nodeLocalPoolLocked is the pool of cluster e due a NodeLocal DNSCache
// re-creation, nil for none; pools since deleted are dropped.
func nodeLocalPoolLocked(e *entry) *containerpb.NodePool {
	for len(e.extra.NodeLocalPending) > 0 {
		if np := findPool(e.cluster, e.extra.NodeLocalPending[0]); np != nil {
			return np
		}
		e.extra.NodeLocalPending = e.extra.NodeLocalPending[1:]
	}
	return nil
}

// nodeLocalDueLocked is whether pool np of e is due a re-creation.
func nodeLocalDueLocked(e *entry, np *containerpb.NodePool) bool {
	return slices.Contains(e.extra.NodeLocalPending, np.Name)
}

// startNodeLocalRecreateLocked re-creates pool np's nodes for NodeLocal
// DNSCache, with surge upgrades, in an UPGRADE_NODES operation; when every
// node is replaced the pool is no longer due, and the cache's DaemonSet is
// applied or removed for the nodes the cluster has. s.mu is held.
func (s *Server) startNodeLocalRecreateLocked(p parsed, e *entry, np *containerpb.NodePool, u Upgrader, auto bool) (*containerpb.Operation, error) {
	sv, err := s.resolveNodeVersion(e.cluster, np.Version)
	if err != nil {
		return nil, err
	}
	pp := p
	pp.pool = np.Name
	kind, pool := e.kind, np.Name
	return s.startPoolReplaceOptsLocked(pp, e, np, sv, u, auto, func(context.Context) error { return nil }, replaceOpts{
		surgeOnly: true,
		after: func(ctx context.Context) error {
			if ns, ok := s.backend.(NodeLocalSyncer); ok {
				if err := ns.SyncNodeLocalDNS(ctx, kind); err != nil {
					return status.Errorf(codes.Internal, "Setting up NodeLocal DNSCache failed: %v", err)
				}
			}
			s.mu.Lock()
			e.extra.NodeLocalPending = slices.DeleteFunc(e.extra.NodeLocalPending, func(n string) bool { return n == pool })
			s.mu.Unlock()
			return nil
		}}), nil
}

// startNodeLocalRecreationsLocked starts, for each ready cluster due one
// whose maintenance policy allows node maintenance now, its next pool's
// re-creation. s.mu is held.
func (s *Server) startNodeLocalRecreationsLocked(now time.Time, u Upgrader) []*containerpb.Operation {
	var ops []*containerpb.Operation
	for _, e := range s.clusters {
		c := e.cluster
		if e.busy != "" || c.Status != containerpb.Cluster_RUNNING || len(e.extra.NodeLocalPending) == 0 {
			continue
		}
		if !AutoUpgradeAllowed(c.GetMaintenancePolicy(), now, true, false) {
			continue
		}
		np := nodeLocalPoolLocked(e)
		if np == nil {
			continue
		}
		p := parsed{project: e.project, location: c.Location, cluster: c.Name}
		if op, err := s.startNodeLocalRecreateLocked(p, e, np, u, true); err == nil {
			ops = append(ops, op)
		}
	}
	return ops
}
