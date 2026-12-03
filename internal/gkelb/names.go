package gkelb

import (
	"crypto/sha256"
	"strconv"
	"strings"
)

// The names GKE's load balancer controllers give a LoadBalancer Service's
// Compute Engine resources, which kubernetes-engine/docs/concepts/firewall-rules
// (read 2026-12-02) lists for the firewall rules and which the
// controllers' published sources define for the rest:
//
//   - GKE subsetting's internal load balancers and the backend service
//     based external ones (the L4 namer of kubernetes/ingress-gce,
//     pkg/utils/namer/l4_namer.go): k8s2-UID-NAMESPACE-NAME-HASH for the
//     backend service, the network endpoint groups, the firewall rule and
//     a Local Service's health check, k8s2-PROTO-UID-NAMESPACE-NAME-HASH
//     for the forwarding rule, k8s2-UID-l4-shared-hc for the health check
//     Cluster Services share, -fw for a health check's firewall rule and
//     -deny for the deny rule; UID is eight characters of a hash of the
//     kube-system namespace's UID, HASH eight of UID, namespace and name;
//   - the target pool based external load balancers and the internal ones
//     without subsetting (kubernetes/cloud-provider-gcp,
//     providers/gce/gce_loadbalancer_naming.go): "a" and the Service's UID
//     without dashes, 32 characters, for the forwarding rule, target pool,
//     backend service and a Local Service's health check, k8s-fw- before
//     it for the firewall rule, k8s-CLUSTER-ID-node for the shared health
//     check, k8s-ig--CLUSTER-ID for the nodes' instance groups.

// contentHash is ingress-gce's common.ContentHash: n characters of
// [0-9a-z], each a byte of the string's SHA-256 modulo 36.
func contentHash(s string, n int) string {
	const chars = "0123456789abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(s))
	var b strings.Builder
	for i := 0; i < n && i < len(sum); i++ {
		b.WriteByte(chars[int(sum[i])%len(chars)])
	}
	return b.String()
}

// trimFieldsEvenly is ingress-gce's TrimFieldsEvenly: the fields cut to
// at most max characters in all, the longer ones more.
func trimFieldsEvenly(max int, fields ...string) []string {
	if max <= 0 {
		return fields
	}
	total := 0
	for _, s := range fields {
		total += len(s)
	}
	if total <= max {
		return fields
	}
	excess := total - max
	remaining := max
	lengths := make([]int, len(fields))
	for i, s := range fields {
		l := len(s) - len(s)*excess/total - 1
		lengths[i] = l
		remaining -= l
	}
	for i := 0; i < remaining; i++ {
		lengths[i]++
	}
	out := make([]string, len(fields))
	for i, l := range lengths {
		out[i] = fields[i][:l]
	}
	return out
}

// maximumL4CombinedLength is how long namespace and name may be together
// in an L4 name: 63 less k8s2 (4), four dashes, the UID (8) and the hash
// (8).
const maximumL4CombinedLength = 39

// L4Namer names GKE subsetting's and the backend service based load
// balancers' resources.
type L4Namer struct {
	uid string // eight characters of the kube-system UID's hash
}

// NewL4Namer is the namer of the cluster whose kube-system namespace has
// the UID kubeSystemUID.
func NewL4Namer(kubeSystemUID string) L4Namer {
	return L4Namer{uid: contentHash(kubeSystemUID, 8)}
}

// ClusterUID is the eight characters every name of the cluster has.
func (n L4Namer) ClusterUID() string { return n.uid }

func (n L4Namer) hash(namespace, name string) string {
	return contentHash(strings.Join([]string{n.uid, namespace, name}, ";"), 8)
}

func trimmed(namespace, name string, max int) string {
	return strings.Join(trimFieldsEvenly(max, namespace, name), "-")
}

// Backend is the backend service's, the network endpoint groups', the
// firewall rule's and a Local Service's health check's name.
func (n L4Namer) Backend(namespace, name string) string {
	return strings.Join([]string{"k8s2", n.uid, trimmed(namespace, name, maximumL4CombinedLength), n.hash(namespace, name)}, "-")
}

// ForwardingRule is the forwarding rule's name for protocol (TCP, UDP).
func (n L4Namer) ForwardingRule(namespace, name, protocol string) string {
	protocol = strings.ToLower(protocol)
	if protocol == "l3_default" {
		protocol = "l3"
	}
	return strings.Join([]string{"k8s2", protocol, n.uid, trimmed(namespace, name, maximumL4CombinedLength-len(protocol)-1),
		n.hash(namespace, name)}, "-")
}

// firewallV21 is ingress-gce's L4FirewallV21: the backend's name with a
// suffix, the namespace and name trimmed to keep it within 63.
func (n L4Namer) firewallV21(namespace, name, suffix string) string {
	h := n.hash(namespace, name)
	used := 4 + 1 + len(n.uid) + 1 + len(h) + 1 + 1
	if suffix != "" {
		used += len(suffix) + 1
	}
	parts := []string{"k8s2", n.uid, trimmed(namespace, name, 63-used), h}
	if suffix != "" {
		parts = append(parts, suffix)
	}
	return strings.Join(parts, "-")
}

// FirewallDeny is the deny rule's name.
func (n L4Namer) FirewallDeny(namespace, name string) string {
	return n.firewallV21(namespace, name, "deny")
}

// HealthCheck is the health check's name: shared by a cluster's Cluster
// Services, or the Service's own.
func (n L4Namer) HealthCheck(namespace, name string, shared bool) string {
	if shared {
		return "k8s2-" + n.uid + "-l4-shared-hc"
	}
	return n.Backend(namespace, name)
}

// HealthCheckFirewall is the health check's firewall rule's name.
func (n L4Namer) HealthCheckFirewall(namespace, name string, shared bool) string {
	if shared {
		return "k8s2-" + n.uid + "-l4-shared-hc-fw"
	}
	return suffixed(n.Backend(namespace, name), "-fw")
}

// suffixed is name with suffix, name cut to keep the whole within 63.
func suffixed(name, suffix string) string {
	if max := 63 - len(suffix); len(name) > max {
		name = name[:max]
	}
	return name + suffix
}

// LegacyName is cloud-provider's load balancer name for a Service of UID
// uid: "a" and the UID without dashes, at most 32 characters.
func LegacyName(uid string) string {
	n := "a" + strings.ReplaceAll(uid, "-", "")
	if len(n) > 32 {
		n = n[:32]
	}
	return n
}

// LegacyNodesHealthCheck is the health check Cluster Services share.
func LegacyNodesHealthCheck(clusterID string) string { return "k8s-" + clusterID + "-node" }

// LegacyFirewall is a Service's firewall rule; LegacyFirewallDeny its
// deny rule.
func LegacyFirewall(lb string) string     { return "k8s-fw-" + lb }
func LegacyFirewallDeny(lb string) string { return "k8s-fw-" + lb + "-deny" }

// LegacyExternalHealthCheckFirewall is a target pool load balancer's
// health check's firewall rule: k8s-CLUSTER-ID-node-http-hc for the
// shared one, k8s-NAME-http-hc for a Service's own.
func LegacyExternalHealthCheckFirewall(clusterID, hc string, shared bool) string {
	if shared {
		return LegacyNodesHealthCheck(clusterID) + "-http-hc"
	}
	return "k8s-" + hc + "-http-hc"
}

// LegacyInternalHealthCheckFirewall is an internal load balancer's (no
// subsetting) health check's firewall rule: k8s-CLUSTER-ID-node-hc, or
// the load balancer's name and -hc.
func LegacyInternalHealthCheckFirewall(clusterID, lb string, shared bool) string {
	if shared {
		return "k8s-" + clusterID + "-node-hc"
	}
	return lb + "-hc"
}

// LegacyInstanceGroup is the nodes' unmanaged instance group in each zone.
func LegacyInstanceGroup(clusterID string) string { return "k8s-ig--" + clusterID }

// itoa is strconv.Itoa.
func itoa(i int) string { return strconv.Itoa(i) }

// The IPv6 resources' names (#2426): ingress-gce's L4 namer adds -ipv6
// to the IPv4 resource's name, cut to keep the whole within 63
// (pkg/utils/namer/l4_namer.go's L4IPv6ForwardingRule, L4IPv6Firewall
// and L4IPv6HealthCheckFirewall); the deny rule is the allow rule's name
// with -deny-ipv6 (kubernetes-engine/docs/concepts/firewall-rules, read
// 2026-12-03: k8s2-[cluster-id]-[namespace]-[service-name]-[suffixhash]-ipv6
// and ...-deny-ipv6).

// IPv6ForwardingRule is the IPv6 forwarding rule's name for protocol.
func (n L4Namer) IPv6ForwardingRule(namespace, name, protocol string) string {
	return suffixed(n.ForwardingRule(namespace, name, protocol), "-ipv6")
}

// IPv6Firewall is the IPv6 allow rule's name.
func (n L4Namer) IPv6Firewall(namespace, name string) string {
	return suffixed(n.Backend(namespace, name), "-ipv6")
}

// IPv6FirewallDeny is the IPv6 deny rule's name.
func (n L4Namer) IPv6FirewallDeny(namespace, name string) string {
	return n.firewallV21(namespace, name, "deny-ipv6")
}

// IPv6HealthCheckFirewall is the health check's IPv6 firewall rule's
// name.
func (n L4Namer) IPv6HealthCheckFirewall(namespace, name string, shared bool) string {
	return suffixed(n.HealthCheckFirewall(namespace, name, shared), "-ipv6")
}
