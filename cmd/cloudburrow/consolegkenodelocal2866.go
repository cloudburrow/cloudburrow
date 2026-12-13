package main

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// NodeLocal DNSCache on the Kubernetes clusters pages (#2866), as Google
// documents it (re-read 2026-12-13:
// https://docs.cloud.google.com/kubernetes-engine/docs/how-to/nodelocal-dns-cache):
//
//   - Create cluster (Standard): "Networking", "In the Advanced networking
//     options section, select the Enable NodeLocal DNSCache checkbox", then
//     Create;
//   - an existing cluster: "Under Networking, in the DNS provider field,
//     click Edit DNS provider. Select the Enable NodeLocal DNSCache
//     checkbox. Click Save changes." The same page's "use the Google Cloud
//     console to enable NodeLocal DNSCache only in new clusters" contradicts
//     its own steps; the steps are what the console offers, so both are
//     served;
//   - Autopilot: "enabled by default, and you can't disable it", so its
//     create page has no checkbox and its DNS provider has no edit;
//   - "This change requires recreating the nodes" (PR #2872 serves the
//     re-creation).
//
// UNVERIFIED (re-read 2026-12-13, the page above and
// https://docs.cloud.google.com/kubernetes-engine/docs/how-to/cloud-dns):
// the details page's NodeLocal DNSCache row and the Edit DNS provider
// dialog's layout; Google's pages name the controls but show neither.
//
// Standard clusters made on 1.34.1-gke.3720000 or later run it by default
// (#2880, internal/service/gke/nodelocaldefault2880.go), so the create
// checkbox starts checked when the version the cluster is made on is one
// of them, and a cleared box sends enabled false. The version field is
// free text, so the box follows the instance's default version; every
// version an instance serves is on the same side of the cutoff as its
// default (cmd/cloudburrow/gke.go's gkeVersions serves the previous
// image only when it is older, and that image, 1.35, is past the cutoff).
// UNVERIFIED (2026-12-13, how-to/nodelocal-dns-cache): Google's pages do
// not say whether the console's checkbox starts checked; it follows the
// API's default here.

// gkeNodeLocalDNSCacheLabel is the checkbox's label on both pages.
const gkeNodeLocalDNSCacheLabel = "Enable NodeLocal DNSCache"

// gkeNodeLocalDNSCacheHelp is the checkbox's help on both pages.
const gkeNodeLocalDNSCacheHelp = "Runs a DNS caching agent on every node, which answers the node's pods' queries. " +
	"Changing it on an existing cluster re-creates the nodes, respecting the maintenance policy."

// gkeNodeLocalDefault is whether Create cluster's Enable NodeLocal
// DNSCache starts checked: whether a Standard cluster made on the default
// version runs it by default (#2880).
func (p gkeClustersProvider) gkeNodeLocalDefault() bool {
	if api := p.gkeAPI(); api != nil {
		return gke.NodeLocalDNSCacheDefault(api.DefaultVersion())
	}
	return gke.NodeLocalDNSCacheDefault(gkeVersion(config.DefaultNodeImage))
}

// gkeNodeLocalDNSCache is whether the cluster runs NodeLocal DNSCache:
// always on Autopilot, else as its dnsCacheConfig add-on says.
func gkeNodeLocalDNSCache(c *containerpb.Cluster) bool {
	return c.GetAutopilot().GetEnabled() || c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled()
}

// gkeDNSProviderAction is Edit DNS provider on the DNS provider row: the
// provider, Cloud DNS's scope, and Enable NodeLocal DNSCache.
func gkeDNSProviderAction(c *containerpb.Cluster) console.Action {
	const id, label = "dnsprovider", "Edit DNS provider"
	if c.GetAutopilot().GetEnabled() {
		return console.Action{ID: id, Label: label, Unavailable: "Autopilot clusters use Cloud DNS and always run NodeLocal DNSCache: their DNS provider cannot be changed."}
	}
	dc := c.GetNetworkConfig().GetDnsConfig()
	scope, domain := "Cluster scope", ""
	if dc.GetClusterDnsScope() == containerpb.DNSConfig_VPC_SCOPE {
		scope, domain = "VPC scope", dc.GetClusterDnsDomain()
	}
	return console.Action{ID: id, Label: label, Title: label, Submit: "Save changes", Fields: []console.Field{
		{Name: "dns", Label: "DNS provider", Type: "radio", Options: []string{"Kube-dns", "Cloud DNS"}, Default: gkeDNSProviderText(dc)},
		{Name: "dnsScope", Label: "Cloud DNS scope", Type: "radio", Options: []string{"Cluster scope", "VPC scope"}, Default: scope, ShowWhen: "dns=Cloud DNS",
			Help: "The scope cannot be changed once set."},
		{Name: "dnsDomain", Label: "Custom domain", Type: "text", Default: domain, ShowWhen: "dns=Cloud DNS&dnsScope=VPC scope",
			Pattern: `^([a-zA-Z0-9]([a-zA-Z0-9\-]{0,61}[a-zA-Z0-9])?\.)*[a-zA-Z0-9]([a-zA-Z0-9\-]{0,61}[a-zA-Z0-9])?\.?$|^$`,
			Help:    "Required for VPC scope: the domain of the cluster's Services, unique in the network."},
		{Name: "nodeLocal", Label: gkeNodeLocalDNSCacheLabel, Type: "checkbox", Default: strconv.FormatBool(gkeNodeLocalDNSCache(c)), Help: gkeNodeLocalDNSCacheHelp},
	}}
}

// gkeWantedDNSConfig is the DNS config the dialog asks for, nil when it
// is the cluster's own.
func gkeWantedDNSConfig(c *containerpb.Cluster, v map[string]string) (*containerpb.DNSConfig, error) {
	cur := c.GetNetworkConfig().GetDnsConfig()
	if v["dns"] != "Cloud DNS" {
		if cur.GetClusterDns() != containerpb.DNSConfig_CLOUD_DNS {
			return nil, nil
		}
		return &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_KUBE_DNS}, nil
	}
	want := &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS, ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}
	if v["dnsScope"] == "VPC scope" {
		d := strings.TrimSpace(v["dnsDomain"])
		if d == "" {
			return nil, errors.New("VPC scope needs a custom domain")
		}
		want.ClusterDnsScope, want.ClusterDnsDomain = containerpb.DNSConfig_VPC_SCOPE, d
	}
	if cur.GetClusterDns() == containerpb.DNSConfig_CLOUD_DNS && cur.GetClusterDnsScope() == want.GetClusterDnsScope() &&
		strings.TrimSuffix(cur.GetClusterDnsDomain(), ".") == strings.TrimSuffix(want.GetClusterDnsDomain(), ".") {
		return nil, nil
	}
	return want, nil
}

// dnsProviderAct saves Edit DNS provider: the provider first, then the
// add-on, each its own update as the API takes them.
func (p gkeClustersProvider) dnsProviderAct(ctx context.Context, name string, c *containerpb.Cluster, v map[string]string) error {
	if c.GetAutopilot().GetEnabled() {
		return errors.New("an Autopilot cluster's DNS provider cannot be changed")
	}
	want, err := gkeWantedDNSConfig(c, v)
	if err != nil {
		return err
	}
	api := p.gkeAPI()
	if want != nil {
		if _, err := api.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name,
			Update: &containerpb.ClusterUpdate{DesiredDnsConfig: want}}); err != nil {
			return gkeStatusErr(err)
		}
	}
	on := v["nodeLocal"] == "true" || v["nodeLocal"] == "on"
	if on == gkeNodeLocalDNSCache(c) {
		return nil
	}
	// The provider's update may still be running: wait for it, as the
	// labels' save does.
	for i := 0; i < 50; i++ {
		_, err := api.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: &containerpb.ClusterUpdate{
			DesiredAddonsConfig: &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: on}}}})
		if err == nil || !strings.Contains(err.Error(), "incompatible operation") {
			return gkeStatusErr(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-gkeTick():
		}
	}
	return errors.New("the cluster is still busy; try again")
}
