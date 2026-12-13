package gke

import (
	"context"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A cluster's DNS provider, networkConfig.dnsConfig (#2350, round 6), as
// Google documents Cloud DNS for GKE (re-read 2026-12-02:
// https://docs.cloud.google.com/kubernetes-engine/docs/how-to/cloud-dns,
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/about-cloud-dns):
//
//   - clusterDns CLOUD_DNS, KUBE_DNS or PLATFORM_DEFAULT; a scope only with
//     CLOUD_DNS, CLUSTER_SCOPE by default ("cluster is the default value");
//   - VPC_SCOPE takes the cluster's domain, clusterDnsDomain, and is "not
//     supported" on Autopilot;
//   - additive VPC scope (additiveVpcScopeDnsDomain) is "an add-on to
//     Cloud DNS cluster scope"; on Autopilot it "can be enabled only at
//     cluster creation"; "Creating additive VPC scope clusters in service
//     projects of shared VPC networks is not supported";
//   - "You cannot change the DNS scope in a cluster after you have set the
//     scope", and of the domains "You cannot change this value after you
//     set it"; a Standard cluster moves from kube-dns to Cloud DNS (or
//     back, from cluster scope) by an update;
//   - "cluster creation fails if there's already a response policy zone
//     that doesn't follow the naming convention" bound to the network,
//     for VPC and additive VPC scopes.
//
// Autopilot clusters get Cloud DNS's cluster scope when no provider is
// given ("Cloud DNS is already the default DNS provider"). The refusals'
// texts are UNVERIFIED (re-read 2026-12-02: those pages give none).
// Cloud DNS (cmd/cloudburrow, clouddnsgke.go) keeps a VPC scope's zone and
// PTR rules from the cluster's Services (DNSClusters, ClusterGet).

// SetDNSPolicyConflict is how a cluster's network's response policy that
// is not Cloud DNS for GKE's is found ("" for none); nil checks none.
func (s *Server) SetDNSPolicyConflict(f func(network string) string) {
	s.mu.Lock()
	s.dnsPolicyConflict = f
	s.mu.Unlock()
}

// vpcScoped is whether dc puts the cluster's names in its VPC network.
func vpcScoped(dc *containerpb.DNSConfig) bool {
	return dc.GetClusterDns() == containerpb.DNSConfig_CLOUD_DNS &&
		(dc.GetClusterDnsScope() == containerpb.DNSConfig_VPC_SCOPE || dc.GetAdditiveVpcScopeDnsDomain() != "")
}

// checkDNSDomain checks a domain: a DNS name of labels, without the root
// dot.
func checkDNSDomain(field, d string) error {
	d = strings.TrimSuffix(d, ".")
	bad := status.Errorf(codes.InvalidArgument, "%s %q is not a valid DNS domain.", field, d)
	if d == "" || len(d) > 253 {
		return bad
	}
	for _, l := range strings.Split(d, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return bad
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return bad
			}
		}
	}
	return nil
}

// normalizeDNSConfig checks dc and fills its defaults; autopilot is the
// cluster's mode. It returns the config the cluster keeps (nil for none).
func normalizeDNSConfig(field string, dc *containerpb.DNSConfig, autopilot bool) (*containerpb.DNSConfig, error) {
	if dc == nil {
		if autopilot {
			return &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS, ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}, nil
		}
		return nil, nil
	}
	out := proto.Clone(dc).(*containerpb.DNSConfig)
	switch out.ClusterDns {
	case containerpb.DNSConfig_PROVIDER_UNSPECIFIED, containerpb.DNSConfig_PLATFORM_DEFAULT,
		containerpb.DNSConfig_CLOUD_DNS, containerpb.DNSConfig_KUBE_DNS:
	default:
		return nil, status.Errorf(codes.InvalidArgument, "%s.cluster_dns %v is not a DNS provider.", field, out.ClusterDns)
	}
	if autopilot && (out.ClusterDns == containerpb.DNSConfig_PROVIDER_UNSPECIFIED || out.ClusterDns == containerpb.DNSConfig_PLATFORM_DEFAULT) {
		out.ClusterDns = containerpb.DNSConfig_CLOUD_DNS
	}
	cloud := out.ClusterDns == containerpb.DNSConfig_CLOUD_DNS
	switch out.ClusterDnsScope {
	case containerpb.DNSConfig_DNS_SCOPE_UNSPECIFIED:
		if cloud {
			out.ClusterDnsScope = containerpb.DNSConfig_CLUSTER_SCOPE
		}
	case containerpb.DNSConfig_CLUSTER_SCOPE, containerpb.DNSConfig_VPC_SCOPE:
		if !cloud {
			return nil, status.Errorf(codes.InvalidArgument, "%s.cluster_dns_scope can be set only with cluster_dns CLOUD_DNS.", field)
		}
	default:
		return nil, status.Errorf(codes.InvalidArgument, "%s.cluster_dns_scope %v is not a DNS scope.", field, out.ClusterDnsScope)
	}
	vpc := out.ClusterDnsScope == containerpb.DNSConfig_VPC_SCOPE
	if vpc && autopilot {
		return nil, status.Errorf(codes.InvalidArgument, "%s.cluster_dns_scope VPC_SCOPE is not supported on Autopilot clusters.", field)
	}
	switch {
	case vpc && out.ClusterDnsDomain == "":
		return nil, status.Errorf(codes.InvalidArgument, "%s.cluster_dns_domain is required with cluster_dns_scope VPC_SCOPE.", field)
	case !vpc && out.ClusterDnsDomain != "":
		return nil, status.Errorf(codes.InvalidArgument, "%s.cluster_dns_domain can be set only with cluster_dns_scope VPC_SCOPE.", field)
	case vpc:
		out.ClusterDnsDomain = strings.TrimSuffix(out.ClusterDnsDomain, ".")
		if err := checkDNSDomain(field+".cluster_dns_domain", out.ClusterDnsDomain); err != nil {
			return nil, err
		}
	}
	if out.AdditiveVpcScopeDnsDomain != "" {
		if !cloud || vpc {
			return nil, status.Errorf(codes.InvalidArgument, "%s.additive_vpc_scope_dns_domain can be set only with cluster_dns CLOUD_DNS and cluster_dns_scope CLUSTER_SCOPE.", field)
		}
		out.AdditiveVpcScopeDnsDomain = strings.TrimSuffix(out.AdditiveVpcScopeDnsDomain, ".")
		if err := checkDNSDomain(field+".additive_vpc_scope_dns_domain", out.AdditiveVpcScopeDnsDomain); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// checkDNSNetwork refuses a VPC-scoped config on a Shared VPC network
// (additive scope) or on a network bound to a response policy that is not
// Cloud DNS for GKE's. It is called without the Server's lock: Cloud DNS
// takes its own.
func (s *Server) checkDNSNetwork(dc *containerpb.DNSConfig, project, network string) error {
	if !vpcScoped(dc) {
		return nil
	}
	s.mu.Lock()
	conflict := s.dnsPolicyConflict
	s.mu.Unlock()
	if dc.GetAdditiveVpcScopeDnsDomain() != "" && strings.HasPrefix(network, "projects/") &&
		!strings.HasPrefix(network, "projects/"+project+"/") {
		return status.Error(codes.InvalidArgument, "Additive VPC scope is not supported for clusters in service projects of Shared VPC networks.")
	}
	if conflict != nil {
		if rp := conflict(network); rp != "" {
			return status.Errorf(codes.FailedPrecondition,
				"The cluster's network %s is bound to response policy %q, which does not follow Cloud DNS for GKE's naming convention: unbind it, then retry.", network, rp)
		}
	}
	return nil
}

// updateDNSConfig is desired_dns_config: the provider, scope and domains a
// Standard cluster may move to.
func (s *Server) updateDNSConfig(p parsed, want *containerpb.DNSConfig) (*containerpb.Operation, error) {
	s.mu.Lock()
	e, err := s.readyLocked(p)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	next, checkNet, err := nextDNSConfig(e.cluster, want)
	project, network := e.project, e.cluster.GetNetworkConfig().GetNetwork()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if checkNet {
		if err := s.checkDNSNetwork(next, project, network); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err = s.readyLocked(p)
	if err != nil {
		return nil, err
	}
	c := e.cluster
	kind, nodeLocal := e.kind, nodeLocalDNS(c)
	return s.startSettingLocked(p, e, containerpb.Operation_UPDATE_CLUSTER, func(ctx context.Context) error {
		// kube-dns to Cloud DNS: the nodes made from now on use it.
		return s.setNodeDNS(ctx, kind, next, nodeLocal, project, false)
	}, func() { c.NetworkConfig.DnsConfig = next }), nil
}

// nextDNSConfig is the config want moves c to, and whether its network is
// to be checked (a VPC scope newly enabled).
func nextDNSConfig(c *containerpb.Cluster, want *containerpb.DNSConfig) (*containerpb.DNSConfig, bool, error) {
	cur := c.GetNetworkConfig().GetDnsConfig()
	if c.GetAutopilot().GetEnabled() {
		return nil, false, status.Error(codes.FailedPrecondition, "The DNS configuration of an Autopilot cluster cannot be changed; its additive VPC scope can be enabled only at cluster creation.")
	}
	next := proto.Clone(want).(*containerpb.DNSConfig)
	curCloud := cur.GetClusterDns() == containerpb.DNSConfig_CLOUD_DNS
	// A field the update leaves out keeps its value, as gcloud's
	// --additive-vpc-scope-dns-domain and --disable-additive-vpc-scope
	// send the domain alone (UNVERIFIED, re-read 2026-12-02: the how-to
	// shows the flags, not the request).
	if next.ClusterDns == containerpb.DNSConfig_PROVIDER_UNSPECIFIED {
		next.ClusterDns = cur.GetClusterDns()
	}
	if next.ClusterDns == containerpb.DNSConfig_CLOUD_DNS && next.ClusterDnsScope == containerpb.DNSConfig_DNS_SCOPE_UNSPECIFIED && curCloud {
		next.ClusterDnsScope = cur.GetClusterDnsScope()
	}
	if next.ClusterDnsScope == containerpb.DNSConfig_VPC_SCOPE && next.ClusterDnsDomain == "" {
		next.ClusterDnsDomain = cur.GetClusterDnsDomain()
	}
	next, err := normalizeDNSConfig("update.desired_dns_config", next, false)
	if err != nil {
		return nil, false, err
	}
	nextCloud := next.GetClusterDns() == containerpb.DNSConfig_CLOUD_DNS
	if curCloud && cur.GetClusterDnsScope() == containerpb.DNSConfig_VPC_SCOPE &&
		(!nextCloud || next.GetClusterDnsScope() != containerpb.DNSConfig_VPC_SCOPE) {
		return nil, false, status.Error(codes.FailedPrecondition, "You cannot change the DNS scope of a cluster after it is set: re-create the cluster to leave VPC scope.")
	}
	if curCloud && nextCloud && cur.GetClusterDnsScope() != next.GetClusterDnsScope() {
		return nil, false, status.Error(codes.FailedPrecondition, "You cannot change the DNS scope of a cluster after it is set: re-create the cluster to change it.")
	}
	if d := cur.GetClusterDnsDomain(); d != "" && next.GetClusterDnsDomain() != d {
		return nil, false, status.Errorf(codes.FailedPrecondition, "cluster_dns_domain %q cannot be changed after it is set.", d)
	}
	if d := cur.GetAdditiveVpcScopeDnsDomain(); d != "" && next.GetAdditiveVpcScopeDnsDomain() != "" && next.GetAdditiveVpcScopeDnsDomain() != d {
		return nil, false, status.Errorf(codes.FailedPrecondition, "additive_vpc_scope_dns_domain %q cannot be changed after it is set; disable additive VPC scope first.", d)
	}
	return next, vpcScoped(next) && !vpcScoped(cur), nil
}

// ClusterGet is a GET of a running cluster's Kubernetes API at path, by
// the cluster's name (projects/P/locations/L/clusters/C).
func (s *Server) ClusterGet(ctx context.Context, name, path string) ([]byte, error) {
	ctl, err := s.controller()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	e, ok := s.clusters[name]
	kind := ""
	if ok {
		kind = e.kind
	}
	s.mu.Unlock()
	if !ok {
		return nil, notFound(name)
	}
	return ctl.Get(ctx, kind, path)
}

// NodeDNS is the DNS of a cluster's nodes: Cloud DNS for GKE's data plane
// (#2350, round 7), or a kube-dns cluster's metadata server (#2851).
type NodeDNS struct {
	// Addr is the name server ClusterFirst pods are given: the metadata
	// server's 169.254.169.254, or NodeLocal DNSCache's 169.254.20.10
	// ("Pods must be configured to use 169.254.20.10 as the name server",
	// re-read 2026-12-02: https://docs.cloud.google.com/kubernetes-engine/docs/concepts/about-cloud-dns),
	// on a Cloud DNS cluster; "" on a kube-dns cluster, whose pods keep
	// the kube-dns Service's address with or without NodeLocal DNSCache
	// (re-read 2026-12-13: kubernetes-engine/docs/concepts/service-discovery,
	// "Cloud DNS disabled: the kube-dns service IP address").
	Addr string
	// Domain is the cluster domain: cluster.local, or VPC scope's; ""
	// keeps the kubelet's.
	Domain string
	// Project is the cluster's project, of the nodes' search path.
	Project string
	// NodeLocal is whether the nodes made from now on run NodeLocal
	// DNSCache (nodelocaldns2862.go).
	NodeLocal bool
}

// NodeDNSer is a Backend whose nodes can be given their DNS. existing
// also moves the nodes already there (a new cluster's); without it only
// the nodes made from then on are, as an update on Google takes effect
// when node pools are re-created.
type NodeDNSer interface {
	SetNodeDNS(ctx context.Context, kind string, d NodeDNS, existing bool) error
}

// nodeDNSOf is the node DNS of a cluster with dnsConfig dc; nodeLocal is
// whether NodeLocal DNSCache runs (always on Autopilot, the
// dnsCacheConfig add-on on Standard).
//
// A kube-dns cluster's nodes get the metadata server's DNS and the
// kubelet's resolvConf, so its pods' search path is GKE's (#2851):
// search NAMESPACE.svc.cluster.local svc.cluster.local cluster.local
// c.PROJECT_ID.internal google.internal, options ndots:5
// (kubernetes-engine/docs/concepts/kube-dns, re-read 2026-12-13).
func nodeDNSOf(dc *containerpb.DNSConfig, nodeLocal bool, project string) (NodeDNS, bool) {
	if dc.GetClusterDns() != containerpb.DNSConfig_CLOUD_DNS {
		return NodeDNS{Project: project, NodeLocal: nodeLocal}, project != ""
	}
	d := NodeDNS{Addr: "169.254.169.254", Domain: "cluster.local", Project: project, NodeLocal: nodeLocal}
	if nodeLocal {
		d.Addr = "169.254.20.10"
	}
	if dc.GetClusterDnsScope() == containerpb.DNSConfig_VPC_SCOPE && dc.GetClusterDnsDomain() != "" {
		// VPC scope's Services are SERVICE.NAMESPACE.svc.DOMAIN, the
		// cluster's domain (UNVERIFIED, re-read 2026-12-02: cloud-dns
		// names the records, not the kubelet's cluster domain).
		d.Domain = dc.GetClusterDnsDomain()
	}
	return d, true
}

// nodeLocalDNS is whether cluster c runs NodeLocal DNSCache: Autopilot
// always does ("NodeLocal DNSCache is enabled by default" on Autopilot,
// kubernetes-engine/docs/how-to/nodelocal-dns-cache, re-read 2026-12-13),
// a Standard cluster with the dnsCacheConfig add-on.
func nodeLocalDNS(c *containerpb.Cluster) bool {
	return c.GetAutopilot().GetEnabled() || c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled()
}

// setNodeDNS gives the cluster's nodes their DNS, when the backend can.
func (s *Server) setNodeDNS(ctx context.Context, kind string, dc *containerpb.DNSConfig, nodeLocal bool, project string, existing bool) error {
	nd, ok := s.backend.(NodeDNSer)
	d, set := nodeDNSOf(dc, nodeLocal, project)
	if !ok || !set {
		return nil
	}
	if err := nd.SetNodeDNS(ctx, kind, d, existing); err != nil {
		return status.Errorf(codes.Internal, "Setting up DNS on the cluster's nodes failed: %v", err)
	}
	return nil
}
