package gke

import (
	"net"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GKE's automatically created firewall rules and private clusters' control
// plane ranges (#2365). When a cluster is made GKE adds ingress rules to
// its network, gke-CLUSTER-HASH-vms, -all, -inkubelet, -exkubelet and, for
// a private cluster whose control plane is reached over VPC Network
// Peering, -master (kubernetes-engine/docs/concepts/firewall-rules, read
// 2026-12-02); Compute Engine makes them (internal/service/compute/
// gkefirewalls.go) as real rules of the network, which its nodes and pods
// are under (gkenodes.go). They are removed with the cluster.

// ClusterFirewalls is a Networks that makes and removes a cluster's
// automatic firewall rules; internal/service/compute's Server, through
// cmd/cloudburrow's adapter, is one.
type ClusterFirewalls interface {
	// SetClusterFirewalls makes the rules gke-CLUSTER-HASH-* of a cluster.
	SetClusterFirewalls(f FirewallSpec) error
	// DeleteClusterFirewalls removes them.
	DeleteClusterFirewalls(network, prefix string) error
}

// FirewallSpec is a cluster as its automatic rules name it.
type FirewallSpec struct {
	// Network and Subnetwork are relative names.
	Network, Subnetwork string
	// Prefix is gke-CLUSTER-HASH, NodeTag the nodes' tag.
	Prefix, NodeTag string
	// PodRange is the pods' range; MasterRange the control plane's /28,
	// for a private cluster reached over VPC Network Peering ("" for
	// none); IPv6Range a dual-stack cluster's subnetIpv6CidrBlock.
	PodRange, MasterRange, IPv6Range string
	// ExtraPodRanges are the cluster's other pod ranges: its additional
	// ranges and its node pools' own (#2665).
	ExtraPodRanges []string
}

// firewallSpec is c's FirewallSpec.
func firewallSpec(c *containerpb.Cluster) FirewallSpec {
	return FirewallSpec{Network: relName(c.GetNetworkConfig().GetNetwork()), Subnetwork: relName(c.GetNetworkConfig().GetSubnetwork()),
		Prefix: firewallPrefix(c), NodeTag: nodeTag(c), PodRange: c.GetClusterIpv4Cidr(),
		MasterRange: c.GetPrivateClusterConfig().GetMasterIpv4CidrBlock(), IPv6Range: c.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock()}
}

// firewallPrefix is the automatic rules' names' prefix, gke-CLUSTER-HASH.
func firewallPrefix(c *containerpb.Cluster) string {
	return strings.TrimSuffix(nodeTag(c), "-node")
}

// clusterFirewalls is the Networks that makes the automatic rules, nil
// without one.
func (s *Server) clusterFirewalls() ClusterFirewalls {
	if s.opts.Networks == nil {
		return nil
	}
	fw, _ := s.opts.Networks().(ClusterFirewalls)
	return fw
}

// checkPrivateCluster checks a new cluster's privateClusterConfig: a
// control plane range (master_ipv4_cidr_block, "The IP range in CIDR
// notation to use for the hosted master network ... must not overlap with
// any other ranges in use within the cluster's network", the API's
// reference) is an IPv4 /28, for private nodes only, and overlaps neither
// a subnet range of the cluster's network nor another cluster's control
// plane or pod range. The messages are UNVERIFIED (re-read 2026-12-02); Google's
// own are not documented.
func (s *Server) checkPrivateCluster(c *containerpb.Cluster, project string) error {
	// networkConfig.default_enable_private_nodes is the newer field for
	// privateClusterConfig's deprecated enable_private_nodes: either one
	// makes the nodes private, and the cluster reports both (UNVERIFIED,
	// re-read 2026-12-02: the reference marks the old field deprecated in favour
	// of the new and says not whether Google mirrors them).
	if c.GetNetworkConfig().GetDefaultEnablePrivateNodes() || c.GetPrivateClusterConfig().GetEnablePrivateNodes() {
		if c.PrivateClusterConfig == nil {
			c.PrivateClusterConfig = &containerpb.PrivateClusterConfig{}
		}
		c.PrivateClusterConfig.EnablePrivateNodes = true
		if c.NetworkConfig == nil {
			c.NetworkConfig = &containerpb.NetworkConfig{}
		}
		on := true
		c.NetworkConfig.DefaultEnablePrivateNodes = &on
	}
	pc := c.GetPrivateClusterConfig()
	cidr := pc.GetMasterIpv4CidrBlock()
	if pc.GetEnablePrivateEndpoint() && !pc.GetEnablePrivateNodes() {
		return status.Error(codes.InvalidArgument, "Private endpoint can only be enabled for clusters with private nodes (enable_private_nodes).")
	}
	if cidr == "" {
		return nil
	}
	if !pc.GetEnablePrivateNodes() {
		return status.Error(codes.InvalidArgument, "master_ipv4_cidr_block can only be set for clusters with private nodes (enable_private_nodes).")
	}
	ip, n, err := net.ParseCIDR(cidr)
	if err != nil || ip.To4() == nil {
		return status.Errorf(codes.InvalidArgument, "Invalid master_ipv4_cidr_block %q: it must be an IPv4 range in CIDR notation.", cidr)
	}
	if ones, _ := n.Mask.Size(); ones != 28 || !ip.Equal(n.IP) {
		return status.Errorf(codes.InvalidArgument, "Invalid master_ipv4_cidr_block %q: it must be a /28 network address.", cidr)
	}
	network := relName(c.GetNetworkConfig().GetNetwork())
	if network == "" {
		nw := c.GetNetwork()
		if nw == "" {
			nw = "default"
		}
		network = relName(nw)
		if !strings.Contains(network, "/") {
			network = "projects/" + project + "/global/networks/" + network
		}
	}
	overlaps := func(r string) bool {
		_, m, err := net.ParseCIDR(r)
		return err == nil && (m.Contains(n.IP) || n.Contains(m.IP))
	}
	if s.opts.Networks != nil {
		if l, ok := s.opts.Networks().(SubnetLister); ok {
			for _, sn := range l.UsableSubnetworks(strings.Split(network, "/")[1]) {
				if relName(sn.Network) != network {
					continue
				}
				ranges := []string{sn.IPCIDRRange}
				for _, r := range sn.Secondary {
					ranges = append(ranges, r[1])
				}
				for _, r := range ranges {
					if overlaps(r) {
						return status.Errorf(codes.InvalidArgument,
							"The master_ipv4_cidr_block %s overlaps the range %s of subnetwork %q in the cluster's network.", cidr, r, sn.Subnetwork)
					}
				}
			}
		}
	}
	for _, e := range s.clusters {
		o := e.cluster
		if relName(o.GetNetworkConfig().GetNetwork()) != network {
			continue
		}
		for _, r := range []string{o.GetPrivateClusterConfig().GetMasterIpv4CidrBlock(), o.GetClusterIpv4Cidr()} {
			if r != "" && overlaps(r) {
				return status.Errorf(codes.InvalidArgument,
					"The master_ipv4_cidr_block %s overlaps the range %s of cluster %q in the cluster's network.", cidr, r, o.GetName())
			}
		}
	}
	return nil
}

// privateEndpoint is the control plane's internal address in its /28,
// the range's second host address (UNVERIFIED, re-read 2026-12-02: Google takes
// one address of the range and documents not which).
func privateEndpoint(cidr string) string {
	_, n, err := net.ParseCIDR(cidr)
	if err != nil || n.IP.To4() == nil {
		return ""
	}
	ip := n.IP.To4()
	return net.IPv4(ip[0], ip[1], ip[2], ip[3]+2).String()
}

// setPrivateEndpoints fills a private cluster's endpoints: the deprecated
// privateClusterConfig's and their successor,
// controlPlaneEndpointsConfig.ipEndpointsConfig (enabled, the public
// endpoint on unless the private endpoint is, and the private endpoint),
// which clients such as Terraform's provider read instead.
func setPrivateEndpoints(c *containerpb.Cluster, masterRange string) {
	pc := c.PrivateClusterConfig
	if masterRange != "" {
		pc.PrivateEndpoint = privateEndpoint(masterRange)
	}
	if c.ControlPlaneEndpointsConfig == nil {
		c.ControlPlaneEndpointsConfig = &containerpb.ControlPlaneEndpointsConfig{}
	}
	ip := c.ControlPlaneEndpointsConfig.IpEndpointsConfig
	if ip == nil {
		ip = &containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig{}
		c.ControlPlaneEndpointsConfig.IpEndpointsConfig = ip
	}
	on, public := true, !pc.GetEnablePrivateEndpoint()
	ip.Enabled, ip.EnablePublicEndpoint = &on, &public
	ip.PrivateEndpoint = pc.PrivateEndpoint
}

// lastPathSeg is a reference's last path segment, its bare name.
func lastPathSeg(ref string) string {
	return ref[strings.LastIndex(ref, "/")+1:]
}
