package dns

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"sort"
	"strings"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
)

// Cloud DNS for GKE (#2350, round 6): a Kubernetes Engine cluster made
// with dnsConfig.clusterDns CLOUD_DNS and a VPC scope (VPC_SCOPE, or
// CLUSTER_SCOPE with additiveVpcScopeDnsDomain) has GKE's Cloud DNS
// controller keep its Services' records in Cloud DNS, where the whole VPC
// network resolves them (re-read 2026-12-02:
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/about-cloud-dns,
// https://docs.cloud.google.com/kubernetes-engine/docs/how-to/cloud-dns):
//
//   - a private zone per cluster, global, bound to the cluster's network:
//     gke-CLUSTER_NAME-CLUSTER_HASH-dns for VPC scope, ...-dns-vpc for
//     additive VPC scope, of the cluster's domain;
//   - a response policy per network, gke-NETWORK_NAME_HASH-rp, whose rules
//     are the PTR records ("PTR records are implemented by using response
//     policy rules");
//   - "Manual changes to the managed private DNS zones are not supported
//     and are overwritten by the Cloud DNS controller": SyncGKE puts the
//     controller's records back at each pass.
//
// The records themselves (A, AAAA, SRV, CNAME and the PTRs) are made from
// the cluster's Services by the caller (cmd/cloudburrow, clouddnsgke.go).
// Cluster scope's zones are zonal ("1 private zone per cluster per Compute
// Engine zone"), which v1's global API does not list; the cluster's pods
// resolve its names through its own CoreDNS (docs/gaps.md).

// GKEZone is what Cloud DNS for GKE keeps for one cluster's VPC scope.
type GKEZone struct {
	// Cluster is projects/P/locations/L/clusters/C.
	Cluster string
	// Project is the cluster's project, where its zone and policy are.
	Project string
	// Zone is the zone's name, DNSName its DNS name (absolute), and
	// Description its description.
	Zone, DNSName, Description string
	// Network is the cluster's network, relative
	// (projects/P/global/networks/N).
	Network string
	// Records are the zone's record sets, other than its SOA and NS.
	Records []*dnsv1.ResourceRecordSet
	// Policy is the network's response policy's name, PolicyDescription
	// its description, and PTRs the cluster's PTR records in it: each
	// address's PTR target, by address.
	Policy, PolicyDescription string
	PTRs                      map[string]string
	// ClusterBound binds the zone and the policy to the cluster rather
	// than its network: cluster scope's zonal zone and response policy
	// (round 7), and the stub domains' forwarding zones.
	ClusterBound bool
	// Forward, when set, makes the zone a forwarding zone to these IPv4
	// addresses (the kube-dns ConfigMap's stubDomains and
	// upstreamNameservers, round 7), with no records of its own.
	Forward []string
}

// GKEClusterHash is the CLUSTER_HASH of a cluster's zone names: 8 hex
// digits of its full name (UNVERIFIED, re-read 2026-12-02:
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/about-cloud-dns
// names the hash, not how it is made).
func GKEClusterHash(cluster string) string {
	h := sha256.Sum256([]byte(cluster))
	return hex.EncodeToString(h[:4])
}

// GKENetworkHash is NETWORK_NAME_HASH, of a network's relative name
// (UNVERIFIED, re-read 2026-12-02, as GKEClusterHash).
func GKENetworkHash(network string) string {
	h := sha256.Sum256([]byte(network))
	return hex.EncodeToString(h[:4])
}

// GKEZoneName is a cluster's VPC-scoped zone name: gke-CLUSTER_NAME-
// CLUSTER_HASH-dns, or -dns-vpc beside cluster scope (additive).
func GKEZoneName(cluster string, additive bool) string {
	short := cluster[strings.LastIndex(cluster, "/")+1:]
	n := "gke-" + short + "-" + GKEClusterHash(cluster) + "-dns"
	if additive {
		n += "-vpc"
	}
	return n
}

// GKEClusterPolicyName is cluster scope's response policy name of a
// cluster, gke-CLUSTER_NAME-CLUSTER_HASH-rp (round 7).
func GKEClusterPolicyName(cluster string) string {
	return strings.TrimSuffix(GKEZoneName(cluster, false), "-dns") + "-rp"
}

// GKEDomainHash is a stub domain's DOMAIN_NAME_HASH (UNVERIFIED, re-read 2026-12-02, as
// GKEClusterHash).
func GKEDomainHash(domain string) string {
	h := sha256.Sum256([]byte(strings.TrimSuffix(strings.ToLower(domain), ".")))
	return hex.EncodeToString(h[:4])
}

// GKEPolicyName is a network's response policy name, gke-NETWORK_NAME_HASH-rp.
func GKEPolicyName(network string) string { return "gke-" + GKENetworkHash(network) + "-rp" }

// gkeRulePrefix starts the names of a cluster's rules in its network's
// policy, which other clusters of the network share.
func gkeRulePrefix(cluster string) string { return "gke-" + GKEClusterHash(cluster) + "-" }

// GKEPolicyConflict is the response policy bound to network that is not
// Cloud DNS for GKE's: "Cluster creation fails if there's already a
// response policy zone that doesn't follow the naming convention" bound
// to the network. "" when there is none.
func (s *Server) GKEPolicyConflict(network string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := GKEPolicyName(network)
	for _, e := range s.respPolicies {
		for _, n := range rpNetworks(e.Policy) {
			if n == network && e.Policy.ResponsePolicyName != want {
				return e.Policy.ResponsePolicyName
			}
		}
	}
	return ""
}

// ptrName is ip's reverse lookup name.
func ptrName(ip string) (string, bool) {
	if net.ParseIP(ip) == nil {
		return "", false
	}
	n, err := mdns.ReverseAddr(ip)
	return n, err == nil
}

// gkeRuleName is a cluster's rule name for ip: its prefix and the address
// with each separator a hyphen.
func gkeRuleName(cluster, ip string) string {
	r := strings.NewReplacer(".", "-", ":", "-")
	return strings.TrimRight(gkeRulePrefix(cluster)+r.Replace(ip), "-")
}

// SyncGKE makes Cloud DNS for GKE's zones and PTR rules what want says,
// for the clusters of want, and removes those of a cluster in neither
// want nor keep (a deleted cluster, or one whose VPC scope was disabled).
// keep are the clusters whose records could not be read this pass, left
// as they are. Each problem is returned, one per cluster; the others
// are still synced.
func (s *Server) SyncGKE(want []GKEZone, keep map[string]bool) []error {
	var errs []error
	wanted := map[string]bool{}
	for _, w := range want {
		wanted[zoneKey(w.Project, w.Zone)] = true
		if err := s.syncGKEZone(w); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", w.Cluster, err))
		}
	}
	live := map[string]bool{}
	for _, w := range want {
		live[w.Cluster] = true
	}
	for c := range keep {
		live[c] = true
	}
	s.mu.Lock()
	dirty := false
	for k, z := range s.zones {
		if z.GKECluster == "" || wanted[k] || keep[z.GKECluster] {
			continue
		}
		delete(s.zones, k)
		delete(s.zoneOps, k)
		dirty = true
	}
	for k, e := range s.respPolicies {
		if e.GKERules == nil {
			continue
		}
		for rule, c := range e.GKERules {
			if keep[c] || (live[c] && gkeRuleWanted(want, c, rule)) {
				continue
			}
			delete(e.Rules, rule)
			delete(e.GKERules, rule)
			dirty = true
		}
		if len(e.GKERules) == 0 && len(e.Rules) == 0 && !gkePolicyWanted(want, e) {
			delete(s.respPolicies, k)
			dirty = true
		}
	}
	var err error
	if dirty {
		err = s.saveLocked()
	}
	s.mu.Unlock()
	if err != nil {
		errs = append(errs, err)
	}
	if dirty {
		s.changed()
	}
	return errs
}

// gkeRuleWanted is whether rule of cluster c is one of want's.
func gkeRuleWanted(want []GKEZone, c, rule string) bool {
	for _, w := range want {
		if w.Cluster != c {
			continue
		}
		for ip := range w.PTRs {
			if gkeRuleName(c, ip) == rule {
				return true
			}
		}
	}
	return false
}

func gkePolicyWanted(want []GKEZone, e *responsePolicyEntry) bool {
	for _, w := range want {
		if w.Project == e.Project && w.Policy == e.Policy.ResponsePolicyName {
			return true
		}
	}
	return false
}

// syncGKEZone makes one cluster's zone, records and rules what w says.
func (s *Server) syncGKEZone(w GKEZone) error {
	key := zoneKey(w.Project, w.Zone)
	s.mu.Lock()
	z, ok := s.zones[key]
	s.mu.Unlock()
	if !ok {
		mz := &dnsv1.ManagedZone{Name: w.Zone, DnsName: w.DNSName, Description: w.Description,
			Visibility: "private", PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{
				Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: computeURL + w.Network}}}}
		if w.ClusterBound {
			mz.PrivateVisibilityConfig = &dnsv1.ManagedZonePrivateVisibilityConfig{
				GkeClusters: []*dnsv1.ManagedZonePrivateVisibilityConfigGKECluster{{GkeClusterName: w.Cluster}}}
		}
		if len(w.Forward) > 0 {
			mz.ForwardingConfig = forwardingTo(w.Forward)
		}
		if _, err := s.createZone(w.Project, mz, true); err != nil {
			return fmt.Errorf("zone %s: %w", w.Zone, err)
		}
		s.mu.Lock()
		z = s.zones[key]
		if z != nil {
			z.GKECluster = w.Cluster
			_ = s.saveLocked()
		}
		s.mu.Unlock()
		if z == nil {
			return fmt.Errorf("zone %s was deleted while it was made", w.Zone)
		}
	}
	if len(w.Forward) > 0 {
		return s.syncGKEForward(z, w)
	}
	if err := s.syncGKERecords(z, w); err != nil {
		return err
	}
	return s.syncGKERules(w)
}

// forwardingTo is a forwarding configuration to addrs, by default path.
func forwardingTo(addrs []string) *dnsv1.ManagedZoneForwardingConfig {
	fc := &dnsv1.ManagedZoneForwardingConfig{Kind: "dns#managedZoneForwardingConfig"}
	for _, a := range addrs {
		fc.TargetNameServers = append(fc.TargetNameServers, &dnsv1.ManagedZoneForwardingConfigNameServerTarget{
			Kind: "dns#managedZoneForwardingConfigNameServerTarget", Ipv4Address: a})
	}
	return fc
}

// syncGKEForward puts a stub domain's forwarding zone's targets back to
// w's, as the controller overwrites manual changes.
func (s *Server) syncGKEForward(z *zone, w GKEZone) error {
	s.mu.Lock()
	var cur []string
	if fc := z.Zone.ForwardingConfig; fc != nil {
		for _, t := range fc.TargetNameServers {
			cur = append(cur, t.Ipv4Address)
		}
	}
	z.GKECluster = w.Cluster
	s.mu.Unlock()
	if strings.Join(cur, ",") == strings.Join(w.Forward, ",") {
		return nil
	}
	_, err := s.UpdateZone(w.Project, w.Zone, &dnsv1.ManagedZone{ForwardingConfig: forwardingTo(w.Forward)},
		map[string]bool{"forwardingConfig": true}, false, "")
	return err
}

// syncGKERecords replaces the zone's record sets, other than its apex SOA
// and NS, with w's, as changes of at most 1000 additions and deletions.
func (s *Server) syncGKERecords(z *zone, w GKEZone) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.zones[zoneKey(w.Project, w.Zone)] != z {
		return fmt.Errorf("zone %s was deleted", w.Zone)
	}
	z.GKECluster = w.Cluster
	desired := map[string]*dnsv1.ResourceRecordSet{}
	for _, r := range w.Records {
		desired[rrKey(r.Name, r.Type)] = r
	}
	var adds, dels []*dnsv1.ResourceRecordSet
	for k, cur := range z.Rrsets {
		if apex(z, cur.Name) && (cur.Type == "SOA" || cur.Type == "NS") {
			continue
		}
		d, ok := desired[k]
		if ok && same(d, cur) {
			continue
		}
		dels = append(dels, copyRR(cur))
	}
	for k, d := range desired {
		cur, ok := z.Rrsets[k]
		if ok && same(d, cur) {
			continue
		}
		adds = append(adds, d)
	}
	if len(adds) == 0 && len(dels) == 0 {
		return nil
	}
	sort.Slice(adds, func(i, j int) bool { return rrKey(adds[i].Name, adds[i].Type) < rrKey(adds[j].Name, adds[j].Type) })
	sort.Slice(dels, func(i, j int) bool { return rrKey(dels[i].Name, dels[i].Type) < rrKey(dels[j].Name, dels[j].Type) })
	// Deletions first, then additions, each in changes of up to 1000.
	const chunk = 1000
	for len(dels) > 0 {
		n := min(chunk, len(dels))
		if _, err := s.applyLocked(z, nil, dels[:n], indexed("additions"), indexed("deletions")); err != nil {
			return err
		}
		dels = dels[n:]
	}
	for len(adds) > 0 {
		n := min(chunk, len(adds))
		if _, err := s.applyLocked(z, adds[:n], nil, indexed("additions"), indexed("deletions")); err != nil {
			return err
		}
		adds = adds[n:]
	}
	s.gen++
	go s.changed()
	return nil
}

// syncGKERules makes the network's response policy hold w's PTR rules.
func (s *Server) syncGKERules(w GKEZone) error {
	if w.Policy == "" {
		return nil
	}
	s.mu.Lock()
	e, ok := s.respPolicies[policyKey(w.Project, w.Policy)]
	s.mu.Unlock()
	if !ok {
		if len(w.PTRs) == 0 {
			return nil
		}
		rp := &dnsv1.ResponsePolicy{ResponsePolicyName: w.Policy, Description: w.PolicyDescription,
			Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: computeURL + w.Network}}}
		if w.ClusterBound {
			rp.Networks = nil
			rp.GkeClusters = []*dnsv1.ResponsePolicyGKECluster{{GkeClusterName: w.Cluster}}
		}
		if _, err := s.CreateResponsePolicy(w.Project, rp); err != nil {
			return fmt.Errorf("response policy %s: %w", w.Policy, err)
		}
		s.mu.Lock()
		e = s.respPolicies[policyKey(w.Project, w.Policy)]
		s.mu.Unlock()
		if e == nil {
			return fmt.Errorf("response policy %s was deleted while it was made", w.Policy)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.GKERules == nil {
		e.GKERules = map[string]string{}
	}
	dirty := false
	want := map[string]*dnsv1.ResponsePolicyRule{}
	for ip, target := range w.PTRs {
		name, ok := ptrName(ip)
		if !ok {
			continue
		}
		rule := gkeRuleName(w.Cluster, ip)
		want[rule] = &dnsv1.ResponsePolicyRule{Kind: "dns#responsePolicyRule", RuleName: rule, DnsName: name,
			LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{
				Kind: "dns#resourceRecordSet", Name: name, Type: "PTR", Ttl: GKERecordTTL, Rrdatas: []string{target}}}}}
	}
	for rule, c := range e.GKERules {
		if c != w.Cluster {
			continue
		}
		if _, ok := want[rule]; !ok {
			delete(e.Rules, rule)
			delete(e.GKERules, rule)
			dirty = true
		}
	}
	for rule, r := range want {
		if cur, ok := e.Rules[rule]; ok && sameRule(cur, r) {
			e.GKERules[rule] = w.Cluster
			continue
		}
		if len(e.Rules) >= int(Quotas.ResponsePolicyRulesPerResponsePolicy) {
			return quotaExceeded("responsePolicyRulesPerResponsePolicy")
		}
		e.Rules[rule] = r
		e.GKERules[rule] = w.Cluster
		dirty = true
	}
	if !dirty {
		return nil
	}
	if err := s.saveLocked(); err != nil {
		return err
	}
	go s.changed()
	return nil
}

func sameRule(a, b *dnsv1.ResponsePolicyRule) bool {
	if a.DnsName != b.DnsName || a.LocalData == nil || b.LocalData == nil || len(a.LocalData.LocalDatas) != len(b.LocalData.LocalDatas) {
		return false
	}
	for i := range a.LocalData.LocalDatas {
		x, y := a.LocalData.LocalDatas[i], b.LocalData.LocalDatas[i]
		if !same(x, y) {
			return false
		}
	}
	return true
}

// GKERecordTTL is the TTL of Cloud DNS for GKE's records (UNVERIFIED,
// re-read 2026-12-02: about-cloud-dns does not give it).
const GKERecordTTL = 30
