package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	dnsv1 "google.golang.org/api/dns/v1"

	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// Cloud DNS for GKE's controller (#2350, round 6): for each running
// Kubernetes Engine cluster with a VPC scope (dnsConfig VPC_SCOPE, or
// additive VPC scope), its Services' records in Cloud DNS, as GKE's
// controller "syncs the cluster DNS records into a managed private DNS
// zone" (re-read 2026-12-02:
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/about-cloud-dns):
//
//   - a ClusterIP Service, SERVICE.NAMESPACE.svc.DOMAIN to its virtual
//     addresses (A, and AAAA for a dual-stack one), an SRV record of each
//     named port (_PORT._PROTOCOL.SERVICE.NAMESPACE.svc.DOMAIN) and a PTR
//     of each address;
//   - a headless Service, "the list of endpoint IP addresses", and "Each
//     Pod gets its own DNS record": HOSTNAME.SERVICE.NAMESPACE.svc.DOMAIN,
//     the endpoint's hostname or its address with hyphens (as the
//     Kubernetes DNS specification and CoreDNS name them), SRV records to
//     those names, and their PTRs;
//   - an ExternalName Service, a CNAME to its external name;
//   - additive VPC scope makes headless Services resolvable in the VPC
//     ("Resolving headless Services from Autopilot requires additive VPC
//     scope"), so its zone holds those alone.
//
// Ready endpoints only are named. SRV records' priority and weight
// (0 100) and the TTL (dns.GKERecordTTL) are UNVERIFIED (re-read
// 2026-12-02: about-cloud-dns gives neither).

// k8sService and k8sEndpointSlice are the fields read of a Service and an
// EndpointSlice.
type k8sService struct {
	Metadata struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		UID         string            `json:"uid"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Type                     string    `json:"type"`
		ClusterIP                string    `json:"clusterIP"`
		ClusterIPs               []string  `json:"clusterIPs"`
		ExternalName             string    `json:"externalName"`
		Ports                    []k8sPort `json:"ports"`
		LoadBalancerClass        string    `json:"loadBalancerClass"`
		LoadBalancerIP           string    `json:"loadBalancerIP"`
		LoadBalancerSourceRanges []string  `json:"loadBalancerSourceRanges"`
		SessionAffinity          string    `json:"sessionAffinity"`
	} `json:"spec"`
	Status struct {
		LoadBalancer struct {
			Ingress []struct {
				IP string `json:"ip"`
			} `json:"ingress"`
		} `json:"loadBalancer"`
	} `json:"status"`
}

type k8sPort struct {
	Name     string `json:"name"`
	Port     int32  `json:"port"`
	Protocol string `json:"protocol"`
}

type k8sEndpointSlice struct {
	Metadata struct {
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	AddressType string `json:"addressType"`
	Endpoints   []struct {
		Addresses  []string `json:"addresses"`
		Hostname   string   `json:"hostname"`
		Conditions struct {
			Ready *bool `json:"ready"`
		} `json:"conditions"`
	} `json:"endpoints"`
	Ports []k8sPort `json:"ports"`
}

// gkeDNSDomain is the domain of a cluster's VPC-scoped zone, and whether
// it is additive VPC scope's; "" when the cluster has no VPC scope.
func gkeDNSDomain(dc *containerpb.DNSConfig) (string, bool) {
	if dc.GetClusterDns() != containerpb.DNSConfig_CLOUD_DNS {
		return "", false
	}
	if dc.GetClusterDnsScope() == containerpb.DNSConfig_VPC_SCOPE {
		return strings.TrimSuffix(dc.GetClusterDnsDomain(), "."), false
	}
	if d := dc.GetAdditiveVpcScopeDnsDomain(); d != "" {
		return strings.TrimSuffix(d, "."), true
	}
	return "", false
}

// gkeRecords are the record sets and PTR targets (by address) of svcs and
// slices under domain; headlessOnly leaves ClusterIP and ExternalName
// Services out.
// Cloud DNS for GKE's quotas of a headless Service's pods.
const (
	gkeHeadlessIPv4Quota = 3500
	gkeHeadlessIPv6Quota = 2000
)

func gkeRecords(domain string, headlessOnly bool, svcs []k8sService, slices []k8sEndpointSlice) ([]*dnsv1.ResourceRecordSet, map[string]string) {
	sets := map[string]*dnsv1.ResourceRecordSet{}
	ptrs := map[string]string{}
	add := func(name, typ, data string) {
		k := strings.ToLower(name) + "/" + typ
		r, ok := sets[k]
		if !ok {
			r = &dnsv1.ResourceRecordSet{Kind: "dns#resourceRecordSet", Name: name, Type: typ, Ttl: dns.GKERecordTTL}
			sets[k] = r
		}
		for _, d := range r.Rrdatas {
			if d == data {
				return
			}
		}
		r.Rrdatas = append(r.Rrdatas, data)
	}
	addr := func(name, ip string) {
		p := net.ParseIP(ip)
		switch {
		case p == nil:
		case p.To4() != nil:
			add(name, "A", p.String())
		default:
			add(name, "AAAA", p.String())
		}
	}
	srv := func(base string, ports []k8sPort, target string) {
		for _, pt := range ports {
			if pt.Name == "" || pt.Port == 0 {
				continue
			}
			proto := strings.ToLower(pt.Protocol)
			if proto == "" {
				proto = "tcp"
			}
			add("_"+pt.Name+"._"+proto+"."+base, "SRV", "0 100 "+strconv.Itoa(int(pt.Port))+" "+target)
		}
	}
	bySvc := map[string][]k8sEndpointSlice{}
	for _, sl := range slices {
		n := sl.Metadata.Labels["kubernetes.io/service-name"]
		if n == "" {
			continue
		}
		bySvc[sl.Metadata.Namespace+"/"+n] = append(bySvc[sl.Metadata.Namespace+"/"+n], sl)
	}
	for _, sv := range svcs {
		base := sv.Metadata.Name + "." + sv.Metadata.Namespace + ".svc." + domain + "."
		switch {
		case sv.Spec.Type == "ExternalName":
			if headlessOnly || sv.Spec.ExternalName == "" {
				continue
			}
			add(base, "CNAME", strings.TrimSuffix(sv.Spec.ExternalName, ".")+".")
		case sv.Spec.ClusterIP == "None":
			// "Headless Services ... up to 3,500 Pods with IPv4 and 2,000
			// Pods with IPv6" (round 7, re-read 2026-12-02:
			// about-cloud-dns#quotas): the addresses past the quota get
			// no records (UNVERIFIED: which pods are left out is not
			// documented; here those after the first, in EndpointSlice
			// order).
			n4, n6 := 0, 0
			for _, sl := range bySvc[sv.Metadata.Namespace+"/"+sv.Metadata.Name] {
				for _, ep := range sl.Endpoints {
					if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
						continue
					}
					for _, ip := range ep.Addresses {
						p := net.ParseIP(ip)
						if p == nil {
							continue
						}
						if p.To4() != nil {
							if n4++; n4 > gkeHeadlessIPv4Quota {
								continue
							}
						} else if n6++; n6 > gkeHeadlessIPv6Quota {
							continue
						}
						host := ep.Hostname
						if host == "" {
							host = strings.NewReplacer(".", "-", ":", "-").Replace(ip)
						}
						target := host + "." + base
						addr(base, ip)
						addr(target, ip)
						srv(base, sl.Ports, target)
						ptrs[net.ParseIP(ip).String()] = target
					}
				}
			}
		default:
			if headlessOnly {
				continue
			}
			ips := sv.Spec.ClusterIPs
			if len(ips) == 0 && sv.Spec.ClusterIP != "" {
				ips = []string{sv.Spec.ClusterIP}
			}
			for _, ip := range ips {
				if net.ParseIP(ip) == nil {
					continue
				}
				addr(base, ip)
				ptrs[net.ParseIP(ip).String()] = base
			}
			if len(ips) > 0 {
				srv(base, sv.Spec.Ports, base)
			}
			// "for services of type LoadBalancer, Cloud DNS creates
			// records that are associated with the external load
			// balancer IP address" (round 7): its PTR to the Service's
			// name, the one record about-cloud-dns implies (UNVERIFIED,
			// re-read 2026-12-02: the page names no record). A loopback
			// address (an ephemeral external address here) has none.
			if sv.Spec.Type == "LoadBalancer" {
				for _, in := range sv.Status.LoadBalancer.Ingress {
					if ip := net.ParseIP(in.IP); ip != nil && !ip.IsLoopback() {
						ptrs[ip.String()] = base
					}
				}
			}
		}
	}
	out := make([]*dnsv1.ResourceRecordSet, 0, len(sets))
	for _, r := range sets {
		sort.Strings(r.Rrdatas)
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Type < out[j].Type
	})
	return out, ptrs
}

// gkeZoneSpec is what Cloud DNS keeps for cluster cl.
func gkeZoneSpec(cl gke.DNSCluster, svcs []k8sService, slices []k8sEndpointSlice) (dns.GKEZone, bool) {
	domain, additive := gkeDNSDomain(cl.DNS)
	if domain == "" {
		return dns.GKEZone{}, false
	}
	recs, ptrs := gkeRecords(domain, additive, svcs, slices)
	short := cl.Name[strings.LastIndex(cl.Name, "/")+1:]
	scope := "VPC_SCOPE"
	if additive {
		scope = "ADDITIVE_VPC_SCOPE"
	}
	// The descriptions are UNVERIFIED (re-read 2026-12-02: about-cloud-dns
	// gives none).
	return dns.GKEZone{Cluster: cl.Name, Project: cl.Project, Zone: dns.GKEZoneName(cl.Name, additive), DNSName: domain + ".",
		Description: fmt.Sprintf("Private zone for GKE cluster %q with cluster suffix %q in project %q with scope %q", short, domain+".", cl.Project, scope),
		Network:     cl.Network, Records: recs, Policy: dns.GKEPolicyName(cl.Network),
		PolicyDescription: fmt.Sprintf("Response policy for GKE clusters on network %q", cl.Network), PTRs: ptrs}, true
}

// gkeLoop keeps Cloud DNS for GKE's zones every 3 seconds.
func (c *cloudDNS) gkeLoop(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	last := ""
	for {
		if msg := c.syncGKE(ctx); msg != last {
			if msg != "" && c.logw != nil {
				fmt.Fprintf(c.logw, "cloud dns for gke: %s\n", msg)
			}
			last = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// syncGKE is one pass of gkeLoop; it returns its problems, "" for none.
func (c *cloudDNS) syncGKE(ctx context.Context) string {
	if c.gke == nil {
		return ""
	}
	g := c.gke()
	if g == nil {
		return ""
	}
	g.SetDNSPolicyConflict(c.api.GKEPolicyConflict)
	var want []dns.GKEZone
	zonal := map[string][]dns.GKEZone{}
	keep := map[string]bool{}
	var problems []string
	// Every running cluster's Services, for its LoadBalancer Services'
	// load balancers (gkelb.go).
	lbSvcs := map[string][]k8sService{}
	all := map[string]gke.DNSCluster{}
	for _, cl := range g.DNSClusters() {
		all[cl.Name] = cl
		vpcDomain, _ := gkeDNSDomain(cl.DNS)
		scope := gkeDNSClusterScope(cl.DNS)
		dnsOn := vpcDomain != "" || scope
		if !cl.Running {
			if dnsOn {
				keep[cl.Name] = true
			}
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		objs, err := gkeDNSObjects(cctx, g, cl.Name, scope && !cl.Autopilot, dnsOn)
		cancel()
		if err != nil {
			keep[cl.Name] = true
			problems = append(problems, fmt.Sprintf("%s: read its Services: %v", cl.Name, err))
			continue
		}
		lbSvcs[cl.Name] = objs.svcs
		if !dnsOn {
			continue
		}
		if z, ok := gkeZoneSpec(cl, objs.svcs, objs.slices); ok {
			want = append(want, z)
		}
		if scope {
			// Cluster scope (round 7): a zonal zone and response policy
			// in each zone of the cluster's region, and the kube-dns
			// ConfigMap's stub domains and upstream name servers as
			// global forwarding zones (Standard only).
			for _, z := range gkeClusterScopeSpecs(cl, objs.svcs, objs.slices) {
				zonal[z.loc] = append(zonal[z.loc], z.zone)
			}
			want = append(want, gkeStubSpecs(cl, objs.stubs, objs.upstream)...)
		}
	}
	if c.lbs != nil {
		problems = append(problems, c.lbs.sync(ctx, lbSvcs, all)...)
	}
	for _, err := range c.api.SyncGKE(want, keep) {
		problems = append(problems, err.Error())
	}
	locs := map[string]bool{}
	for loc := range zonal {
		locs[loc] = true
	}
	for loc := range c.api.ZonalServers() {
		locs[loc] = true
	}
	for loc := range locs {
		zs, err := c.api.Zonal(loc)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		for _, err := range zs.SyncGKE(zonal[loc], keep) {
			problems = append(problems, loc+": "+err.Error())
		}
	}
	return strings.Join(problems, "; ")
}

// gkeDNSClusterScope is whether a cluster has Cloud DNS's cluster scope
// (alone, or with additive VPC scope).
func gkeDNSClusterScope(dc *containerpb.DNSConfig) bool {
	return dc.GetClusterDns() == containerpb.DNSConfig_CLOUD_DNS && dc.GetClusterDnsScope() != containerpb.DNSConfig_VPC_SCOPE
}

// zonalSpec is a cluster scope zone of one Google Cloud zone.
type zonalSpec struct {
	loc  string
	zone dns.GKEZone
}

// gkeClusterScopeSpecs are cluster scope's zones: "the Cloud DNS
// controller creates a managed DNS zone in each Compute Engine zone of the
// region that the cluster belongs to", gke-CLUSTER_NAME-CLUSTER_HASH-dns
// of cluster.local bound to the cluster, with "1 response policy zone per
// cluster per Compute Engine zone", gke-CLUSTER_NAME-CLUSTER_HASH-rp, of
// its PTRs (re-read 2026-12-02:
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/about-cloud-dns).
func gkeClusterScopeSpecs(cl gke.DNSCluster, svcs []k8sService, slices []k8sEndpointSlice) []zonalSpec {
	const domain = "cluster.local"
	recs, ptrs := gkeRecords(domain, false, svcs, slices)
	p := strings.Split(cl.Name, "/")
	if len(p) < 6 {
		return nil
	}
	short := p[5]
	var out []zonalSpec
	for _, loc := range locations.Zones(dnsRegionOf(p[3])) {
		// The descriptions are UNVERIFIED (re-read 2026-12-02:
		// about-cloud-dns gives none).
		out = append(out, zonalSpec{loc: loc, zone: dns.GKEZone{Cluster: cl.Name, Project: cl.Project,
			Zone: dns.GKEZoneName(cl.Name, false), DNSName: domain + ".", ClusterBound: true,
			Description: fmt.Sprintf("Private zone for GKE cluster %q with cluster suffix %q in project %q with scope %q", short, domain+".", cl.Project, "CLUSTER_SCOPE"),
			Network:     cl.Network, Records: recs, Policy: dns.GKEClusterPolicyName(cl.Name),
			PolicyDescription: fmt.Sprintf("Response policy for GKE cluster %q in project %q", short, cl.Project), PTRs: ptrs}})
	}
	return out
}

// dnsRegionOf is a zone's region, a region itself otherwise.
func dnsRegionOf(loc string) string {
	if i := strings.LastIndex(loc, "-"); i > 0 && len(loc)-i == 2 {
		return loc[:i]
	}
	return loc
}

// gkeStubSpecs are the forwarding zones of a cluster's kube-dns
// ConfigMap: "For each DNS stubDomain, the Cloud DNS controller creates
// one forwarding zone", gke-CLUSTER_NAME-CLUSTER_HASH-DOMAIN_NAME_HASH,
// and its upstreamNameservers are gke-CLUSTER_NAME-CLUSTER_HASH-upstream,
// "Forwarding (global zone)" both, bound to the cluster (re-read
// 2026-12-02: about-cloud-dns). The upstream zone is of the root, so it
// takes every name nothing more specific answers (UNVERIFIED, re-read 2026-12-02: the page
// gives its name, not its DNS name).
func gkeStubSpecs(cl gke.DNSCluster, stubs map[string][]string, upstream []string) []dns.GKEZone {
	base := dns.GKEZoneName(cl.Name, false)
	base = strings.TrimSuffix(base, "-dns")
	var out []dns.GKEZone
	domains := make([]string, 0, len(stubs))
	for d := range stubs {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	for _, d := range domains {
		ips := gkeIPv4s(stubs[d])
		if len(ips) == 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSuffix(d, ".")) + "."
		out = append(out, dns.GKEZone{Cluster: cl.Name, Project: cl.Project, Zone: base + "-" + dns.GKEDomainHash(name),
			DNSName: name, Description: fmt.Sprintf("Stub domain %q of GKE cluster %q", name, cl.Name),
			Network: cl.Network, ClusterBound: true, Forward: ips})
	}
	if ips := gkeIPv4s(upstream); len(ips) > 0 {
		out = append(out, dns.GKEZone{Cluster: cl.Name, Project: cl.Project, Zone: base + "-upstream", DNSName: ".",
			Description: fmt.Sprintf("Upstream name servers of GKE cluster %q", cl.Name),
			Network:     cl.Network, ClusterBound: true, Forward: ips})
	}
	return out
}

// gkeIPv4s are the IPv4 addresses of addrs (kube-dns takes IP or IP:port;
// a forwarding target is an address on port 53), at most 5 as kube-dns's
// ConfigMap allows.
func gkeIPv4s(addrs []string) []string {
	var out []string
	for _, a := range addrs {
		if h, _, err := net.SplitHostPort(a); err == nil {
			a = h
		}
		if ip := net.ParseIP(strings.TrimSpace(a)); ip != nil && ip.To4() != nil && len(out) < 5 {
			out = append(out, ip.String())
		}
	}
	return out
}

// gkeDNSObjectSet are what Cloud DNS for GKE reads of a cluster.
type gkeDNSObjectSet struct {
	svcs     []k8sService
	slices   []k8sEndpointSlice
	stubs    map[string][]string
	upstream []string
}

// gkeDNSObjects reads a cluster's Services and EndpointSlices, and with
// kubeDNS the kube-dns ConfigMap's stubDomains and upstreamNameservers.
func gkeDNSObjects(ctx context.Context, g *gke.Server, name string, kubeDNS, slices bool) (gkeDNSObjectSet, error) {
	var out gkeDNSObjectSet
	b, err := g.ClusterGet(ctx, name, "/api/v1/services")
	if err != nil {
		return out, err
	}
	var sl struct {
		Items []k8sService `json:"items"`
	}
	if err := json.Unmarshal(b, &sl); err != nil {
		return out, err
	}
	if !slices {
		out.svcs = sl.Items
		return out, nil
	}
	b, err = g.ClusterGet(ctx, name, "/apis/discovery.k8s.io/v1/endpointslices")
	if err != nil {
		return out, err
	}
	var el struct {
		Items []k8sEndpointSlice `json:"items"`
	}
	if err := json.Unmarshal(b, &el); err != nil {
		return out, err
	}
	out.svcs, out.slices = sl.Items, el.Items
	if !kubeDNS {
		return out, nil
	}
	b, err = g.ClusterGet(ctx, name, "/api/v1/namespaces/kube-system/configmaps/kube-dns")
	if err != nil {
		if strings.Contains(err.Error(), "NotFound") || strings.Contains(err.Error(), "not found") {
			return out, nil
		}
		return out, err
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(b, &cm); err != nil {
		return out, err
	}
	// Values the ConfigMap's JSON does not parse as are ignored, as
	// kube-dns ignores them.
	if v := cm.Data["stubDomains"]; v != "" {
		_ = json.Unmarshal([]byte(v), &out.stubs)
	}
	if v := cm.Data["upstreamNameservers"]; v != "" {
		_ = json.Unmarshal([]byte(v), &out.upstream)
	}
	return out, nil
}

// cloudDNSNodeTargetFunc is Cloud DNS's server as a Kubernetes Engine
// node reaches it, once Cloud DNS has started (clouddns.go).
var cloudDNSNodeTargetFunc atomic.Pointer[func() string]

func setCloudDNSNodeTarget(f func() string) { cloudDNSNodeTargetFunc.Store(&f) }

// cloudDNSNodeTarget is Cloud DNS's server as a node reaches it, "" when
// it has not started.
func cloudDNSNodeTarget() string {
	if f := cloudDNSNodeTargetFunc.Load(); f != nil {
		return (*f)()
	}
	return ""
}
