package gke

import (
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// The pod range as a secondary range of the cluster's subnet (#2444). A
// VPC-native cluster's pods take their addresses from "two secondary IP
// address ranges in cluster's subnet: one for Pods and another for
// Services", and with no range of the user's "GKE automatically selects
// an available secondary IP address range from your VPC network"
// (kubernetes-engine/docs/concepts/alias-ips, read 2026-12-05). Here the
// cluster's cluster_ipv4_cidr (podrange.go) is added to its subnet as
// such a range when the cluster is made, reported as the cluster's
// ipAllocationPolicy.clusterSecondaryRangeName, and removed when the
// cluster is deleted, so subnetworks.get lists it and Cloud Router
// advertises it as a subnet range.
//
// Its name, gke-CLUSTER-pods-HASH with eight hexadecimal characters, is
// UNVERIFIED (re-read 2026-12-05): Google documents no pod range name; the
// Services' GKE-managed ranges match ^gke-.*-services-[abcdef0-9]{8}
// (the same page), and the pods' are named alike. HASH here is the
// first eight characters of the cluster's ID, as the node tag's (nodeTag).
//
// The Services' range is not a secondary range: "GKE doesn't create a
// separate secondary IP address range for Services when the GKE-managed
// range is used" (the same page).

// SubnetRanges is a Networks that adds and removes a cluster's pod range
// on its subnet; internal/service/compute's Server, through
// cmd/cloudburrow's adapter, is one.
type SubnetRanges interface {
	// AddPodRange adds the secondary range name (cidr) to the subnetwork
	// subnet (a relative name), unless the subnet has it already.
	AddPodRange(subnet, name, cidr string) error
	// RemovePodRange removes it.
	RemovePodRange(subnet, name string) error
}

// subnetRanges is the Networks that keeps pod ranges, nil without one.
func (s *Server) subnetRanges() SubnetRanges {
	if s.opts.Networks == nil {
		return nil
	}
	r, _ := s.opts.Networks().(SubnetRanges)
	return r
}

// podRangeName is the name of c's GKE-managed pod range.
func podRangeName(c *containerpb.Cluster) string {
	id := c.GetId()
	if len(id) > 8 {
		id = id[:8]
	}
	name := c.GetName()
	if len(name) > 40 {
		name = name[:40]
	}
	return strings.TrimRight("gke-"+name, "-") + "-pods-" + id
}

// managePodRange reports whether GKE makes c's pod range itself, and if
// so records it in c's ipAllocationPolicy: a cluster that is not
// routes-based and names no secondary range of its own, whose pods have
// a range of the network (not the legacy range).
func managePodRange(c *containerpb.Cluster) bool {
	ip := c.GetIpAllocationPolicy()
	if ip.GetUseRoutes() || ip.GetClusterSecondaryRangeName() != "" {
		return false
	}
	r := c.GetClusterIpv4Cidr()
	if r == "" || r == legacyPodRange {
		return false
	}
	if c.IpAllocationPolicy == nil {
		c.IpAllocationPolicy = &containerpb.IPAllocationPolicy{}
	}
	ip = c.IpAllocationPolicy
	ip.UseIpAliases = true
	ip.ClusterSecondaryRangeName = podRangeName(c)
	ip.ClusterIpv4Cidr, ip.ClusterIpv4CidrBlock = r, r
	return true
}

// managedPodRange is c's GKE-managed pod range's name, "" if it has none.
func managedPodRange(c *containerpb.Cluster) string {
	if n := c.GetIpAllocationPolicy().GetClusterSecondaryRangeName(); n != "" && n == podRangeName(c) {
		return n
	}
	return ""
}
