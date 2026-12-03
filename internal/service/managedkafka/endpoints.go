package managedkafka

import (
	"sort"
	"strings"
)

// A cluster's endpoints in its connected subnets (#2358 round 5), as
// networking-kafka describes them (read 2026-12-02): "Within each
// consumer network, the service creates a Private Service Connect
// endpoint for the bootstrap address and one endpoint for each broker",
// "Broker and bootstrap IP addresses are allocated in each subnet", and
// "DNS entries for these IP addresses are created in the corresponding
// VPC networks", the names the same in every subnet. The CLI allocates
// the addresses (Compute Engine's subnets) and keeps the records (Cloud
// DNS); this package says which names each cluster has where.

// ClusterEndpoints is what a cluster has in its connected subnets.
type ClusterEndpoints struct {
	// Name is the cluster's resource name, Project its project.
	Name, Project string
	// Subnets are gcp_config.access_config.network_configs' subnets
	// (projects/P/regions/R/subnetworks/S).
	Subnets []string
	// Hosts are the names the cluster's endpoints have: the bootstrap
	// address's, then each broker's (broker-N.DOMAIN).
	Hosts []string
	// Public is whether the cluster is public; Discovery its discovery DNS
	// records, for a public cluster.
	Public    bool
	Discovery []string
	// Serving is whether the brokers serve.
	Serving bool
}

// Endpoints answers every cluster's ClusterEndpoints, by name.
func (s *Server) Endpoints() []ClusterEndpoints {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ClusterEndpoints, 0, len(s.clusters))
	for name, r := range s.clusters {
		e := ClusterEndpoints{Name: name, Serving: r.BootstrapAddrs != nil, Public: r.Spec.Public}
		if m := clusterRE.FindStringSubmatch(name); m != nil {
			e.Project = m[1]
		}
		for _, nc := range r.C.GetGcpConfig().GetAccessConfig().GetNetworkConfigs() {
			if sn := strings.TrimSpace(nc.GetSubnet()); sn != "" {
				e.Subnets = append(e.Subnets, sn)
			}
		}
		e.Hosts = append(e.Hosts, BootstrapHost(name))
		for n := 0; n < r.Spec.Count(); n++ {
			e.Hosts = append(e.Hosts, r.Spec.BrokerHost(n))
		}
		if r.Spec.Public {
			e.Discovery = DiscoveryRecords(r.Spec)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
