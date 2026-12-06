package gke

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"sigs.k8s.io/yaml"
)

// The IP masquerade agent's configuration (#2444). GKE's nodes keep a
// pod's address on packets to the non-masquerade destinations and change
// it to the node's address for every other destination
// (kubernetes-engine/docs/concepts/ip-masquerade-agent, read 2026-12-05).
// The ip-masq-agent DaemonSet reads the ConfigMap ip-masq-agent in
// kube-system, whose key config holds
//
//	nonMasqueradeCIDRs:
//	  - CIDR_1
//	masqLinkLocal: false
//	resyncInterval: 60s
//
// (kubernetes-engine/docs/how-to/ip-masquerade-agent, read 2026-12-05):
// "A custom nonMasqueradeCIDRs list always overrides the default
// non-masquerade destinations", masqLinkLocal is false when it is not
// present, so link-local destinations (169.254.0.0/16) keep the pod's
// address, and each agent reads the ConfigMap again every resyncInterval
// (60 seconds by default, in s or ms). With no ConfigMap, or one without
// a nonMasqueradeCIDRs list, the defaults apply.
//
// The DaemonSet is what reads the ConfigMap: GKE deploys it in a Standard
// cluster that does not use GKE Dataplane V2 and enforces network policy
// (or whose pod range is outside 10.0.0.0/8, which no cluster's is here),
// and a user may deploy it ("For the ip-masq-agent DaemonSet to be
// effective, you must also specify the nonMasqueradeCIDRs list"); without
// it, GKE's default SNAT uses the default destinations whatever a
// ConfigMap says. cmd/cloudburrow/computegkenodes.go honours the
// ConfigMap when the DaemonSet exists in kube-system or GKE would deploy
// it (MasqAgentAuto). Autopilot's EgressNATPolicy is not served.
//
// How the config is read follows the upstream agent
// (github.com/kubernetes-sigs/ip-masq-agent, cmd/ip-masq-agent, which
// GKE's image v2.12.6-gke.15 is a build of): the YAML is decoded over the
// defaults, so a field left out keeps its default and an empty list is
// empty (every destination but link-local masqueraded); more than 64
// CIDRs, or one that is not a network address, refuses the whole config,
// and the agent keeps the configuration it had. That GKE's build does
// the same is UNVERIFIED (re-read 2026-12-05: Google documents neither an empty
// list nor the validation, only that the CIDRs are "in CIDR format").

// The ConfigMap's namespace, name and key.
const (
	IPMasqAgentNamespace = "kube-system"
	IPMasqAgentName      = "ip-masq-agent"
	IPMasqAgentKey       = "config"
)

// DefaultNonMasqueradeCIDRs are the default non-masquerade destinations
// (kubernetes-engine/docs/concepts/ip-masquerade-agent, read 2026-12-05).
var DefaultNonMasqueradeCIDRs = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "192.0.0.0/24",
	"192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4"}

// LinkLocalCIDR is the link-local range masqLinkLocal decides.
const LinkLocalCIDR = "169.254.0.0/16"

// DefaultMasqResync is resyncInterval's default.
const DefaultMasqResync = 60 * time.Second

// maxNonMasqueradeCIDRs is the upstream agent's limit.
const maxNonMasqueradeCIDRs = 64

// MasqConfig is the agent's configuration.
type MasqConfig struct {
	NonMasqueradeCIDRs []string     `json:"nonMasqueradeCIDRs"`
	MasqLinkLocal      bool         `json:"masqLinkLocal"`
	ResyncInterval     masqDuration `json:"resyncInterval"`
}

// masqDuration is resyncInterval: a duration ("60s", "500ms"), or a bare
// number of seconds, which the how-to's "SYNC_INTERVALUNIT_OF_TIME ...
// defaults to s" reads as (UNVERIFIED, re-read 2026-12-05: the upstream agent
// refuses a number without a unit).
type masqDuration time.Duration

func (d *masqDuration) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		*d = masqDuration(time.Duration(n * float64(time.Second)))
		return nil
	}
	t, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("resyncInterval %q: %w", s, err)
	}
	*d = masqDuration(t)
	return nil
}

// Resync is the interval the ConfigMap is read again at.
func (c MasqConfig) Resync() time.Duration {
	if c.ResyncInterval <= 0 {
		return DefaultMasqResync
	}
	return time.Duration(c.ResyncInterval)
}

// DefaultMasqConfig is the configuration without a ConfigMap.
func DefaultMasqConfig() MasqConfig {
	return MasqConfig{NonMasqueradeCIDRs: append([]string(nil), DefaultNonMasqueradeCIDRs...), ResyncInterval: masqDuration(DefaultMasqResync)}
}

// ParseMasqConfig is the ConfigMap's config key's configuration, decoded
// over the defaults and checked as the upstream agent checks it.
func ParseMasqConfig(data string) (MasqConfig, error) {
	c := DefaultMasqConfig()
	if err := yaml.Unmarshal([]byte(data), &c); err != nil {
		return MasqConfig{}, err
	}
	if n := len(c.NonMasqueradeCIDRs); n > maxNonMasqueradeCIDRs {
		return MasqConfig{}, fmt.Errorf("the agent accepts up to %d CIDRs (excluding link-local), got %d", maxNonMasqueradeCIDRs, n)
	}
	for _, s := range c.NonMasqueradeCIDRs {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			return MasqConfig{}, err
		}
		if !ip.Equal(n.IP) {
			return MasqConfig{}, fmt.Errorf("CIDR %q is not a network address (%s)", s, n)
		}
	}
	return c, nil
}

// IPv4Destinations are the IPv4 destinations a pod keeps its address to:
// the non-masquerade CIDRs and, unless masqLinkLocal, link-local. The
// nodes masquerade IPv4 only (an IPv6 pod address is kept, as GKE's
// IPv6 pod addresses are routable on the VPC).
func (c MasqConfig) IPv4Destinations() []string {
	var out []string
	for _, s := range c.NonMasqueradeCIDRs {
		if _, n, err := net.ParseCIDR(s); err == nil && n.IP.To4() != nil {
			out = append(out, n.String())
		}
	}
	if !c.MasqLinkLocal {
		out = append(out, LinkLocalCIDR)
	}
	return out
}

// MasqAgentAuto reports whether GKE deploys the ip-masq-agent DaemonSet
// in c by itself: a Standard cluster without GKE Dataplane V2 that
// enforces network policy.
func MasqAgentAuto(c *containerpb.Cluster) bool {
	return !c.GetAutopilot().GetEnabled() && c.GetNetworkPolicy().GetEnabled() &&
		c.GetNetworkConfig().GetDatapathProvider() != containerpb.DatapathProvider_ADVANCED_DATAPATH
}
