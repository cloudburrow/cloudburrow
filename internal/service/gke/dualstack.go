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
	sub := dualStackSubnet(c, project, location)
	for _, sn := range l.UsableSubnetworks(strings.Split(sub, "/")[1]) {
		if relName(sn.Subnetwork) != sub {
			continue
		}
		if sn.StackType != "IPV4_IPV6" || sn.IPv6CIDRRange == "" {
			return status.Errorf(codes.InvalidArgument,
				"Subnetwork %q is not dual-stack: a cluster of stack type IPV4_IPV6 needs a subnetwork of stack type IPV4_IPV6.", lastPathSeg(sub))
		}
		ip.SubnetIpv6CidrBlock = sn.IPv6CIDRRange
		ip.ServicesIpv6CidrBlock = servicesIPv6Range(c, project, location)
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
// cluster's name from the top 65536 /96s of the /64's first half (/65),
// which Compute Engine, handing out VMs' /96s from the bottom of that half
// up (ipv6.go freeV6Locked), does not reach first. The first half because
// the pods' addresses are of their node's /96, a VM's, and on an external
// range "IP addresses for VMs must be from the first half (/65)"
// (vpc/docs/reserve-static-external-ip-address, re-read 2026-12-05;
// #2557). The pods' IPv6 addresses are therefore the subnet's, though not
// of their own node's /96 (docs/gaps.md).
func podIPv6Range(c *containerpb.Cluster) string {
	p, err := netip.ParsePrefix(c.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock())
	if err != nil || !p.Addr().Is6() || p.Bits() > 64 {
		return DualStackPodIPv6Range
	}
	h := fnv.New32a()
	h.Write([]byte(c.GetSelfLink() + "|" + c.GetName() + "|" + c.GetLocation()))
	b := p.Masked().Addr().As16()
	binary.BigEndian.PutUint32(b[8:12], 0x7fff0000|h.Sum32()&0xffff)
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

// dualStackSubnet is the relative name of c's subnetwork.
func dualStackSubnet(c *containerpb.Cluster, project, location string) string {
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
	return sub
}

// googleServicesIPv6 is the range GKE takes each dual-stack cluster's
// Services' IPv6 /112 from (kubernetes-engine/docs/concepts/alias-ips,
// read 2026-12-03: "GKE allocates each cluster a /112 IPv6 address range
// for Services from the 2600:2D00:0:4::0:0/64 IPv6 address range", a
// Google private range).
const googleServicesIPv6 = "2600:2d00:0:4::/64"

// servicesIPv6Range is a dual-stack cluster's Services' IPv6 /112 (#2483):
// one of googleServicesIPv6's, chosen by the cluster's name, project and
// location (which of them Google picks is not documented).
func servicesIPv6Range(c *containerpb.Cluster, project, location string) string {
	h := fnv.New64a()
	h.Write([]byte(project + "|" + location + "|" + c.GetName()))
	b := netip.MustParsePrefix(googleServicesIPv6).Addr().As16()
	v := h.Sum64() & 0xffffffffffff
	binary.BigEndian.PutUint16(b[8:10], uint16(v>>32))
	binary.BigEndian.PutUint32(b[10:14], uint32(v))
	return netip.PrefixFrom(netip.AddrFrom16(b), 112).String()
}

// PodIPv6Ranges is a Networks that reserves a dual-stack cluster's pod
// IPv6 /96 of its subnet (#2483), so no later /96 of the subnet overlaps
// it; internal/service/compute's Server, through cmd/cloudburrow's
// adapter, is one.
type PodIPv6Ranges interface {
	// ReservePodIPv6Range takes a free /96 of subnetwork (a relative
	// name) for cluster, the same one again for the same cluster.
	ReservePodIPv6Range(cluster, subnetwork string) (string, error)
	// ReleasePodIPv6Range frees it, and its nodes' /96s.
	ReleasePodIPv6Range(cluster string)
	// ReserveNodeIPv6Range takes a free /96 of the cluster's subnetwork
	// for its node (#2485), the same one again for the same node.
	ReserveNodeIPv6Range(cluster, node string) (string, error)
	// ReleaseNodeIPv6Range frees a removed node's.
	ReleaseNodeIPv6Range(node string)
}

// ReserveNodeIPv6Range is node's own /96 of its cluster's subnet, which
// its pods take their /112 of (#2485): Compute Engine's reservation for
// a dual-stack cluster of kind, "" for another cluster or without
// Compute Engine.
func (s *Server) ReserveNodeIPv6Range(kind, node string) (string, error) {
	r := s.podIPv6Ranges()
	if r == nil {
		return "", nil
	}
	s.mu.Lock()
	name := ""
	for n, e := range s.clusters {
		ip := e.cluster.GetIpAllocationPolicy()
		if e.kind == kind && ip.GetStackType() == containerpb.StackType_IPV4_IPV6 && ip.GetSubnetIpv6CidrBlock() != "" {
			name = n
		}
	}
	s.mu.Unlock()
	if name == "" {
		return "", nil
	}
	return r.ReserveNodeIPv6Range(name, node)
}

// ReleaseNodeIPv6Range frees a removed node's /96.
func (s *Server) ReleaseNodeIPv6Range(_, node string) {
	if r := s.podIPv6Ranges(); r != nil {
		r.ReleaseNodeIPv6Range(node)
	}
}

// ServiceRanger is a Backend whose next Create of a dual-stack kind makes
// its Services' IPv6 range the cluster's (#2483).
type ServiceRanger interface {
	SetServiceIPv6Range(kind, cidr string)
}

// podIPv6Ranges is the Networks' PodIPv6Ranges, nil without one.
func (s *Server) podIPv6Ranges() PodIPv6Ranges {
	if s.opts.Networks == nil {
		return nil
	}
	r, _ := s.opts.Networks().(PodIPv6Ranges)
	return r
}

// dualStackKindRanges sets what a dual-stack cluster's kind cluster is
// made with (#2483): its pods' IPv6 /96, which Compute Engine reserves
// in the subnet when it can (podIPv6Range's otherwise), and its
// Services' IPv6 range. It returns kind's pod range.
func (s *Server) dualStackKindRanges(c *containerpb.Cluster, name, kind, podRange, project, location string) (string, error) {
	if podRange == "" || c.GetIpAllocationPolicy().GetStackType() != containerpb.StackType_IPV4_IPV6 {
		return podRange, nil
	}
	if sr, ok := s.backend.(ServiceRanger); ok && c.GetIpAllocationPolicy().GetServicesIpv6CidrBlock() != "" {
		sr.SetServiceIPv6Range(kind, c.GetIpAllocationPolicy().GetServicesIpv6CidrBlock())
	}
	r := s.podIPv6Ranges()
	if r == nil || c.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock() == "" {
		return kindPodRange(c, podRange), nil
	}
	p6, err := r.ReservePodIPv6Range(name, dualStackSubnet(c, project, location))
	if err != nil {
		return "", err
	}
	return podRange + "," + p6, nil
}
