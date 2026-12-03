package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	dnsv1 "google.golang.org/api/dns/v1"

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

// k8sDNSService and k8sEndpointSlice are the fields Cloud DNS for GKE reads
// of a Service (gkeservicelb.go's k8sService is the load balancers') and an
// EndpointSlice.
type k8sDNSService struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		Type         string    `json:"type"`
		ClusterIP    string    `json:"clusterIP"`
		ClusterIPs   []string  `json:"clusterIPs"`
		ExternalName string    `json:"externalName"`
		Ports        []k8sPort `json:"ports"`
	} `json:"spec"`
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
func gkeRecords(domain string, headlessOnly bool, svcs []k8sDNSService, slices []k8sEndpointSlice) ([]*dnsv1.ResourceRecordSet, map[string]string) {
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
			for _, sl := range bySvc[sv.Metadata.Namespace+"/"+sv.Metadata.Name] {
				for _, ep := range sl.Endpoints {
					if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
						continue
					}
					for _, ip := range ep.Addresses {
						if net.ParseIP(ip) == nil {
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
func gkeZoneSpec(cl gke.DNSCluster, svcs []k8sDNSService, slices []k8sEndpointSlice) (dns.GKEZone, bool) {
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

// gkeLoop keeps Cloud DNS for GKE's zones every 5 seconds.
func (c *cloudDNS) gkeLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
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
	keep := map[string]bool{}
	var problems []string
	for _, cl := range g.DNSClusters() {
		if d, _ := gkeDNSDomain(cl.DNS); d == "" {
			continue
		}
		if !cl.Running {
			keep[cl.Name] = true
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		svcs, slices, err := gkeDNSObjects(cctx, g, cl.Name)
		cancel()
		if err != nil {
			keep[cl.Name] = true
			problems = append(problems, fmt.Sprintf("%s: read its Services: %v", cl.Name, err))
			continue
		}
		if z, ok := gkeZoneSpec(cl, svcs, slices); ok {
			want = append(want, z)
		}
	}
	for _, err := range c.api.SyncGKE(want, keep) {
		problems = append(problems, err.Error())
	}
	return strings.Join(problems, "; ")
}

// gkeDNSObjects reads a cluster's Services and EndpointSlices.
func gkeDNSObjects(ctx context.Context, g *gke.Server, name string) ([]k8sDNSService, []k8sEndpointSlice, error) {
	b, err := g.ClusterGet(ctx, name, "/api/v1/services")
	if err != nil {
		return nil, nil, err
	}
	var sl struct {
		Items []k8sDNSService `json:"items"`
	}
	if err := json.Unmarshal(b, &sl); err != nil {
		return nil, nil, err
	}
	b, err = g.ClusterGet(ctx, name, "/apis/discovery.k8s.io/v1/endpointslices")
	if err != nil {
		return nil, nil, err
	}
	var el struct {
		Items []k8sEndpointSlice `json:"items"`
	}
	if err := json.Unmarshal(b, &el); err != nil {
		return nil, nil, err
	}
	return sl.Items, el.Items, nil
}
