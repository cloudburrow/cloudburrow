package gke

import (
	"sort"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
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
	// Project is the cluster's project, and DNS its networkConfig.dnsConfig
	// (Cloud DNS for GKE, dnsconfig.go), nil for none.
	Project string
	DNS     *containerpb.DNSConfig
	// Autopilot is whether the cluster is Autopilot's.
	Autopilot bool
}

// DNSClusters are the clusters, by name.
func (s *Server) DNSClusters() []DNSCluster {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]DNSCluster, 0, len(s.clusters))
	for name, e := range s.clusters {
		var dc *containerpb.DNSConfig
		if d := e.cluster.GetNetworkConfig().GetDnsConfig(); d != nil {
			dc = proto.Clone(d).(*containerpb.DNSConfig)
		}
		out = append(out, DNSCluster{Name: name, Kind: e.kind, Network: e.cluster.GetNetworkConfig().GetNetwork(),
			Running: e.cluster.GetStatus() == containerpb.Cluster_RUNNING,
			Project: e.project, DNS: dc, Autopilot: e.cluster.GetAutopilot().GetEnabled()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
