package gke

import (
	"sort"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// DNSCluster is a cluster as Cloud DNS (#2350) sees it: its name, the kind
// cluster that runs it and its network, whose private zones its pods
// resolve.
type DNSCluster struct {
	// Name is projects/P/locations/L/clusters/C.
	Name string
	// Kind is the kind cluster's name.
	Kind string
	// Network is projects/P/global/networks/N.
	Network string
	// Running is whether the cluster is RUNNING, so its CoreDNS answers.
	Running bool
}

// DNSClusters are the clusters, by name.
func (s *Server) DNSClusters() []DNSCluster {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]DNSCluster, 0, len(s.clusters))
	for name, e := range s.clusters {
		out = append(out, DNSCluster{Name: name, Kind: e.kind, Network: e.cluster.GetNetworkConfig().GetNetwork(),
			Running: e.cluster.GetStatus() == containerpb.Cluster_RUNNING})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
