package gke

import (
	"strconv"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// NodeLocal DNSCache on by default for new Standard clusters (#2880), as
// Google documents it (re-read 2026-12-13):
//
//   - release notes (new features), January 07, 2026: "NodeLocal DNSCache
//     is enabled by default on new Standard GKE clusters which are created
//     running version 1.34.1-gke.3720000 or later";
//   - how-to/nodelocal-dns-cache: "For Standard clusters, NodeLocal
//     DNSCache is enabled by default from version 1.34.1-gke.3720000 and
//     later", "but you can disable it": "You can disable NodeLocal
//     DNSCache when you create a new GKE Standard cluster on version
//     1.34.1-gke.3720000 or later" (gcloud's --addons=NodeLocalDNS=DISABLED,
//     the API's addonsConfig.dnsCacheConfig.enabled false). Earlier
//     versions keep it off unless the request enables it.
//
// The rule is the create-time version: "new ... clusters which are
// created running" it. A cluster made earlier keeps its add-on across an
// upgrade past the cutoff; upgrades never change addonsConfig.
//
// Neither the Cloud DNS scope, GKE Dataplane V2 nor the node pools' image
// is an exception the pages name. Windows Server pools do not run the
// cache ("not supported with Windows Server node pools"), which does not
// change the cluster's add-on; CloudBurrow serves no Windows pool.
//
// UNVERIFIED (2026-12-13, the pages above and the REST reference's
// AddonsConfig): Google says nothing of how the add-on reads back.
// CloudBurrow reads dnsCacheConfig {enabled: true} for a default-on
// cluster, {enabled: false} (REST {}) for one made with it disabled, and
// no dnsCacheConfig for an earlier version's cluster made without it.
// Nor does Google say whether an explicit {enabled: false} on an earlier
// version is refused; it asks for the default there, so CloudBurrow
// accepts it.

// nodeLocalDefaultVersion is the first GKE version whose new Standard
// clusters run NodeLocal DNSCache by default.
const nodeLocalDefaultVersion = "1.34.1-gke.3720000"

// gkeBuild is N of X.Y.Z-gke.N, 0 when absent.
func gkeBuild(v string) int {
	i := strings.Index(v, "-gke.")
	if i < 0 {
		return 0
	}
	n, _ := strconv.Atoi(v[i+len("-gke."):])
	return n
}

// NodeLocalDNSCacheDefault is whether a new Standard cluster created at
// GKE version v runs NodeLocal DNSCache when its request leaves
// addonsConfig.dnsCacheConfig unset: version 1.34.1-gke.3720000 or later,
// build number included.
func NodeLocalDNSCacheDefault(v string) bool {
	if c := compareVersions(v, nodeLocalDefaultVersion); c != 0 {
		return c > 0
	}
	return gkeBuild(v) >= gkeBuild(nodeLocalDefaultVersion)
}

// defaultDNSCache enables NodeLocal DNSCache on new Standard cluster c,
// created at version, when its request does not set the add-on.
func defaultDNSCache(c *containerpb.Cluster, version string) {
	if c.GetAutopilot().GetEnabled() || c.GetAddonsConfig().GetDnsCacheConfig() != nil || !NodeLocalDNSCacheDefault(version) {
		return
	}
	if c.AddonsConfig == nil {
		c.AddonsConfig = &containerpb.AddonsConfig{}
	}
	c.AddonsConfig.DnsCacheConfig = &containerpb.DnsCacheConfig{Enabled: true}
}

// DefaultVersion is the version a cluster is made on when its request
// names none: the first served.
func (s *Server) DefaultVersion() string { return s.opts.Versions[0].GKE }
