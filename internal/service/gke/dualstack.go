package gke

import (
	"encoding/binary"
	"hash/fnv"
	"net/netip"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Dual-stack clusters (#2365, round 3). A cluster whose
// ipAllocationPolicy.stackType is IPV4_IPV6 is made on a dual-stack
// subnet, and reports the subnet's IPv6 range as subnetIpv6CidrBlock
// (kubernetes-engine/docs/how-to/dual-stack-network, re-read 2026-12-02:
// "the subnet ... must be dual-stack"; a VPC-native cluster only). GKE's
// automatic rule gke-CLUSTER-HASH-ipv6-all then allows the cluster's
// IPv6 traffic from that range (firewalls.go). Its kind cluster is
// dual-stack (#2426, kindPodRange), so its Services can ask for IPv6 and
// its pods take IPv6 addresses inside their nodes, but the nodes' segment
// of the network carries IPv4 only (docs/gaps.md), so the rule is made
// and listed but has no IPv6 traffic of the cluster's to decide.

// checkDualStack checks and completes a dual-stack cluster's
// ipAllocationPolicy against its subnet: it must be VPC-native and its
// subnet dual-stack (INVALID_ARGUMENT, wording UNVERIFIED, re-read 2026-12-02).
func (s *Server) checkDualStack(c *containerpb.Cluster, project, location string) error {
	ip := c.GetIpAllocationPolicy()
	switch ip.GetStackType() {
	case containerpb.StackType_STACK_TYPE_UNSPECIFIED, containerpb.StackType_IPV4:
		return nil
	case containerpb.StackType_IPV4_IPV6:
	default:
		return status.Errorf(codes.InvalidArgument, "Unsupported stack type %s.", ip.GetStackType())
	}
	if ip.GetUseRoutes() {
		return status.Error(codes.InvalidArgument, "Dual-stack clusters must be VPC-native (ip_allocation_policy.use_ip_aliases).")
	}
	ip.UseIpAliases = true
	if s.opts.Networks == nil {
		return nil
	}
	l, ok := s.opts.Networks().(SubnetLister)
	if !ok {
		return nil
	}
	sub := c.GetNetworkConfig().GetSubnetwork()
	if sub == "" {
		sub = c.GetSubnetwork()
	}
	if sub == "" {
		sub = "default"
	}
	sub = relName(sub)
	if !strings.HasPrefix(sub, "projects/") {
		sub = "projects/" + project + "/regions/" + regionOf(location) + "/subnetworks/" + lastPathSeg(sub)
	}
	for _, sn := range l.UsableSubnetworks(strings.Split(sub, "/")[1]) {
		if relName(sn.Subnetwork) != sub {
			continue
		}
		if sn.StackType != "IPV4_IPV6" || sn.IPv6CIDRRange == "" {
			return status.Errorf(codes.InvalidArgument,
				"Subnetwork %q is not dual-stack: a cluster of stack type IPV4_IPV6 needs a subnetwork of stack type IPV4_IPV6.", lastPathSeg(sub))
		}
		ip.SubnetIpv6CidrBlock = sn.IPv6CIDRRange
		return nil
	}
	return nil
}

// DualStackPodIPv6Range is the IPv6 pod range of a dual-stack cluster's
// kind cluster when its subnet's IPv6 range is not known (no Compute
// Engine to ask): kind's own dual-stack default, a ULA /56 of which each
// node takes a /64.
const DualStackPodIPv6Range = "fd00:10:244::/56"

// podIPv6Range is a dual-stack cluster's IPv6 pod range (#2481): on
// Google a node's pods take a /112 of the node's /96 of the subnet's /64
// (kubernetes-engine/docs/concepts/alias-ips, "the node's IPv6 address
// and all Pod IPv6 addresses originate from the node's designated /96",
// read 2026-12-03). Here the cluster's pods take a /96 of the subnet's
// /64, each node a /112 of it (cluster.nodeMaskIPv6), chosen by the
// cluster's name from the top 65536 /96s, which Compute Engine, handing
// out the subnet's /96s from the bottom up (ipv6.go freeV6Locked), does
// not reach first. The pods' IPv6 addresses are therefore the subnet's,
// though not of their own node's /96 (docs/gaps.md).
func podIPv6Range(c *containerpb.Cluster) string {
	p, err := netip.ParsePrefix(c.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock())
	if err != nil || !p.Addr().Is6() || p.Bits() > 64 {
		return DualStackPodIPv6Range
	}
	h := fnv.New32a()
	h.Write([]byte(c.GetSelfLink() + "|" + c.GetName() + "|" + c.GetLocation()))
	b := p.Masked().Addr().As16()
	binary.BigEndian.PutUint32(b[8:12], 0xffff0000|h.Sum32()&0xffff)
	return netip.PrefixFrom(netip.AddrFrom16(b), 96).String()
}

// kindPodRange is the pod range c's kind cluster is made with: its IPv4
// one, and for a dual-stack cluster podIPv6Range after it, which makes
// the kind cluster dual-stack (ipFamily dual), so its Services can ask
// for IPv6 (ipFamilyPolicy, ipFamilies) and its pods and nodes carry IPv6
// (#2426), the pods' of the subnet's range (#2481).
func kindPodRange(c *containerpb.Cluster, podRange string) string {
	if podRange == "" || c.GetIpAllocationPolicy().GetStackType() != containerpb.StackType_IPV4_IPV6 {
		return podRange
	}
	return podRange + "," + podIPv6Range(c)
}
