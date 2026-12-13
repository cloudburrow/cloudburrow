// Package gkelb is Kubernetes Engine's load balancer controller for
// LoadBalancer Services (#2365, round 4): what GKE's controllers make in
// Compute Engine for each, made through the instance's Compute Engine API
// as they make it through Google's.
//
// GKE chooses the load balancer by the Service and the cluster's version
// (kubernetes-engine/docs/concepts/service-load-balancer, read
// 2026-12-02):
//
//   - an internal Service (networking.gke.io/load-balancer-type:
//     "Internal", or the older cloud.google.com/load-balancer-type) on a
//     cluster with GKE subsetting ("automatically enabled if your cluster
//     runs GKE 1.36 or later") gets an internal passthrough Network Load
//     Balancer whose backends are GCE_VM_IP network endpoint groups, one
//     per zone, under the k8s2- names (ModeILBSubsetting);
//   - without subsetting, the same load balancer over the nodes'
//     unmanaged instance groups k8s-ig--CLUSTER-ID, under cloud-provider's
//     names (ModeILBLegacy);
//   - an external Service with cloud.google.com/l4-rbs: "enabled" gets a
//     backend service based regional external passthrough Network Load
//     Balancer, GCE_VM_IP network endpoint groups on 1.32.2-gke.1652000
//     and later (every version served here), k8s2- names (ModeNetLBRBS);
//   - an external Service without it, before 1.37, a target pool based
//     one, a target pool of the nodes with a legacy HTTP health check,
//     cloud-provider's names (ModeNetLBTargetPool).
//
// Each gets its firewall rules (kubernetes-engine/docs/concepts/firewall-rules,
// read 2026-12-02): an allow of the Service's ports from
// loadBalancerSourceRanges (0.0.0.0/0 without) to the load balancer's
// address at priority 999 and a deny of everything else to it at 1000
// (from 1.35.1-gke.1473000 and 1.35.1-gke.1031000, which every version
// served here is past; the legacy internal one has no deny), and an allow
// of Google's health check ranges on the health check's port.
//
// Sync is given a cluster's Services and nodes and the resources it made
// before, and keeps exactly the wanted ones: it creates what is missing,
// changes what differs, and deletes the rest, a deleted Service's and a
// deleted cluster's included.
package gkelb

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// API is the Compute Engine API in process (compute.Server's Call).
type API interface {
	Call(method, project, path string, query map[string][]string, body map[string]any) (map[string]any, error)
}

// Mode is which of GKE's load balancers a Service gets.
type Mode string

// The four load balancers.
const (
	ModeILBSubsetting   Mode = "ilb-subsetting"
	ModeILBLegacy       Mode = "ilb-legacy"
	ModeNetLBRBS        Mode = "netlb-rbs"
	ModeNetLBTargetPool Mode = "netlb-targetpool"
)

// HealthCheckRanges are Google's health check probe ranges, the sources
// of GKE's health check firewall rules.
var HealthCheckRanges = []string{"130.211.0.0/22", "35.191.0.0/16", "209.85.152.0/22", "209.85.204.0/22"}

// NodesHealthCheckPort is kube-proxy's health port, which a Cluster
// Service's health check probes at /healthz.
const NodesHealthCheckPort = 10256

// Cluster is one cluster as its load balancers are named and placed.
type Cluster struct {
	// Project and Region are the cluster's.
	Project, Region string
	// ClusterID is the cluster's ID as cloud-provider's names carry it
	// (k8s-ig--ID, k8s-ID-node).
	ClusterID string
	// KubeSystemUID is the kube-system namespace's UID (k8s2- names).
	KubeSystemUID string
	// Network and Subnetwork are relative names
	// (projects/P/global/networks/N, projects/P/regions/R/subnetworks/S).
	Network, Subnetwork string
	// NodeTag is GKE's node tag, the firewall rules' target.
	NodeTag string
	// Subsetting is GKE subsetting for internal Services.
	Subsetting bool
	// Version is the control plane's version (1.MINOR.PATCH-gke.N),
	// which chooses a mixed-protocol Service's load balancer.
	Version string
	// DualStack is a dual-stack cluster's (ipAllocationPolicy.stackType
	// IPV4_IPV6, #2426): its Services may ask for IPv6.
	DualStack bool
}

// Node is one node: its instance's name and zone.
type Node struct{ Name, Zone string }

// Port is a Service's port.
type Port struct {
	Protocol       string // TCP, UDP
	Port, NodePort int
}

// Service is one LoadBalancer Service.
type Service struct {
	Namespace, Name, UID string
	// Internal is an internal load balancer's; RBS a backend service
	// based external one's.
	Internal, RBS bool
	Ports         []Port
	// Local is externalTrafficPolicy Local, with HealthCheckNodePort.
	Local               bool
	HealthCheckNodePort int
	// SourceRanges are loadBalancerSourceRanges.
	SourceRanges []string
	// IP is spec.loadBalancerIP, "" for an ephemeral address.
	IP string
	// ClientIP is sessionAffinity ClientIP.
	ClientIP bool
	// GlobalAccess is an internal Service's
	// networking.gke.io/internal-load-balancer-allow-global-access.
	GlobalAccess bool
	// Subnet is an internal Service's
	// networking.gke.io/internal-load-balancer-subnet: the subnet of the
	// cluster's region its address is taken from, the cluster's own when
	// "".
	Subnet string
	// Families are spec.ipFamilies (IPv4, IPv6), in order; IPv4 alone
	// when empty (#2426).
	Families []string
	// StaticIPNames is the networking.gke.io/load-balancer-ip-addresses
	// annotation (#2516): the names of the region's static addresses the
	// backend service based load balancers use, "" when absent.
	StaticIPNames string
	// NetworkTier is the cloud.google.com/network-tier annotation of an
	// external Service (#2516), NetworkTierSet whether it is present.
	NetworkTier    string
	NetworkTierSet bool
	// SourceRangesFromSpec is whether SourceRanges are
	// spec.loadBalancerSourceRanges; SourceRangesAnnotation is the
	// service.beta.kubernetes.io/load-balancer-source-ranges annotation,
	// SourceRangesAnnotationSet whether it is present: ingress-gce's L4
	// controllers parse it when the spec has none, an empty value too
	// (#2587, getAllSourceRanges).
	SourceRangesFromSpec      bool
	SourceRangesAnnotation    string
	SourceRangesAnnotationSet bool
	// Skip is a Service its controller's work queue does not sync at
	// this pass (#2587): a user error forgot it until its next enqueue,
	// or a failed sync's retry is not due. Sync leaves its load balancer
	// as it is: it keeps Held, the resources the Service's last sync
	// kept (Result.Held), and, as ingress-gce's NEG controller syncs a
	// Service's network endpoint groups apart from the L4 controllers'
	// queues, keeps the nodes of its NEGs among them; it makes no other
	// call for it.
	Skip bool
	Held []string
}

// IPv4 is whether the Service has the IPv4 family.
func (s Service) IPv4() bool {
	if len(s.Families) == 0 {
		return true
	}
	for _, f := range s.Families {
		if strings.EqualFold(f, "IPv4") {
			return true
		}
	}
	return false
}

// IPv6 is whether the Service has the IPv6 family.
func (s Service) IPv6() bool {
	for _, f := range s.Families {
		if strings.EqualFold(f, "IPv6") {
			return true
		}
	}
	return false
}

// IPv6 health check probe ranges (load-balancing/docs/health-check-concepts,
// read 2026-12-03): a backend service based regional external
// passthrough Network Load Balancer's, and an internal passthrough one's.
const (
	ExternalIPv6HealthCheckRange = "2600:1901:8001::/48"
	InternalIPv6HealthCheckRange = "2600:2d00:1:b029::/64"
)

// ipv6Err is why s, which asks for IPv6, gets no IPv6 load balancer on
// c, nil when it gets one: GKE serves IPv6 LoadBalancer Services on a
// dual-stack cluster with GKE subsetting's internal load balancer and the
// backend service based external one, whose controllers make the -ipv6
// resources (kubernetes-engine/docs/concepts/firewall-rules, read
// 2026-12-03: the -ipv6 rules exist "when one of the following is
// enabled: GKE subsetting ... Backend service-based regional external
// passthrough Network Load Balancer"); the others refuse it (#2481,
// kubernetes-engine/docs/concepts/service-load-balancer, read
// 2026-12-03: "External IPv6 LoadBalancer Services require a backend
// service-based regional external passthrough Network Load Balancer" and
// "IPv6 LoadBalancer Services always use GCE_VM_IP NEG backends", which
// only GKE subsetting's internal load balancer has; the Event's wording
// is CloudBurrow's); a mixed-protocol one needs the L3_DEFAULT rules of
// MixedProtocolVersion, as the two-rule IPv4 form is IPv4 only
// (ingress-gce's HoldExternalIPv4).
func ipv6Err(c Cluster, s Service, m Mode) error {
	if !s.IPv6() {
		return nil
	}
	if !c.DualStack {
		return errors.New("the Service asks for IPv6, and the cluster is not dual-stack (ipAllocationPolicy.stackType IPV4_IPV6)")
	}
	switch m {
	case ModeILBLegacy:
		return errors.New("an IPv6 internal Service needs GKE subsetting (networkConfig.enableL4ilbSubsetting)")
	case ModeNetLBTargetPool:
		return errors.New("an IPv6 external Service needs a backend service based load balancer: set cloud.google.com/l4-rbs: \"enabled\" or loadBalancerClass networking.gke.io/l4-regional-external")
	}
	if s.Mixed() && !VersionAtLeast(c.Version, MixedProtocolVersion) {
		return fmt.Errorf("mixed-protocol IPv6 Services need GKE %s or later", MixedProtocolVersion)
	}
	return nil
}

// Key is the Service's namespace/name.
func (s Service) Key() string { return s.Namespace + "/" + s.Name }

// ModeOf is the load balancer s gets on c.
func ModeOf(c Cluster, s Service) Mode {
	switch {
	case s.Internal && c.Subsetting:
		return ModeILBSubsetting
	case s.Internal:
		return ModeILBLegacy
	case s.RBS:
		return ModeNetLBRBS
	}
	return ModeNetLBTargetPool
}

// portProto is a port's protocol, TCP when unset.
func portProto(p Port) string {
	if p.Protocol == "" {
		return "TCP"
	}
	return strings.ToUpper(p.Protocol)
}

// Protocol is the Service's protocol: its ports' one, TCP when unset,
// L3_DEFAULT for a Service of both TCP and UDP ports (Mixed).
func (s Service) Protocol() string {
	if s.Mixed() {
		return "L3_DEFAULT"
	}
	if len(s.Ports) == 0 {
		return "TCP"
	}
	return portProto(s.Ports[0])
}

// Mixed is whether the Service has both TCP and UDP ports (a
// mixed-protocol Service).
func (s Service) Mixed() bool {
	seen := map[string]bool{}
	for _, p := range s.Ports {
		seen[portProto(p)] = true
	}
	return seen["TCP"] && seen["UDP"]
}

// MixedProtocolVersion is the first version whose mixed-protocol Services
// get one L3_DEFAULT forwarding rule ("Mixed-protocol load balancing is
// generally available from GKE version 1.36.2-gke.1498000 and later",
// kubernetes-engine/docs/how-to/mixed-protocol-lb, read 2026-12-02);
// MixedProtocolExternalVersion the first whose external IPv4 ones get
// two (TCP and UDP).
const (
	MixedProtocolVersion         = "1.36.2-gke.1498000"
	MixedProtocolExternalVersion = "1.34.1-gke.2190000"
)

// VersionAtLeast is whether GKE version v (1.MINOR.PATCH-gke.N) is min or
// later; false for a version it cannot read.
func VersionAtLeast(v, min string) bool {
	a, ok1 := versionParts(v)
	b, ok2 := versionParts(min)
	if !ok1 || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

func versionParts(v string) ([4]int, bool) {
	var out [4]int
	base, gke, _ := strings.Cut(v, "-gke.")
	p := strings.Split(base, ".")
	if len(p) != 3 {
		return out, false
	}
	for i, x := range p {
		n, err := strconv.Atoi(x)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	if gke != "" {
		n, err := strconv.Atoi(gke)
		if err != nil {
			return out, false
		}
		out[3] = n
	}
	return out, true
}

// ForwardingRuleOf is the relative name of the forwarding rule s gets on
// c, the first of a split mixed-protocol Service's two (TCP).
func ForwardingRuleOf(c Cluster, s Service) string {
	return ForwardingRulesOf(c, s)[0]
}

// ForwardingRulesOf are the relative names of the forwarding rules s gets
// on c: one, or a split mixed-protocol Service's TCP and UDP rules
// (SplitMixed).
func ForwardingRulesOf(c Cluster, s Service) []string {
	region := "projects/" + c.Project + "/regions/" + c.Region + "/forwardingRules/"
	switch ModeOf(c, s) {
	case ModeILBSubsetting, ModeNetLBRBS:
		n := NewL4Namer(c.KubeSystemUID)
		var out []string
		if s.IPv4() {
			if SplitMixed(c, s) {
				out = append(out, region+n.ForwardingRule(s.Namespace, s.Name, "TCP"), region+n.ForwardingRule(s.Namespace, s.Name, "UDP"))
			} else {
				out = append(out, region+n.ForwardingRule(s.Namespace, s.Name, s.Protocol()))
			}
		}
		if s.IPv6() {
			out = append(out, region+n.IPv6ForwardingRule(s.Namespace, s.Name, s.Protocol()))
		}
		return out
	}
	return []string{region + LegacyName(s.UID)}
}

// SplitMixed is whether s, a mixed-protocol external Service with a
// backend service based load balancer, gets two forwarding rules on one
// address, a TCP one and a UDP one, as on 1.34.1-gke.2190000 up to
// 1.36.2-gke.1498000: ingress-gce's MixedManagerNetLB makes them, named
// k8s2-tcp- and k8s2-udp-, without its L3_DEFAULT flag
// (pkg/l4/forwardingrules/netlb_mixed_manager.go, read 2026-12-03), and
// "Mixed-protocol load balancing is generally available from GKE version
// 1.36.2-gke.1498000" (kubernetes-engine/docs/how-to/mixed-protocol-lb)
// with one L3_DEFAULT rule.
func SplitMixed(c Cluster, s Service) bool {
	return s.Mixed() && s.IPv4() && ModeOf(c, s) == ModeNetLBRBS && !VersionAtLeast(c.Version, MixedProtocolVersion) &&
		VersionAtLeast(c.Version, MixedProtocolExternalVersion)
}

// mixedErr is why s, a mixed-protocol Service, gets no load balancer on
// c, nil when it gets one (an L3_DEFAULT forwarding rule): GKE serves
// mixed protocols with GKE subsetting's internal load balancer and the
// backend service based external one only
// (kubernetes-engine/docs/how-to/mixed-protocol-lb, read 2026-12-02).
func mixedErr(c Cluster, s Service, m Mode) error {
	switch m {
	case ModeILBLegacy:
		return errors.New("a mixed-protocol internal Service needs GKE subsetting (networkConfig.enableL4ilbSubsetting)")
	case ModeNetLBTargetPool:
		return errors.New("a mixed-protocol external Service needs a backend service based load balancer: set cloud.google.com/l4-rbs: \"enabled\" or loadBalancerClass networking.gke.io/l4-regional-external")
	}
	if VersionAtLeast(c.Version, MixedProtocolVersion) {
		return nil
	}
	if SplitMixed(c, s) {
		return nil // two forwarding rules (TCP and UDP) on one address
	}
	return fmt.Errorf("mixed-protocol Services need GKE %s or later (external IPv4 ones %s)", MixedProtocolVersion, MixedProtocolExternalVersion)
}

// Finalizer is the finalizer GKE's controller for mode puts on a Service
// while its load balancer exists.
func Finalizer(m Mode) string {
	switch m {
	case ModeILBSubsetting:
		return "gke.networking.io/l4-ilb-v2"
	case ModeNetLBRBS:
		return "gke.networking.io/l4-netlb-v2"
	}
	return "service.kubernetes.io/load-balancer-cleanup"
}

// Finalizers are every finalizer Finalizer gives.
var Finalizers = []string{"gke.networking.io/l4-ilb-v2", "gke.networking.io/l4-netlb-v2", "service.kubernetes.io/load-balancer-cleanup"}

// Result is what Sync did for a Service.
type Result struct {
	// IP is the load balancer's address, Rule its forwarding rule's
	// relative name (a split mixed-protocol Service's TCP one): the
	// first family's.
	IP, Rule string
	// IPs are its addresses, one for each of the Service's families in
	// their order (an IPv6 one without its /96).
	IPs []string
	// Rules are its forwarding rules' relative names.
	Rules []string
	// Mode is its load balancer.
	Mode Mode
	// Annotations are the service.kubernetes.io/ resource annotations
	// ingress-gce's L4 controllers set (ModeILBSubsetting and
	// ModeNetLBRBS; cloud-provider's legacy ones set none), its names of
	// what it made (pkg/l4/annotations/service.go and the L4 resources'
	// result.Annotations, read 2026-12-03): the backend service, health
	// check and its firewall rule, the allow rule, the NetLB's deny rule,
	// and tcp-, udp- or l3-forwarding-rule by each rule's protocol.
	Annotations map[string]string
	// Err is why it has none, nil when it has.
	Err error
	// Events are the Events its sync records besides its outcome's, as
	// IPv4ToUse's MixedStaticIP (#2516), whatever the outcome.
	Events []Event
	// Held are the resources this sync kept for the Service, made or
	// to be made, shared ones too (#2587): a later Sync that skips the
	// Service keeps them (Service.Held).
	Held []string
	// Skipped is a Service.Skip one's: Sync did not sync it.
	Skipped bool
}

// Event is an Event a sync records: its type and reason, and message.
type Event struct{ Type, Reason, Message string }

// ResourceAnnotations are every service.kubernetes.io/ resource
// annotation ingress-gce's L4 controllers set and remove
// (L4DualStackResourceAnnotationKeys).
var ResourceAnnotations = []string{
	"service.kubernetes.io/backend-service", "service.kubernetes.io/tcp-forwarding-rule",
	"service.kubernetes.io/udp-forwarding-rule", "service.kubernetes.io/l3-forwarding-rule",
	"service.kubernetes.io/healthcheck", "service.kubernetes.io/firewall-rule", "service.kubernetes.io/firewall-rule-deny",
	"service.kubernetes.io/firewall-rule-for-hc",
	"service.kubernetes.io/firewall-rule-ipv6", "service.kubernetes.io/firewall-rule-deny-ipv6",
	"service.kubernetes.io/firewall-rule-for-hc-ipv6", "service.kubernetes.io/tcp-forwarding-rule-ipv6",
	"service.kubernetes.io/udp-forwarding-rule-ipv6", "service.kubernetes.io/l3-forwarding-rule-ipv6",
}

// res is one wanted resource: its relative name, kind, body and, for a
// group or a pool, the instances it should hold.
type res struct {
	rel     string
	kind    string
	body    map[string]any
	members []string // instance relative names
}

// kinds in the order they are made; deletion goes the other way.
var kindOrder = []string{"firewall", "neg", "ig", "healthCheck", "httpHealthCheck", "backendService", "targetPool", "forwardingRule"}

func rank(kind string) int {
	for i, k := range kindOrder {
		if k == kind {
			return i
		}
	}
	return len(kindOrder)
}

// kindOf is a relative name's kind.
func kindOf(rel string) string {
	for coll, k := range map[string]string{"/firewalls/": "firewall", "/networkEndpointGroups/": "neg", "/instanceGroups/": "ig",
		"/healthChecks/": "healthCheck", "/httpHealthChecks/": "httpHealthCheck", "/backendServices/": "backendService",
		"/targetPools/": "targetPool", "/forwardingRules/": "forwardingRule"} {
		if strings.Contains(rel, coll) {
			return k
		}
	}
	return ""
}

// Reconciler makes the resources through API.
type Reconciler struct {
	API API
}

// UserError is a sync's error that the Service's spec causes
// (l4utils.UserError), which ingress-gce's L4 controllers do not retry:
// their syncWrapper's skipUserError returns nil for an error
// resources.IsUserError tells (pkg/l4/controllers/l4lbcommon.go,
// pkg/l4/resources/user_error.go, kubernetes/ingress-gce master, read
// 2026-12-03), so the work queue forgets the Service until its next
// update or resync (#2496). CloudBurrow marks the spec checks it makes
// before any API call (ports, protocols, mixed protocols, IPv6); the
// Compute Engine errors ingress-gce counts as the user's are told by
// IsUserError (usererror.go, #2503).
type UserError struct{ Err error }

func (e UserError) Error() string { return e.Err.Error() }
func (e UserError) Unwrap() error { return e.Err }

// statusOf is an API error's HTTP status, 0 for another error.
func statusOf(err error) int {
	var s interface{ Status() (int, string) }
	if errors.As(err, &s) {
		code, _ := s.Status()
		return code
	}
	return 0
}

// split is a relative name's project and path after projects/P/.
func split(rel string) (string, string) {
	p := strings.SplitN(rel, "/", 3)
	if len(p) < 3 {
		return "", rel
	}
	return p[1], p[2]
}

func (r *Reconciler) call(method, rel string, body map[string]any) (map[string]any, error) {
	project, path := split(rel)
	return r.API.Call(method, project, path, nil, body)
}

// coll is a relative name's collection (its path without the name).
func coll(rel string) string { return rel[:strings.LastIndex(rel, "/")] }

func last(rel string) string { return rel[strings.LastIndex(rel, "/")+1:] }

// Sync keeps the resources of cluster c's LoadBalancer Services svcs on
// nodes: made lists the relative names it made before (for this cluster);
// it returns each Service's result, by Key, and the names it holds now.
// A resource it could not delete stays in the list, to be tried again,
// and in the third result.
func (r *Reconciler) Sync(c Cluster, nodes []Node, svcs []Service, made []string) (map[string]Result, []string, []string) {
	results := map[string]Result{}
	want := map[string]bool{}
	var holding []string
	keep := func(rel string) {
		if !want[rel] {
			want[rel] = true
			holding = append(holding, rel)
		}
	}
	sort.Slice(svcs, func(i, j int) bool { return svcs[i].Key() < svcs[j].Key() })
	for _, s := range svcs {
		if s.Skip {
			results[s.Key()] = r.skip(c, nodes, s, keep)
			continue
		}
		var held []string
		res, err := r.ensure(c, nodes, s, func(rel string) {
			keep(rel)
			held = append(held, rel)
		})
		if err != nil {
			res.Err = err
		}
		res.Held = held
		results[s.Key()] = res
	}
	// What was made before and is wanted no more, the forwarding rules
	// first.
	var stale []string
	for _, rel := range made {
		if !want[rel] {
			stale = append(stale, rel)
		}
	}
	sort.SliceStable(stale, func(i, j int) bool { return rank(kindOf(stale[i])) > rank(kindOf(stale[j])) })
	var left []string
	for _, rel := range stale {
		if _, err := r.call(http.MethodDelete, rel, nil); err != nil && statusOf(err) != http.StatusNotFound {
			holding = append(holding, rel)
			left = append(left, rel)
		}
	}
	sort.Strings(holding)
	return results, holding, left
}

// skip is Sync of a Service its controller's work queue does not sync
// (Service.Skip, #2587): what its last sync kept stays, and its network
// endpoint groups among them follow the nodes, as ingress-gce's NEG
// controller keeps them apart from the L4 controllers' work queues
// (pkg/neg/controller.go's node handler, kubernetes/ingress-gce v1.44.2).
// A NEG that cannot be kept is left for the Service's next sync.
func (r *Reconciler) skip(c Cluster, nodes []Node, s Service, keep func(string)) Result {
	m := ModeOf(c, s)
	held := map[string]bool{}
	for _, rel := range s.Held {
		keep(rel)
		held[rel] = true
	}
	if (m == ModeILBSubsetting || m == ModeNetLBRBS) && len(s.Ports) > 0 {
		for _, g := range buildPlan(c, nodes, s, m, s.Protocol()).groups {
			if held[g.rel] {
				_ = r.ensureGroup(g)
			}
		}
	}
	return Result{Mode: m, Held: s.Held, Skipped: true}
}

// plan is what one Service needs, in kindOrder but for its firewall rules,
// which name its address and so come after its forwarding rules.
type plan struct {
	mode    Mode
	groups  []res // negs or igs
	hc      res
	backend res // a backend service or a target pool
	// rules are its forwarding rule, or a split mixed-protocol Service's
	// two (rule makes one for an address).
	rules    []res
	rule     func(ip string) []res
	firewall func(ip string) []res
	// rule6 and firewall6 are an IPv6 Service's IPv6 forwarding rule
	// and firewall rules (#2426), nil for a load balancer without.
	rule6, firewall6 func(ip string) []res
	// annotations are its resource annotations but the forwarding rules';
	// annotations4 the IPv4 firewall rules', annotations6 the IPv6 ones'.
	annotations, annotations4, annotations6 map[string]string
}

func (r *Reconciler) ensure(c Cluster, nodes []Node, s Service, keep func(string)) (Result, error) {
	res, err := r.ensureMode(c, nodes, s, keep)
	if err != nil && (res.Mode == ModeILBSubsetting || res.Mode == ModeNetLBRBS) {
		// ingress-gce's L4 controllers' errors (#2503).
		err = l4RuleError(err)
	}
	return res, err
}

func (r *Reconciler) ensureMode(c Cluster, nodes []Node, s Service, keep func(string)) (Result, error) {
	m := ModeOf(c, s)
	out := Result{Mode: m}
	if len(s.Ports) == 0 {
		return out, UserError{errors.New("the Service has no ports")}
	}
	proto := s.Protocol()
	for _, p := range s.Ports {
		if pr := portProto(p); pr != "TCP" && pr != "UDP" {
			return out, UserError{fmt.Errorf("protocol %s is not served by GKE's L4 load balancers", pr)}
		}
	}
	if s.Mixed() {
		if err := mixedErr(c, s, m); err != nil {
			return out, UserError{err}
		}
	}
	if err := ipv6Err(c, s, m); err != nil {
		return out, UserError{err}
	}
	pl := buildPlan(c, nodes, s, m, proto)
	v4 := s.IPv4() || pl.rule6 == nil
	for _, g := range pl.groups {
		keep(g.rel)
		if err := r.ensureGroup(g); err != nil {
			return out, err
		}
	}
	keep(pl.hc.rel)
	if err := r.ensureSimple(pl.hc); err != nil {
		return out, err
	}
	keep(pl.backend.rel)
	if pl.backend.kind == "targetPool" {
		if err := r.ensurePool(pl.backend); err != nil {
			return out, err
		}
	} else if err := r.ensureSimple(pl.backend); err != nil {
		return out, err
	}
	if pl.annotations != nil {
		out.Annotations = map[string]string{}
		for k, v := range pl.annotations {
			out.Annotations[k] = v
		}
	}
	addRules := func(rules []res, suffix string) {
		for _, x := range rules {
			out.Rules = append(out.Rules, x.rel)
			if out.Annotations != nil {
				key := map[string]string{"TCP": "tcp", "UDP": "udp", "L3_DEFAULT": "l3"}[fmt.Sprint(x.body["IPProtocol"])]
				out.Annotations["service.kubernetes.io/"+key+"-forwarding-rule"+suffix] = last(x.rel)
			}
		}
	}
	var ip4, ip6 string
	// The GKE subsetting internal load balancer holds its IPv6 address
	// right after its IPv4 one, before any rule is made
	// (L4.EnsureInternalLoadBalancer, pkg/l4/resources/l4.go, ingress-gce
	// master 3b16d969d; #2542); its IPv4 hold is the rule's below, which
	// makes no other change first. The NetLB holds it as it makes the IPv6
	// rule (ensureIPv6ForwardingRule).
	var held6 *heldAddress
	if m == ModeILBSubsetting && s.IPv6() && pl.rule6 != nil && !v4 {
		h, err := r.hold6(c, s, m, pl.rule6("")[0])
		if err != nil {
			return out, err
		}
		defer h.release()
		held6 = h
	}
	if v4 {
		if SplitMixed(c, s) {
			ip, err := r.ensureSplit(c, s, pl, keep)
			if err != nil {
				return out, err
			}
			ip4 = ip
		} else {
			x := pl.rule("")[0]
			keep(x.rel)
			body := map[string]any{}
			for k, v := range x.body {
				body[k] = v
			}
			x.body = body
			var made bool
			if m != ModeNetLBTargetPool {
				// The address is held before the rule is made, and the
				// controller's reservation released after, in all cases
				// (address.Manager, #2510).
				ip, release, err := r.holdIPv4(c, s, m, x, &out)
				if err != nil {
					return out, err
				}
				defer release()
				if m == ModeILBSubsetting && s.IPv6() && pl.rule6 != nil {
					h, err := r.hold6(c, s, m, pl.rule6("")[0])
					if err != nil {
						return out, err
					}
					defer h.release()
					held6 = h
				}
				body["IPAddress"] = ip
				if m == ModeNetLBRBS {
					body["networkTier"], _ = netLBTier(s)
				}
			} else {
				// cloud-provider's static IP (#2516).
				ip, release, err := r.targetPoolIP(c, s, x)
				if err != nil {
					return out, err
				}
				defer func() { release(made) }()
				body["IPAddress"] = ip
				body["networkTier"], _ = targetPoolTier(s)
			}
			fr, wasMade, err := r.ensureRuleMade(x)
			made = wasMade
			if err != nil {
				return out, err
			}
			ip4 = strings.TrimSuffix(fmt.Sprint(fr["IPAddress"]), "/96")
		}
		addRules(pl.rule(ip4), "")
		for k, v := range pl.annotations4 {
			out.Annotations[k] = v
		}
	}
	if s.IPv6() && pl.rule6 != nil {
		// The IPv6 rule takes an ephemeral /96 of the subnet's IPv6
		// range, which its firewall rules name.
		x := pl.rule6("")[0]
		keep(x.rel)
		// Its address: IPv6ToUse's, held by the NetLB (#2516) and the
		// subsetting ILB (#2542, above).
		h := held6
		if h == nil {
			var err error
			if h, err = r.hold6(c, s, m, pl.rule6("")[0]); err != nil {
				return out, err
			}
			defer h.release()
		}
		if ip := h.ip; ip != "" {
			body := map[string]any{}
			for k, v := range x.body {
				body[k] = v
			}
			body["IPAddress"] = ip
			x.body = body
		}
		fr, err := r.ensureRule(x)
		if err != nil {
			return out, err
		}
		ip6 = strings.TrimSuffix(fmt.Sprint(fr["IPAddress"]), "/96")
		addRules(pl.rule6(ip6), "-ipv6")
		for k, v := range pl.annotations6 {
			out.Annotations[k] = v
		}
	}
	// The addresses in the Service's family order.
	for _, f := range s.Families {
		switch {
		case strings.EqualFold(f, "IPv4") && ip4 != "":
			out.IPs = append(out.IPs, ip4)
		case strings.EqualFold(f, "IPv6") && ip6 != "":
			out.IPs = append(out.IPs, ip6)
		}
	}
	if len(out.IPs) == 0 {
		out.IPs = []string{ip4}
	}
	out.IP = out.IPs[0]
	out.Rule = out.Rules[0]
	if m == ModeILBSubsetting || m == ModeNetLBRBS {
		// ingress-gce's L4 controllers parse the source ranges before
		// their nodes' firewall rules (ensureIPv4NodesFirewall, #2587);
		// cloud-provider's take an empty annotation as everything.
		if err := sourceRangesErr(s); err != nil {
			return out, err
		}
	}
	var fws []res
	if v4 {
		fws = pl.firewall(ip4)
	}
	if ip6 != "" {
		fws = append(fws, pl.firewall6(ip6)...)
	}
	for _, f := range fws {
		keep(f.rel)
		if err := r.ensureSimple(f); err != nil {
			return out, err
		}
	}
	return out, nil
}

// ensureSplit makes a split mixed-protocol Service's TCP and UDP
// forwarding rules on one address and returns it, as ingress-gce's
// HoldExternalIPv4 does (pkg/l4/address/hold.go and manager.go, read
// 2026-12-03): the rules' address when they have one, else spec's
// loadBalancerIP, else an address it reserves under the legacy name
// (aUID) and releases once both rules hold it, which leaves it to them.
func (r *Reconciler) ensureSplit(c Cluster, s Service, pl plan, keep func(string)) (string, error) {
	rules := pl.rule("")
	ip := s.IP
	if isIPv6(ip) {
		// HoldExternalIPv4's IPv4ToUse (#2518).
		return "", ipv6LoadBalancerIPError(ip)
	}
	if ip == "" {
		// Both rules on one address: the one they have, when they agree.
		var have []string
		for _, x := range rules {
			if o, err := r.call(http.MethodGet, x.rel, nil); err == nil {
				have = append(have, fmt.Sprint(o["IPAddress"]))
			}
		}
		if len(have) == len(rules) && have[0] == have[1] {
			ip = have[0]
		}
	}
	var reserved string
	if ip == "" {
		// The rules are made again on a reserved address.
		for _, x := range rules {
			if _, err := r.call(http.MethodDelete, x.rel, nil); err != nil && statusOf(err) != http.StatusNotFound {
				return "", fmt.Errorf("delete %s to make it again: %w", x.rel, err)
			}
		}
		reserved = "projects/" + c.Project + "/regions/" + c.Region + "/addresses/" + LegacyName(s.UID)
		// Kept until released, so a failed sync's reservation is deleted
		// with the Service's other leftovers.
		keep(reserved)
		a, err := r.call(http.MethodGet, reserved, nil)
		if statusOf(err) == http.StatusNotFound {
			if _, err := r.call(http.MethodPost, coll(reserved), map[string]any{"name": LegacyName(s.UID),
				"description": fmt.Sprintf(`{"kubernetes.io/service-name":"%s"}`, s.Key()), "addressType": "EXTERNAL",
				"networkTier": "PREMIUM"}); err != nil {
				return "", fmt.Errorf("reserve %s: %w", reserved, err)
			}
			a, err = r.call(http.MethodGet, reserved, nil)
		}
		if err != nil {
			return "", fmt.Errorf("get %s: %w", reserved, err)
		}
		ip = fmt.Sprint(a["address"])
	}
	for _, x := range pl.rule(ip) {
		keep(x.rel)
		if _, err := r.ensureRule(x); err != nil {
			return "", err
		}
	}
	if reserved != "" {
		if _, err := r.call(http.MethodDelete, reserved, nil); err != nil && statusOf(err) != http.StatusNotFound {
			return "", fmt.Errorf("release %s: %w", reserved, err)
		}
	}
	return ip, nil
}

// description is the JSON description GKE's controllers write.
func description(m map[string]string) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// buildPlan is the resources s needs on c.
func buildPlan(c Cluster, nodes []Node, s Service, m Mode, proto string) plan {
	p := "projects/" + c.Project
	region := p + "/regions/" + c.Region
	var ports []string
	var nums []int
	for _, x := range s.Ports {
		ports = append(ports, itoa(x.Port))
		nums = append(nums, x.Port)
	}
	sort.Ints(nums)
	portRange := itoa(nums[0]) + "-" + itoa(nums[len(nums)-1])
	// loadBalancerSourceRanges by family: each family's rule takes its
	// own, everything ("0.0.0.0/0", "::/0") without
	// (kubernetes-engine/docs/concepts/firewall-rules, read 2026-12-03).
	var sources, sources6 []string
	for _, r := range s.SourceRanges {
		if strings.Contains(r, ":") {
			sources6 = append(sources6, r)
		} else {
			sources = append(sources, r)
		}
	}
	if len(sources) == 0 {
		sources = []string{"0.0.0.0/0"}
	}
	if len(sources6) == 0 {
		sources6 = []string{"::/0"}
	}
	zones := map[string][]string{}
	for _, n := range nodes {
		zones[n.Zone] = append(zones[n.Zone], p+"/zones/"+n.Zone+"/instances/"+n.Name)
	}
	var zl []string
	for z := range zones {
		zl = append(zl, z)
	}
	sort.Strings(zl)
	affinity := "NONE"
	if s.ClientIP {
		affinity = "CLIENT_IP"
	}
	hcPort, hcPath := NodesHealthCheckPort, "/healthz"
	if s.Local && s.HealthCheckNodePort > 0 {
		hcPort = s.HealthCheckNodePort
	}
	fw := func(name string, b map[string]any) res {
		b["name"], b["network"], b["direction"] = name, c.Network, "INGRESS"
		b["targetTags"] = []any{c.NodeTag}
		return res{rel: p + "/global/firewalls/" + name, kind: "firewall", body: b}
	}
	allowed := func(pr string, ps []string) []any {
		l := make([]any, len(ps))
		for i, x := range ps {
			l[i] = x
		}
		return []any{map[string]any{"IPProtocol": strings.ToLower(pr), "ports": l}}
	}
	// The Service's ports by protocol: a mixed-protocol Service's rule
	// allows each protocol's own ports.
	svcAllowed := func() []any {
		if !s.Mixed() {
			return allowed(proto, ports)
		}
		var out []any
		for _, pr := range []string{"TCP", "UDP"} {
			var ps []string
			for _, x := range s.Ports {
				if portProto(x) == pr {
					ps = append(ps, itoa(x.Port))
				}
			}
			out = append(out, allowed(pr, ps)...)
		}
		return out
	}
	anys := func(l []string) []any {
		out := make([]any, len(l))
		for i, x := range l {
			out[i] = x
		}
		return out
	}
	frSub := c.Subnetwork
	if s.Subnet != "" {
		frSub = region + "/subnetworks/" + s.Subnet
	}
	var pl plan
	pl.mode = m
	switch m {
	case ModeILBSubsetting, ModeNetLBRBS:
		n := NewL4Namer(c.KubeSystemUID)
		name := n.Backend(s.Namespace, s.Name)
		shared := !s.Local
		desc := description(map[string]string{"networking.gke.io/service-name": s.Key(), "networking.gke.io/api-version": "ga"})
		sharedType := "XLB"
		if m == ModeILBSubsetting {
			sharedType = "ILB"
		}
		hcDesc := desc
		interval, unhealthy := 3, 2
		if shared {
			hcDesc = description(map[string]string{"networking.gke.io/api-version": "ga",
				"networking.gke.io/resource-description": "This resource is shared by all L4 " + sharedType + " Services using ExternalTrafficPolicy: Cluster."})
			interval, unhealthy = 8, 3
		}
		for _, z := range zl {
			pl.groups = append(pl.groups, res{rel: p + "/zones/" + z + "/networkEndpointGroups/" + name, kind: "neg", members: zones[z],
				body: map[string]any{"name": name, "networkEndpointType": "GCE_VM_IP", "network": c.Network, "subnetwork": c.Subnetwork,
					"description": desc}})
		}
		hcColl := p + "/global/healthChecks/"
		scheme := "INTERNAL"
		if m == ModeNetLBRBS {
			hcColl, scheme = region+"/healthChecks/", "EXTERNAL"
		}
		hcName := n.HealthCheck(s.Namespace, s.Name, shared)
		pl.hc = res{rel: hcColl + hcName, kind: "healthCheck", body: map[string]any{"name": hcName, "type": "HTTP", "description": hcDesc,
			"httpHealthCheck":  map[string]any{"port": float64(hcPort), "requestPath": hcPath},
			"checkIntervalSec": float64(interval), "timeoutSec": float64(1), "healthyThreshold": float64(1), "unhealthyThreshold": float64(unhealthy)}}
		var backends []any
		for _, g := range pl.groups {
			backends = append(backends, map[string]any{"group": g.rel, "balancingMode": "CONNECTION"})
		}
		bsProto := proto
		if proto == "L3_DEFAULT" {
			// "L3_DEFAULT forwarding rules can only reference a backend
			// service with protocol UNSPECIFIED"
			// (load-balancing/docs/internal/setting-up-ilb-multiple-protocols,
			// read 2026-12-02).
			bsProto = "UNSPECIFIED"
		}
		bs := map[string]any{"name": name, "description": desc, "protocol": bsProto, "loadBalancingScheme": scheme,
			"healthChecks": []any{pl.hc.rel}, "sessionAffinity": affinity, "backends": backends}
		if m == ModeILBSubsetting {
			bs["network"] = c.Network
		}
		pl.backend = res{rel: region + "/backendServices/" + name, kind: "backendService", body: bs}
		// One rule, or a split mixed-protocol Service's TCP and UDP ones
		// of their own ports, on the address ensureSplit holds, their
		// description naming it (MixedManagerNetLB's buildWanted).
		split := SplitMixed(c, s)
		protos := []string{proto}
		if split {
			protos = []string{"TCP", "UDP"}
		}
		pl.rule = func(ip string) []res {
			var out []res
			for _, pr := range protos {
				rp, rr := ports, portRange
				if split {
					rp = nil
					var nn []int
					for _, x := range s.Ports {
						if portProto(x) == pr {
							rp = append(rp, itoa(x.Port))
							nn = append(nn, x.Port)
						}
					}
					sort.Ints(nn)
					rr = itoa(nn[0]) + "-" + itoa(nn[len(nn)-1])
				}
				frName := n.ForwardingRule(s.Namespace, s.Name, pr)
				fdesc := desc
				if split {
					fdesc = description(map[string]string{"networking.gke.io/service-name": s.Key(), "networking.gke.io/service-ip": ip,
						"networking.gke.io/api-version": "ga"})
				}
				fr := map[string]any{"name": frName, "description": fdesc, "IPProtocol": pr, "loadBalancingScheme": scheme,
					"backendService": pl.backend.rel, "networkTier": "PREMIUM"}
				if m == ModeILBSubsetting {
					fr["network"], fr["subnetwork"] = c.Network, frSub
					if s.GlobalAccess {
						fr["allowGlobalAccess"] = true
					}
				}
				switch {
				case pr == "L3_DEFAULT":
					// An L3 forwarding rule takes every port ("forward
					// all traffic that arrive on the load balancer's
					// virtual IP",
					// kubernetes-engine/docs/how-to/mixed-protocol-lb).
					fr["allPorts"] = true
				case len(rp) <= 5:
					fr["ports"] = anys(rp)
				case m == ModeILBSubsetting:
					fr["allPorts"] = true
				default:
					fr["portRange"] = rr
				}
				switch {
				case s.IP != "":
					fr["IPAddress"] = s.IP
				case split && ip != "":
					fr["IPAddress"] = ip
				}
				out = append(out, res{rel: region + "/forwardingRules/" + frName, kind: "forwardingRule", body: fr})
			}
			return out
		}
		pl.annotations = map[string]string{"service.kubernetes.io/backend-service": name, "service.kubernetes.io/healthcheck": hcName}
		pl.annotations4 = map[string]string{"service.kubernetes.io/firewall-rule": name,
			"service.kubernetes.io/firewall-rule-for-hc": n.HealthCheckFirewall(s.Namespace, s.Name, shared)}
		pl.annotations6 = map[string]string{"service.kubernetes.io/firewall-rule-ipv6": n.IPv6Firewall(s.Namespace, s.Name),
			"service.kubernetes.io/firewall-rule-for-hc-ipv6": n.IPv6HealthCheckFirewall(s.Namespace, s.Name, shared)}
		if m == ModeNetLBRBS {
			// The NetLB sets its deny rules' annotations; the ILB does
			// not (pkg/l4/resources/l4netlb.go and l4.go, read
			// 2026-12-03).
			pl.annotations4["service.kubernetes.io/firewall-rule-deny"] = n.FirewallDeny(s.Namespace, s.Name)
			pl.annotations6["service.kubernetes.io/firewall-rule-deny-ipv6"] = n.IPv6FirewallDeny(s.Namespace, s.Name)
		}
		// The IPv6 forwarding rule (#2426): the Service's protocol and
		// ports, ipVersion IPV6, on an ephemeral /96 of the subnet's
		// IPv6 range (internal for the ILB, external for the NetLB), as
		// ingress-gce's forwarding_rules_ipv6.go makes it
		// (kubernetes/ingress-gce pkg/l4/forwardingrules, read
		// 2026-12-03); its address is IPv6ToUse's (holdIPv6), never
		// spec.loadBalancerIP (#2518).
		pl.rule6 = func(ip string) []res {
			frName := n.IPv6ForwardingRule(s.Namespace, s.Name, proto)
			fr := map[string]any{"name": frName, "description": desc, "IPProtocol": proto, "loadBalancingScheme": scheme,
				"backendService": pl.backend.rel, "networkTier": "PREMIUM", "ipVersion": "IPV6", "subnetwork": frSub}
			if m == ModeILBSubsetting {
				fr["network"] = c.Network
				if s.GlobalAccess {
					fr["allowGlobalAccess"] = true
				}
			}
			switch {
			case proto == "L3_DEFAULT":
				fr["allPorts"] = true
			case len(ports) <= 5:
				fr["ports"] = anys(ports)
			case m == ModeILBSubsetting:
				fr["allPorts"] = true
			default:
				fr["portRange"] = portRange
			}
			return []res{{rel: region + "/forwardingRules/" + frName, kind: "forwardingRule", body: fr}}
		}
		pl.firewall6 = func(ip string) []res {
			fdesc := description(map[string]string{"networking.gke.io/service-name": s.Key(), "networking.gke.io/service-ip": ip,
				"networking.gke.io/api-version": "ga"})
			// The rules' target is the address's /96
			// (kubernetes-engine/docs/concepts/firewall-rules: "LoadBalancer
			// virtual IP address/96 range").
			dst := []any{ip + "/96"}
			hcRanges := []any{ExternalIPv6HealthCheckRange}
			switch {
			case shared:
				// One rule for both load balancers' shared health checks
				// (UNVERIFIED, re-read 2026-12-03 for #2481 in
				// kubernetes-engine/docs/concepts/firewall-rules and
				// .../service-load-balancer: Google lists no IPv6 health
				// check rule, its health check rows name IPv4 ranges only;
				// this takes both IPv6 probe ranges).
				hcRanges = []any{ExternalIPv6HealthCheckRange, InternalIPv6HealthCheckRange}
			case m == ModeILBSubsetting:
				hcRanges = []any{InternalIPv6HealthCheckRange}
			}
			hb := map[string]any{"description": hcDesc, "priority": float64(999), "sourceRanges": hcRanges,
				"allowed": allowed("tcp", []string{itoa(hcPort)})}
			if !shared {
				hb["destinationRanges"] = dst
			} else {
				hb["description"] = description(map[string]string{"networking.gke.io/api-version": "ga",
					"networking.gke.io/resource-description": "This resource is shared by all L4 Services using ExternalTrafficPolicy: Cluster."})
			}
			return []res{
				fw(n.IPv6Firewall(s.Namespace, s.Name), map[string]any{"description": fdesc, "priority": float64(999), "sourceRanges": anys(sources6),
					"destinationRanges": dst, "allowed": svcAllowed()}),
				fw(n.IPv6FirewallDeny(s.Namespace, s.Name), map[string]any{"description": fdesc, "priority": float64(1000),
					"sourceRanges": []any{"::/0"}, "destinationRanges": dst, "denied": []any{map[string]any{"IPProtocol": "all"}}}),
				fw(n.IPv6HealthCheckFirewall(s.Namespace, s.Name, shared), hb),
			}
		}
		pl.firewall = func(ip string) []res {
			fdesc := description(map[string]string{"networking.gke.io/service-name": s.Key(), "networking.gke.io/service-ip": ip,
				"networking.gke.io/api-version": "ga"})
			out := []res{
				fw(name, map[string]any{"description": fdesc, "priority": float64(999), "sourceRanges": anys(sources),
					"destinationRanges": []any{ip}, "allowed": svcAllowed()}),
				fw(n.FirewallDeny(s.Namespace, s.Name), map[string]any{"description": fdesc, "priority": float64(1000),
					"sourceRanges": []any{"0.0.0.0/0"}, "destinationRanges": []any{ip}, "denied": []any{map[string]any{"IPProtocol": "all"}}}),
			}
			hb := map[string]any{"description": hcDesc, "priority": float64(999), "sourceRanges": anys(HealthCheckRanges),
				"allowed": allowed("tcp", []string{itoa(hcPort)})}
			if !shared {
				hb["destinationRanges"] = []any{ip}
			} else {
				// One rule for the internal and the external load
				// balancers' shared health checks (one name), so its
				// description names neither.
				hb["description"] = description(map[string]string{"networking.gke.io/api-version": "ga",
					"networking.gke.io/resource-description": "This resource is shared by all L4 Services using ExternalTrafficPolicy: Cluster."})
			}
			return append(out, fw(n.HealthCheckFirewall(s.Namespace, s.Name, shared), hb))
		}
	case ModeILBLegacy:
		lb := LegacyName(s.UID)
		shared := !s.Local
		ig := LegacyInstanceGroup(c.ClusterID)
		for _, z := range zl {
			pl.groups = append(pl.groups, res{rel: p + "/zones/" + z + "/instanceGroups/" + ig, kind: "ig", members: zones[z],
				body: map[string]any{"name": ig, "network": c.Network}})
		}
		hcName, hcDesc := lb, description(map[string]string{"kubernetes.io/service-name": s.Key()})
		if shared {
			hcName, hcDesc = LegacyNodesHealthCheck(c.ClusterID), ""
		}
		pl.hc = res{rel: p + "/global/healthChecks/" + hcName, kind: "healthCheck", body: map[string]any{"name": hcName, "type": "HTTP",
			"description": hcDesc, "httpHealthCheck": map[string]any{"port": float64(hcPort), "requestPath": hcPath},
			"checkIntervalSec": float64(8), "timeoutSec": float64(1), "healthyThreshold": float64(1), "unhealthyThreshold": float64(3)}}
		var backends []any
		for _, g := range pl.groups {
			backends = append(backends, map[string]any{"group": g.rel})
		}
		desc := description(map[string]string{"kubernetes.io/service-name": s.Key()})
		pl.backend = res{rel: region + "/backendServices/" + lb, kind: "backendService", body: map[string]any{"name": lb, "description": desc,
			"protocol": proto, "loadBalancingScheme": "INTERNAL", "network": c.Network, "healthChecks": []any{pl.hc.rel},
			"sessionAffinity": affinity, "backends": backends}}
		fr := map[string]any{"name": lb, "description": desc, "IPProtocol": proto, "loadBalancingScheme": "INTERNAL",
			"backendService": pl.backend.rel, "network": c.Network, "subnetwork": frSub, "networkTier": "PREMIUM"}
		if len(ports) <= 5 {
			fr["ports"] = anys(ports)
		} else {
			fr["allPorts"] = true
		}
		if s.GlobalAccess {
			fr["allowGlobalAccess"] = true
		}
		if s.IP != "" {
			fr["IPAddress"] = s.IP
		}
		pl.rule = func(string) []res {
			return []res{{rel: region + "/forwardingRules/" + lb, kind: "forwardingRule", body: fr}}
		}
		pl.firewall = func(ip string) []res {
			fdesc := fmt.Sprintf(`{"kubernetes.io/service-name":"%s", "kubernetes.io/service-ip":"%s"}`, s.Key(), ip)
			return []res{
				fw(LegacyFirewall(lb), map[string]any{"description": fdesc, "priority": float64(1000), "sourceRanges": anys(sources),
					"destinationRanges": []any{ip}, "allowed": allowed(proto, ports)}),
				fw(LegacyInternalHealthCheckFirewall(c.ClusterID, lb, shared), map[string]any{"priority": float64(1000),
					"sourceRanges": anys(HealthCheckRanges), "allowed": allowed("tcp", []string{itoa(hcPort)})}),
			}
		}
	default: // ModeNetLBTargetPool
		lb := LegacyName(s.UID)
		shared := !s.Local
		hcName, hcDesc := lb, description(map[string]string{"kubernetes.io/service-name": lb})
		if shared {
			hcName, hcDesc = LegacyNodesHealthCheck(c.ClusterID), description(map[string]string{"kubernetes.io/service-name": LegacyNodesHealthCheck(c.ClusterID)})
		}
		pl.hc = res{rel: p + "/global/httpHealthChecks/" + hcName, kind: "httpHealthCheck", body: map[string]any{"name": hcName,
			"description": hcDesc, "port": float64(hcPort), "requestPath": hcPath,
			"checkIntervalSec": float64(8), "timeoutSec": float64(1), "healthyThreshold": float64(1), "unhealthyThreshold": float64(3)}}
		var members []string
		for _, z := range zl {
			members = append(members, zones[z]...)
		}
		desc := description(map[string]string{"kubernetes.io/service-name": s.Key()})
		pl.backend = res{rel: region + "/targetPools/" + lb, kind: "targetPool", members: members, body: map[string]any{"name": lb,
			"description": desc, "sessionAffinity": affinity, "healthChecks": []any{pl.hc.rel}}}
		fr := map[string]any{"name": lb, "description": desc, "IPProtocol": proto, "portRange": portRange,
			"target": pl.backend.rel, "networkTier": "PREMIUM"}
		if s.IP != "" {
			fr["IPAddress"] = s.IP
		}
		pl.rule = func(string) []res {
			return []res{{rel: region + "/forwardingRules/" + lb, kind: "forwardingRule", body: fr}}
		}
		pl.firewall = func(ip string) []res {
			fdesc := fmt.Sprintf(`{"kubernetes.io/service-name":"%s", "kubernetes.io/service-ip":"%s"}`, s.Key(), ip)
			hb := map[string]any{"description": fdesc, "priority": float64(999), "sourceRanges": anys(HealthCheckRanges),
				"allowed": allowed("tcp", []string{itoa(hcPort)})}
			if shared {
				hb["description"] = fmt.Sprintf(`{"kubernetes.io/cluster-id":"%s"}`, c.ClusterID)
			} else {
				hb["destinationRanges"] = []any{ip}
			}
			return []res{
				fw(LegacyFirewall(lb), map[string]any{"description": fdesc, "priority": float64(999), "sourceRanges": anys(sources),
					"destinationRanges": []any{ip}, "allowed": allowed(proto, ports)}),
				fw(LegacyFirewallDeny(lb), map[string]any{"description": fdesc, "priority": float64(1000), "sourceRanges": []any{"0.0.0.0/0"},
					"destinationRanges": []any{ip}, "denied": []any{map[string]any{"IPProtocol": "all"}}}),
				fw(LegacyExternalHealthCheckFirewall(c.ClusterID, hcName, shared), hb),
			}
		}
	}
	return pl
}

// differs is whether any field of want differs in have: what the API
// adds (defaults, output fields) is not a difference, so objects compare
// by want's own fields, lists element by element, and numbers and links
// as the API renders them (links as relative names).
func differs(want, have map[string]any) bool {
	for k, v := range want {
		if k == "name" {
			continue
		}
		if !subset(norm(v), norm(have[k])) {
			return true
		}
	}
	return false
}

// subset is whether have holds want: an object's fields want has, a list
// of as many elements each holding want's, any other value equal.
func subset(want, have any) bool {
	switch w := want.(type) {
	case map[string]any:
		h, ok := have.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range w {
			if !subset(v, norm(h[k])) {
				return false
			}
		}
		return true
	case []any:
		h, ok := have.([]any)
		if !ok || len(h) != len(w) {
			return false
		}
		for i := range w {
			if !subset(w[i], norm(h[i])) {
				return false
			}
		}
		return true
	case string:
		hs, _ := have.(string)
		return relOf(w) == relOf(hs)
	}
	return reflect.DeepEqual(want, have)
}

func norm(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// relOf is a link's relative name (projects/...), any other string as it
// is.
func relOf(s string) string {
	if i := strings.Index(s, "/projects/"); i >= 0 && strings.HasPrefix(s, "http") {
		return s[i+1:]
	}
	return s
}

// ensureSimple makes a firewall rule, health check or backend service, or
// patches it where it differs.
func (r *Reconciler) ensureSimple(x res) error {
	have, err := r.call(http.MethodGet, x.rel, nil)
	switch {
	case statusOf(err) == http.StatusNotFound:
		_, err = r.call(http.MethodPost, coll(x.rel), x.body)
		if err != nil {
			return fmt.Errorf("create %s: %w", x.rel, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get %s: %w", x.rel, err)
	}
	if !differs(x.body, have) {
		return nil
	}
	if _, err := r.call(http.MethodPatch, x.rel, x.body); err != nil {
		return fmt.Errorf("patch %s: %w", x.rel, err)
	}
	return nil
}

// ensureGroup makes a network endpoint group or an instance group and
// keeps its members the nodes of its zone.
func (r *Reconciler) ensureGroup(x res) error {
	if _, err := r.call(http.MethodGet, x.rel, nil); statusOf(err) == http.StatusNotFound {
		if _, err := r.call(http.MethodPost, coll(x.rel), x.body); err != nil {
			return fmt.Errorf("create %s: %w", x.rel, err)
		}
	} else if err != nil {
		return fmt.Errorf("get %s: %w", x.rel, err)
	}
	have := map[string]bool{}
	if x.kind == "neg" {
		out, err := r.call(http.MethodPost, x.rel+"/listNetworkEndpoints", nil)
		if err != nil {
			return fmt.Errorf("list %s: %w", x.rel, err)
		}
		for _, it := range items(out) {
			ep, _ := it["networkEndpoint"].(map[string]any)
			if n, _ := ep["instance"].(string); n != "" {
				have[last(n)] = true
			}
		}
	} else {
		out, err := r.call(http.MethodPost, x.rel+"/listInstances", nil)
		if err != nil {
			return fmt.Errorf("list %s: %w", x.rel, err)
		}
		for _, it := range items(out) {
			if n, _ := it["instance"].(string); n != "" {
				have[last(n)] = true
			}
		}
	}
	wantN := map[string]bool{}
	var add, del []any
	for _, m := range x.members {
		wantN[last(m)] = true
		if !have[last(m)] {
			if x.kind == "neg" {
				add = append(add, map[string]any{"instance": last(m)})
			} else {
				add = append(add, map[string]any{"instance": relOnly(m)})
			}
		}
	}
	for n := range have {
		if !wantN[n] {
			if x.kind == "neg" {
				del = append(del, map[string]any{"instance": n})
			} else {
				del = append(del, map[string]any{"instance": coll(coll(x.rel)) + "/instances/" + n})
			}
		}
	}
	if x.kind == "neg" {
		if len(add) > 0 {
			if _, err := r.call(http.MethodPost, x.rel+"/attachNetworkEndpoints", map[string]any{"networkEndpoints": add}); err != nil {
				return fmt.Errorf("attach to %s: %w", x.rel, err)
			}
		}
		if len(del) > 0 {
			if _, err := r.call(http.MethodPost, x.rel+"/detachNetworkEndpoints", map[string]any{"networkEndpoints": del}); err != nil {
				return fmt.Errorf("detach from %s: %w", x.rel, err)
			}
		}
		return nil
	}
	if len(add) > 0 {
		if _, err := r.call(http.MethodPost, x.rel+"/addInstances", map[string]any{"instances": add}); err != nil {
			return fmt.Errorf("add to %s: %w", x.rel, err)
		}
	}
	if len(del) > 0 {
		if _, err := r.call(http.MethodPost, x.rel+"/removeInstances", map[string]any{"instances": del}); err != nil {
			return fmt.Errorf("remove from %s: %w", x.rel, err)
		}
	}
	return nil
}

func relOnly(s string) string { return s }

// items are a list's or listInstances' items.
func items(out map[string]any) []map[string]any {
	l, _ := out["items"].([]any)
	var r []map[string]any
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			r = append(r, m)
		}
	}
	return r
}

// ensurePool makes a target pool and keeps its instances and health
// check.
func (r *Reconciler) ensurePool(x res) error {
	have, err := r.call(http.MethodGet, x.rel, nil)
	if statusOf(err) == http.StatusNotFound {
		b := map[string]any{}
		for k, v := range x.body {
			b[k] = v
		}
		var insts []any
		for _, m := range x.members {
			insts = append(insts, m)
		}
		b["instances"] = insts
		if _, err := r.call(http.MethodPost, coll(x.rel), b); err != nil {
			return fmt.Errorf("create %s: %w", x.rel, err)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("get %s: %w", x.rel, err)
	}
	cur := map[string]bool{}
	if l, ok := have["instances"].([]any); ok {
		for _, e := range l {
			if s, ok := e.(string); ok {
				cur[relOf(s)] = true
			}
		}
	}
	wantM := map[string]bool{}
	var add, del []any
	for _, m := range x.members {
		wantM[m] = true
		if !cur[m] {
			add = append(add, map[string]any{"instance": m})
		}
	}
	for m := range cur {
		if !wantM[m] {
			del = append(del, map[string]any{"instance": m})
		}
	}
	if len(add) > 0 {
		if _, err := r.call(http.MethodPost, x.rel+"/addInstance", map[string]any{"instances": add}); err != nil {
			return fmt.Errorf("add to %s: %w", x.rel, err)
		}
	}
	if len(del) > 0 {
		if _, err := r.call(http.MethodPost, x.rel+"/removeInstance", map[string]any{"instances": del}); err != nil {
			return fmt.Errorf("remove from %s: %w", x.rel, err)
		}
	}
	if !subset(norm(x.body["healthChecks"]), norm(have["healthChecks"])) {
		if old, ok := have["healthChecks"].([]any); ok && len(old) > 0 {
			var l []any
			for _, h := range old {
				l = append(l, map[string]any{"healthCheck": relOf(fmt.Sprint(h))})
			}
			if _, err := r.call(http.MethodPost, x.rel+"/removeHealthCheck", map[string]any{"healthChecks": l}); err != nil {
				return fmt.Errorf("remove the health check of %s: %w", x.rel, err)
			}
		}
		var l []any
		for _, h := range x.body["healthChecks"].([]any) {
			l = append(l, map[string]any{"healthCheck": h})
		}
		if _, err := r.call(http.MethodPost, x.rel+"/addHealthCheck", map[string]any{"healthChecks": l}); err != nil {
			return fmt.Errorf("add the health check of %s: %w", x.rel, err)
		}
	}
	return nil
}

// ensureRule makes a forwarding rule, or makes it again where its
// address, ports, protocol or backend differ, and returns it.
func (r *Reconciler) ensureRule(x res) (map[string]any, error) {
	fr, _, err := r.ensureRuleMade(x)
	return fr, err
}

// ensureRuleMade is ensureRule, and whether it made the rule.
func (r *Reconciler) ensureRuleMade(x res) (map[string]any, bool, error) {
	have, err := r.call(http.MethodGet, x.rel, nil)
	switch {
	case statusOf(err) == http.StatusNotFound:
	case err != nil:
		return nil, false, fmt.Errorf("get %s: %w", x.rel, err)
	default:
		cmp := map[string]any{}
		for _, k := range []string{"IPProtocol", "portRange", "ports", "allPorts", "target", "backendService", "allowGlobalAccess", "IPAddress"} {
			if v, ok := x.body[k]; ok {
				cmp[k] = v
			}
		}
		if ip, ok := cmp["IPAddress"].(string); ok {
			// An IPv6 rule's address is its /96.
			if h := str(have, "IPAddress"); strings.HasSuffix(h, "/96") && !strings.Contains(ip, "/") {
				cmp["IPAddress"] = ip + "/96"
			}
		}
		if !differs(cmp, have) {
			return have, false, nil
		}
		if _, err := r.call(http.MethodDelete, x.rel, nil); err != nil && statusOf(err) != http.StatusNotFound {
			return nil, false, fmt.Errorf("delete %s to make it again: %w", x.rel, err)
		}
	}
	if _, err := r.call(http.MethodPost, coll(x.rel), x.body); err != nil {
		return nil, false, &ruleInsertError{rel: x.rel, body: x.body, err: err}
	}
	fr, err := r.call(http.MethodGet, x.rel, nil)
	return fr, true, err
}
