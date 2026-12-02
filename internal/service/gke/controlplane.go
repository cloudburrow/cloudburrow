package gke

import (
	"net"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// The control plane on the cluster's VPC network (#2365, round 3). A
// private cluster's control plane answers on its private endpoint from
// inside the network (kubernetes-engine/docs/concepts/network-isolation
// and .../how-to/authorized-networks, re-read 2026-12-02):
//   - a cluster with a control plane /28 (master_ipv4_cidr_block) reaches
//     it over VPC Network Peering: the network gets a peering of GKE's
//     (privateClusterConfig.peeringName), the /28's routes come with it,
//     and privateEndpoint is an address of the /28;
//   - a private cluster without one is Private Service Connect based: its
//     privateEndpoint is an address of the node subnet (or of
//     privateEndpointSubnetwork), and no peering is made.
//
// Who reaches the private endpoint: any address of the cluster's network
// in the cluster's region, every region with global access
// (masterGlobalAccessConfig, ipEndpointsConfig.globalAccess); with
// authorized networks enforced on the private endpoint
// (privateEndpointEnforcementEnabled), only the cluster's own ranges (the
// node subnet's primary range and the pod range: "GKE cluster IP address
// ranges" are always allowed) and the authorized blocks. The public
// endpoint, with authorized networks enabled, answers only the blocks
// listed: this machine's own connections come from 127.0.0.1, the
// endpoint's address, so a block holding it lets them in (Google gives
// no local equivalent; UNVERIFIED, re-read 2026-12-02); with the private endpoint
// on (enablePrivateEndpoint) it answers nothing from this machine, and
// the cluster's endpoint is the private one, as Google reports it.
// CloudBurrow's own calls reach the API server on a port of their own,
// as GKE's own management is not subject to authorized networks.

// maxAuthorizedBlocks is "up to 100 authorized IP address ranges"
// (authorized-networks, re-read 2026-12-02).
const maxAuthorizedBlocks = 100

// ControlPlaneAddresses is a Networks that keeps a Private Service
// Connect based cluster's private endpoint address in its subnet;
// internal/service/compute's Server, through cmd/cloudburrow's adapter,
// is one.
type ControlPlaneAddresses interface {
	// ReserveControlPlaneAddress takes a free address of subnetwork (a
	// relative name) for cluster, the same one again for the same
	// cluster.
	ReserveControlPlaneAddress(cluster, subnetwork string) (string, error)
	// ReleaseControlPlaneAddress frees it.
	ReleaseControlPlaneAddress(cluster string)
}

// CertSANner is a Backend whose next Create of kind makes the API
// server's certificate for more addresses: the private endpoint, which
// clients reach it at too.
type CertSANner interface {
	SetCertSANs(kind string, sans []string)
}

// authorizedNetworks is the cluster's authorized networks config, from
// either of its two places (the deprecated masterAuthorizedNetworksConfig
// and ipEndpointsConfig.authorizedNetworksConfig).
func authorizedNetworks(c *containerpb.Cluster) *containerpb.MasterAuthorizedNetworksConfig {
	if a := c.GetControlPlaneEndpointsConfig().GetIpEndpointsConfig().GetAuthorizedNetworksConfig(); a != nil {
		return a
	}
	return c.GetMasterAuthorizedNetworksConfig()
}

// checkAuthorizedNetworks checks a config's blocks: IPv4 CIDR ranges, at
// most maxAuthorizedBlocks (INVALID_ARGUMENT; the wording is
// UNVERIFIED, re-read 2026-12-02).
func checkAuthorizedNetworks(a *containerpb.MasterAuthorizedNetworksConfig) error {
	if a == nil {
		return nil
	}
	if n := len(a.GetCidrBlocks()); n > maxAuthorizedBlocks {
		return status.Errorf(codes.InvalidArgument, "At most %d authorized networks may be given; got %d.", maxAuthorizedBlocks, n)
	}
	for _, b := range a.GetCidrBlocks() {
		ip, n, err := net.ParseCIDR(b.GetCidrBlock())
		if err != nil || ip.To4() == nil || !ip.Equal(n.IP) {
			return status.Errorf(codes.InvalidArgument, "Invalid master authorized networks: %q is not an IPv4 network address in CIDR notation.", b.GetCidrBlock())
		}
	}
	return nil
}

// setAuthorizedNetworks puts a in both of the cluster's places.
func setAuthorizedNetworks(c *containerpb.Cluster, a *containerpb.MasterAuthorizedNetworksConfig) {
	if a == nil {
		return
	}
	c.MasterAuthorizedNetworksConfig = proto.Clone(a).(*containerpb.MasterAuthorizedNetworksConfig)
	ip := ipEndpoints(c)
	ip.AuthorizedNetworksConfig = proto.Clone(a).(*containerpb.MasterAuthorizedNetworksConfig)
}

// ipEndpoints is the cluster's ipEndpointsConfig, made when absent.
func ipEndpoints(c *containerpb.Cluster) *containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig {
	if c.ControlPlaneEndpointsConfig == nil {
		c.ControlPlaneEndpointsConfig = &containerpb.ControlPlaneEndpointsConfig{}
	}
	if c.ControlPlaneEndpointsConfig.IpEndpointsConfig == nil {
		c.ControlPlaneEndpointsConfig.IpEndpointsConfig = &containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig{}
	}
	return c.ControlPlaneEndpointsConfig.IpEndpointsConfig
}

// globalAccess is whether the private endpoint is reached from every
// region of the network.
func globalAccess(c *containerpb.Cluster) bool {
	if ip := c.GetControlPlaneEndpointsConfig().GetIpEndpointsConfig(); ip != nil && ip.GlobalAccess != nil {
		return *ip.GlobalAccess
	}
	return c.GetPrivateClusterConfig().GetMasterGlobalAccessConfig().GetEnabled()
}

// setGlobalAccess puts on in both of the cluster's places.
func setGlobalAccess(c *containerpb.Cluster, on bool) {
	if c.PrivateClusterConfig == nil {
		c.PrivateClusterConfig = &containerpb.PrivateClusterConfig{}
	}
	c.PrivateClusterConfig.MasterGlobalAccessConfig = &containerpb.PrivateClusterMasterGlobalAccessConfig{Enabled: on}
	ipEndpoints(c).GlobalAccess = proto.Bool(on)
}

// prepareControlPlane checks and completes a new cluster's control plane
// access: its authorized networks, global access and, for a private
// cluster, its peering's name or (Private Service Connect) its endpoint's
// subnet. s.mu is held.
func (s *Server) prepareControlPlane(c *containerpb.Cluster, project, location string) error {
	a := authorizedNetworks(c)
	if err := checkAuthorizedNetworks(a); err != nil {
		return err
	}
	setAuthorizedNetworks(c, a)
	if globalAccess(c) {
		if !c.GetPrivateClusterConfig().GetEnablePrivateNodes() {
			return status.Error(codes.InvalidArgument, "Control plane global access can only be enabled for private clusters.")
		}
		setGlobalAccess(c, true)
	}
	pc := c.GetPrivateClusterConfig()
	if !pc.GetEnablePrivateNodes() {
		return nil
	}
	if pc.GetMasterIpv4CidrBlock() != "" {
		// VPC Network Peering: GKE's peering of the network, named
		// gke-nHASH-HASH-peer (the form GKE's peerings are seen with;
		// Google documents only that peeringName is "the peering name in
		// the customer VPC used by this cluster", UNVERIFIED, re-read 2026-12-02).
		pc.PeeringName = "gke-n" + shortHash(c.GetId()) + shortHash("peer" + c.GetId())[:4] + "-" + shortHash(c.GetName())[:4] + "-peer"
		return nil
	}
	// Private Service Connect: the endpoint's subnet.
	sub := pc.GetPrivateEndpointSubnetwork()
	if sub == "" {
		sub = ipEndpoints(c).GetPrivateEndpointSubnetwork()
	}
	if sub != "" {
		sub = relName(sub)
		if !strings.HasPrefix(sub, "projects/") {
			sub = "projects/" + project + "/regions/" + regionOf(location) + "/subnetworks/" + lastPathSeg(sub)
		}
		if s.opts.Networks != nil {
			if nets := s.opts.Networks(); nets != nil {
				if _, ok := nets.Subnetwork(sub, project, regionOf(location)); !ok {
					return status.Errorf(codes.InvalidArgument, "Subnetwork %q does not exist in region %s.", sub, regionOf(location))
				}
			}
		}
		pc.PrivateEndpointSubnetwork = sub
		ipEndpoints(c).PrivateEndpointSubnetwork = sub
	}
	return nil
}

// pscSubnet is a Private Service Connect based cluster's endpoint subnet:
// privateEndpointSubnetwork, else the node subnet; "" for a cluster that
// is not one.
func pscSubnet(c *containerpb.Cluster) string {
	pc := c.GetPrivateClusterConfig()
	if !pc.GetEnablePrivateNodes() || pc.GetMasterIpv4CidrBlock() != "" {
		return ""
	}
	if sub := pc.GetPrivateEndpointSubnetwork(); sub != "" {
		return sub
	}
	return relName(c.GetNetworkConfig().GetSubnetwork())
}

// controlPlaneAddresses is the Networks that keeps endpoint addresses,
// nil without one.
func (s *Server) controlPlaneAddresses() ControlPlaneAddresses {
	if s.opts.Networks == nil {
		return nil
	}
	a, _ := s.opts.Networks().(ControlPlaneAddresses)
	return a
}

// applyEndpointView sets what the cluster reports of its endpoints once it
// runs: with the private endpoint on, the endpoint is the private one and
// there is no public one.
func applyEndpointView(c *containerpb.Cluster, public string) {
	pc := c.GetPrivateClusterConfig()
	if pc == nil || !pc.GetEnablePrivateNodes() {
		c.Endpoint = public
		return
	}
	ip := ipEndpoints(c)
	if pc.GetEnablePrivateEndpoint() && pc.GetPrivateEndpoint() != "" {
		c.Endpoint = pc.GetPrivateEndpoint()
		pc.PublicEndpoint, ip.PublicEndpoint = "", ""
		ip.EnablePublicEndpoint = proto.Bool(false)
		return
	}
	c.Endpoint = public
	pc.PublicEndpoint, ip.PublicEndpoint = public, public
	ip.EnablePublicEndpoint = proto.Bool(true)
}

// ControlPlane is a running cluster's control plane as the network sees
// it: where it answers and whom.
type ControlPlane struct {
	// PrivateEndpoint is its address on the network; "" for a cluster
	// that is not private (no private endpoint).
	PrivateEndpoint string
	// Range is the /28 of a cluster reached over VPC Network Peering, ""
	// for a Private Service Connect one; Peering the peering's name;
	// Subnetwork the endpoint's subnet (Private Service Connect).
	Range, Peering, Subnetwork string
	// GlobalAccess is masterGlobalAccessConfig; Region the cluster's.
	GlobalAccess bool
	Region       string
	// Enforce is authorized networks enforced on the private endpoint;
	// Authorized the blocks (when enabled); ClusterRanges the node
	// subnet's primary range and the pod range, always allowed.
	Enforce                   bool
	Authorized, ClusterRanges []string
	// PublicHost is whether this machine's own connections reach the
	// public endpoint: it is on, and authorized networks are off or
	// list a block holding 127.0.0.1.
	PublicHost bool
}

// controlPlaneOf is c's ControlPlane.
func controlPlaneOf(c *containerpb.Cluster, nodeRange string) ControlPlane {
	pc := c.GetPrivateClusterConfig()
	cp := ControlPlane{GlobalAccess: globalAccess(c), Region: regionOf(c.GetLocation()), PublicHost: true}
	if pc.GetEnablePrivateNodes() {
		cp.PrivateEndpoint = pc.GetPrivateEndpoint()
		cp.Range, cp.Peering = pc.GetMasterIpv4CidrBlock(), pc.GetPeeringName()
		if cp.Range == "" {
			cp.Subnetwork = pscSubnet(c)
		}
		if pc.GetEnablePrivateEndpoint() {
			cp.PublicHost = false
		}
	}
	a := authorizedNetworks(c)
	if a.GetEnabled() {
		holds := false
		for _, b := range a.GetCidrBlocks() {
			cp.Authorized = append(cp.Authorized, b.GetCidrBlock())
			if _, n, err := net.ParseCIDR(b.GetCidrBlock()); err == nil && n.Contains(net.IPv4(127, 0, 0, 1)) {
				holds = true
			}
		}
		if !holds {
			cp.PublicHost = false
		}
		cp.Enforce = a.GetPrivateEndpointEnforcementEnabled()
	}
	for _, r := range []string{nodeRange, c.GetClusterIpv4Cidr()} {
		if r != "" {
			cp.ClusterRanges = append(cp.ClusterRanges, r)
		}
	}
	return cp
}

// updateControlPlaneLocked applies an update's control plane access
// fields to c: authorized networks (desired_master_authorized_networks_config
// or desired_control_plane_endpoints_config's), global access
// (desired_private_cluster_config's masterGlobalAccessConfig, or the
// endpoints config's globalAccess) and the private endpoint
// (desired_enable_private_endpoint, or enablePublicEndpoint). ok is
// whether u has any of them.
func updateControlPlaneLocked(c *containerpb.Cluster, u *containerpb.ClusterUpdate, public string) (ok bool, err error) {
	ip := u.GetDesiredControlPlaneEndpointsConfig().GetIpEndpointsConfig()
	a := u.GetDesiredMasterAuthorizedNetworksConfig()
	if ip.GetAuthorizedNetworksConfig() != nil {
		a = ip.GetAuthorizedNetworksConfig()
	}
	if a != nil {
		if err := checkAuthorizedNetworks(a); err != nil {
			return true, err
		}
		ok = true
	}
	private := c.GetPrivateClusterConfig().GetEnablePrivateNodes()
	var global *bool
	if g := u.GetDesiredPrivateClusterConfig().GetMasterGlobalAccessConfig(); g != nil {
		global = proto.Bool(g.GetEnabled())
	}
	if ip != nil && ip.GlobalAccess != nil {
		global = ip.GlobalAccess
	}
	if global != nil && !private {
		return true, status.Error(codes.InvalidArgument, "Control plane global access can only be enabled for private clusters.")
	}
	privEP := u.DesiredEnablePrivateEndpoint
	if ip != nil && ip.EnablePublicEndpoint != nil {
		privEP = proto.Bool(!ip.GetEnablePublicEndpoint())
	}
	if privEP != nil && *privEP && !private {
		return true, status.Error(codes.InvalidArgument, "Private endpoint can only be enabled for clusters with private nodes (enable_private_nodes).")
	}
	if a == nil && global == nil && privEP == nil {
		return false, nil
	}
	if a != nil {
		setAuthorizedNetworks(c, a)
	}
	if global != nil {
		setGlobalAccess(c, *global)
	}
	if privEP != nil {
		c.PrivateClusterConfig.EnablePrivateEndpoint = *privEP
		applyEndpointView(c, public)
	}
	return true, nil
}
