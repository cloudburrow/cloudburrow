package gkelb

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
)

// The address manager (#2510): ingress-gce's address.Manager
// (pkg/l4/address/manager.go, with IPv4ToUse and IPv6ToUse of to_use.go
// and HoldExternalIPv4 of hold.go, kubernetes/ingress-gce master
// 3b16d969d, read 2026-12-03), a copy of cloud-provider's
// gce_address_manager.go, which the legacy internal load balancer uses the
// same way. Before a load balancer's IPv4 forwarding rule is made, its
// address is held: the address the rule should have (the static IP name
// annotation's, else spec.loadBalancerIP, else the rule's own) is
// reserved under the rule's name, or, when that fails because it is
// reserved already, found among the user's addresses; the rule is then
// made on it, and the controller's own reservation is released whatever
// happened, leaving the address to the rule. Since #2516 the backend
// service based external load balancer holds its IPv6 address the same
// way (ensureIPv6ForwardingRule of pkg/l4/resources/
// forwarding_rules_ipv6.go), both read the static IP name annotation
// (pkg/l4/annotations/l4_static_address.go) and the network tier
// annotation (network_tier.go), and the target pool load balancer
// reserves its own static IP as cloud-provider's ensureExternalLoadBalancer
// does (targetPoolIP). A split mixed-protocol Service's two rules
// (ensureSplit) are not held here.

// addressManager is one hold of a Service's IPv4 address.
type addressManager struct {
	r *Reconciler
	// project, region and name: the controller's own address's, which
	// is named after the forwarding rule.
	project, region, name string
	// serviceName is namespace/name, as the descriptions carry it.
	serviceName string
	// targetIP is the address the rule should have, "" for any.
	targetIP string
	// internal is an INTERNAL address's (on subnet), else EXTERNAL.
	internal bool
	subnet   string
	// tryRelease is false once the address is found to be the user's.
	tryRelease bool
	// addressName is the static IP name annotation's address, "" for
	// none.
	addressName string
	// tier is the network tier (its GCE value): an internal address's is
	// PREMIUM, an external one's the network tier annotation's.
	tier string
	// ipv6 is an IPv6 address's hold (IPv6Version).
	ipv6 bool
}

// addressRel is the controller's address's relative name.
func (m *addressManager) addressRel() string {
	return "projects/" + m.project + "/regions/" + m.region + "/addresses/" + m.name
}

func (m *addressManager) addressType() string {
	if m.internal {
		return "INTERNAL"
	}
	return "EXTERNAL"
}

// holdAddress is Manager.HoldAddress: the IP held. With the static IP
// name annotation's address, that address is the one checked, and it is
// never released; the controller's default address, orphaned, goes.
func (m *addressManager) holdAddress() (string, error) {
	rel := m.addressRel()
	if m.addressName != "" {
		m.tryRelease = false
		if m.addressName != m.name {
			if _, err := m.r.call(http.MethodGet, rel, nil); err == nil {
				_ = m.removeAddress()
			}
			rel = "projects/" + m.project + "/regions/" + m.region + "/addresses/" + m.addressName
		}
	}
	addr, err := m.r.call(http.MethodGet, rel, nil)
	if err != nil && statusOf(err) != http.StatusNotFound {
		return "", err
	}
	if err == nil {
		verr := m.validateAddress(addr)
		if verr == nil {
			return str(addr, "address"), nil
		}
		if m.addressName != "" {
			return "", fmt.Errorf("reserved address (%q) is not valid, err: %w", str(addr, "name"), verr)
		}
		// An invalid orphaned default address goes; it is reserved again
		// below.
		_ = m.removeAddress()
	}
	return m.ensureAddressReservation()
}

// releaseAddress is Manager.ReleaseAddress.
func (m *addressManager) releaseAddress() error {
	if !m.tryRelease {
		return nil
	}
	return m.removeAddress()
}

func (m *addressManager) removeAddress() error {
	if _, err := m.r.call(http.MethodDelete, m.addressRel(), nil); err != nil && statusOf(err) != http.StatusNotFound {
		return err
	}
	return nil
}

// ensureAddressReservation is Manager.ensureAddressReservation.
func (m *addressManager) ensureAddressReservation() (string, error) {
	body := map[string]any{"name": m.name, "description": fmt.Sprintf(`{"kubernetes.io/service-name":"%s"}`, m.serviceName),
		"addressType": m.addressType()}
	if m.targetIP != "" {
		body["address"] = m.targetIP
	}
	if m.subnet != "" {
		body["subnetwork"] = m.subnet
	}
	if !m.internal {
		body["networkTier"] = m.tier
	}
	if m.ipv6 {
		// An IPv6 address: chosen from the subnet's range for the
		// endpoint type, or the given /96, whose subnetwork an external
		// one leaves out.
		if m.targetIP == "" {
			body["ipVersion"] = "IPV6"
			if !m.internal {
				body["ipv6EndpointType"] = "NETLB"
			}
		} else {
			body["prefixLength"] = float64(96)
			if !m.internal {
				delete(body, "subnetwork")
			}
		}
	}
	_, reserveErr := m.r.call(http.MethodPost, "projects/"+m.project+"/regions/"+m.region+"/addresses", body)
	if reserveErr == nil {
		if m.targetIP != "" {
			return m.targetIP, nil
		}
		addr, err := m.r.call(http.MethodGet, m.addressRel(), nil)
		if err != nil {
			return "", err
		}
		return str(addr, "address"), nil
	}
	if IsNetworkTierMismatchGCEError(reserveErr) {
		// cloud.NetworkTier's names, as manager.go passes them.
		desired, received := tierName(m.tier), "Premium"
		if received == desired {
			received = "Standard"
		}
		return "", &NetworkTierError{Resource: fmt.Sprintf("Reserved static IP (%v)", m.name), Desired: desired, Received: received}
	}
	if c := statusOf(reserveErr); c != http.StatusConflict && c != http.StatusBadRequest && c != http.StatusPreconditionFailed {
		return "", reserveErr
	}
	if m.targetIP == "" {
		return "", fmt.Errorf("failed to reserve address %q with no specific IP, err: %w", m.name, reserveErr)
	}
	if m.isAddressInForwardingRules() {
		m.tryRelease = false
		return m.targetIP, nil
	}
	// The address may be the user's.
	addr, err := m.regionAddressByIP()
	if err != nil {
		if statusOf(err) == http.StatusNotFound {
			return "", &IPConfigurationError{IP: m.targetIP, Reason: "address not found. Check if the IP is valid and is reserved in your VPC."}
		}
		return "", fmt.Errorf("failed to get address by IP %q after reservation attempt, err: %q, reservation err: %q", m.targetIP, err, reserveErr)
	}
	if err := m.validateAddress(addr); err != nil {
		return "", fmt.Errorf("address (%q) validation failed, err: %w", str(addr, "name"), err)
	}
	if str(addr, "name") == m.name {
		return str(addr, "address"), nil
	}
	m.tryRelease = false
	return str(addr, "address"), nil
}

// isAddressInForwardingRules is Manager.IsAddressInForwardingRules: the
// rule named as the address already has the IP, in the same scheme, for
// this Service.
func (m *addressManager) isAddressInForwardingRules() bool {
	fr, err := m.r.call(http.MethodGet, "projects/"+m.project+"/regions/"+m.region+"/forwardingRules/"+m.name, nil)
	if err != nil {
		return false
	}
	ip := str(fr, "IPAddress")
	if i := strings.Index(ip, "/"); i >= 0 {
		ip = ip[:i]
	}
	if !sameIP(ip, m.targetIP) {
		return false
	}
	if t := str(fr, "networkTier"); t != "" && t != m.tier {
		return false
	}
	if sc := str(fr, "loadBalancingScheme"); sc != "" && strings.HasPrefix(sc, "EXTERNAL") == m.internal {
		return false
	}
	var desc map[string]any
	if json.Unmarshal([]byte(str(fr, "description")), &desc) != nil {
		return false
	}
	name, _ := desc["networking.gke.io/service-name"].(string)
	if name == "" {
		name, _ = desc["kubernetes.io/service-name"].(string)
	}
	return name == m.serviceName
}

// regionAddressByIP is the cloud's GetRegionAddressByIP: the region's
// address of targetIP, a 404 when there is none.
func (m *addressManager) regionAddressByIP() (map[string]any, error) {
	out, err := m.r.call(http.MethodGet, "projects/"+m.project+"/regions/"+m.region+"/addresses", nil)
	if err != nil {
		return nil, err
	}
	for _, a := range items(out) {
		if sameIP(str(a, "address"), m.targetIP) {
			return a, nil
		}
	}
	return nil, notFoundError{fmt.Sprintf("address with IP %s not found in region %s", m.targetIP, m.region)}
}

// validateAddress is Manager.validateAddress.
func (m *addressManager) validateAddress(addr map[string]any) error {
	if m.targetIP != "" && !sameIP(m.targetIP, str(addr, "address")) {
		return fmt.Errorf("IP mismatch, expected %q, actual: %q", m.targetIP, str(addr, "address"))
	}
	if t := str(addr, "addressType"); t != m.addressType() {
		return &IPConfigurationError{IP: m.targetIP, Reason: fmt.Sprintf("address type mismatch, expected %q, actual: %q", m.addressType(), t)}
	}
	// An internal address has no network tier field; the cloud's
	// ToGCEValue of Premium is "PREMIUM", which Compute Engine answers
	// for an external address only, so an internal one compares as
	// Premium.
	if t := str(addr, "networkTier"); t != m.tier && !(m.internal && t == "") {
		return &NetworkTierError{Resource: fmt.Sprintf("Static IP (%v)", m.name), Desired: m.tier, Received: t}
	}
	return nil
}

// tearDownAddressIfTierMismatch is
// Manager.TearDownAddressIPIfNetworkTierMismatch: the region's address of
// the target IP in another tier is deleted when it is the controller's,
// and is the user's NetworkTierError when it is the user's.
func (m *addressManager) tearDownAddressIfTierMismatch() error {
	if m.targetIP == "" {
		return nil
	}
	addr, err := m.regionAddressByIP()
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if str(addr, "networkTier") == m.tier {
		return nil
	}
	if str(addr, "name") != m.name {
		return &NetworkTierError{Resource: fmt.Sprintf("User specific address IP (%v)", m.name), Desired: tierName(m.tier), Received: str(addr, "networkTier")}
	}
	_, _ = m.r.call(http.MethodDelete, "projects/"+m.project+"/regions/"+m.region+"/addresses/"+str(addr, "name"), nil)
	return nil
}

// tierName is a network tier's cloud.NetworkTier name (Premium,
// Standard) from its GCE value.
func tierName(gce string) string {
	if gce == "STANDARD" {
		return "Standard"
	}
	return "Premium"
}

// netLBTier is ingress-gce's annotations.NetworkTier for s: the network
// tier annotation's, Standard or Premium, and whether it came from the
// annotation; Premium, the default, for anything else.
func netLBTier(s Service) (string, bool) {
	if !s.NetworkTierSet {
		return "PREMIUM", false
	}
	switch s.NetworkTier {
	case "Standard":
		return "STANDARD", true
	case "Premium":
		return "PREMIUM", true
	}
	return "PREMIUM", false
}

// targetPoolTier is cloud-provider's GetServiceNetworkTier
// (providers/gce/gce_annotations.go): an unknown value is an error.
func targetPoolTier(s Service) (string, error) {
	if !s.NetworkTierSet {
		return "PREMIUM", nil
	}
	switch s.NetworkTier {
	case "Standard":
		return "STANDARD", nil
	case "Premium":
		return "PREMIUM", nil
	}
	return "PREMIUM", fmt.Errorf("unsupported network tier: %q", s.NetworkTier)
}

// ErrInvalidStaticIPName is annotations.ErrInvalidStaticIPName.
var ErrInvalidStaticIPName = errors.New("invalid static IP address name")

// StaticIPAnnotation is the static IP name annotation
// (annotations.StaticL4AddressesAnnotationKey).
const StaticIPAnnotation = "networking.gke.io/load-balancer-ip-addresses"

var addressNameRegexp = regexp.MustCompile(`^[a-z](?:[-a-z0-9]{0,61}[a-z0-9])?$`)

// annotatedAddress is annotations' addressFromAnnotation: the first of
// the annotation's (at most two) names whose address, of the region, is
// of the IP version asked for; nil when none is. A name that is no valid
// address name is the user's error; one with no address is skipped.
func (r *Reconciler) annotatedAddress(c Cluster, s Service, ipv6 bool) (map[string]any, string, error) {
	if s.StaticIPNames == "" {
		return nil, "", nil
	}
	names := strings.Split(s.StaticIPNames, ",")
	if len(names) > 2 {
		names = names[:2]
	}
	want := "IPV4"
	if ipv6 {
		want = "IPV6"
	}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if !addressNameRegexp.MatchString(n) {
			return nil, "", UserError{fmt.Errorf("%w: %q in annotation %s: must be the name of a static address reserved in GCP. The name must be 1-63 characters long, start with a lowercase letter, contain only lowercase letters, digits, or hyphens, and end with a lowercase letter or digit. See https://cloud.google.com/kubernetes-engine/docs/concepts/service-load-balancer-parameters#spd-static-ip",
				ErrInvalidStaticIPName, n, StaticIPAnnotation)}
		}
		a, err := r.call(http.MethodGet, "projects/"+c.Project+"/regions/"+c.Region+"/addresses/"+n, nil)
		if statusOf(err) == http.StatusNotFound {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		v := str(a, "ipVersion")
		if v == "" {
			v = "IPV4"
		}
		if v == want {
			return a, n, nil
		}
	}
	return nil, "", nil
}

// sameIP is address.IsSameIP.
func sameIP(a, b string) bool {
	x, y := net.ParseIP(a), net.ParseIP(b)
	return x != nil && y != nil && x.Equal(y)
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// notFoundError is a 404 the manager answers itself.
type notFoundError struct{ msg string }

func (e notFoundError) Error() string         { return e.msg }
func (e notFoundError) Status() (int, string) { return http.StatusNotFound, e.msg }

// ipv4ToUse is IPv4ToUse: the static IP name annotation's IPv4 address
// and its name (with the MixedStaticIP Event when spec.loadBalancerIP is
// set too), else spec.loadBalancerIP, which must be IPv4 (#2518), else
// the existing rule's address when its subnet is the one asked for, else
// "". legacy is cloud-provider's legacy internal load balancer, which
// reads neither the annotation nor refuses an IPv6 loadBalancerIP.
func (r *Reconciler) ipv4ToUse(c Cluster, s Service, ruleRel, subnet string, legacy bool, out *Result) (string, string, error) {
	a, name, err := r.annotatedAddress(c, s, false)
	if err != nil {
		return "", "", err
	}
	if a != nil {
		if s.IP != "" {
			out.Events = append(out.Events, Event{"Normal", "MixedStaticIP",
				`Found both .Spec.LoadBalancerIP and "networking.gke.io/load-balancer-ip-addresses" annotation. Consider using annotation only.`})
		}
		return str(a, "address"), name, nil
	}
	if s.IP != "" && isIPv6(s.IP) && !legacy {
		return "", "", ipv6LoadBalancerIPError(s.IP)
	}
	if s.IP != "" && !strings.Contains(s.IP, ":") {
		return s.IP, "", nil
	}
	fr, err := r.call(http.MethodGet, ruleRel, nil)
	if err != nil {
		return "", "", nil
	}
	if relName(str(fr, "subnetwork")) != relName(subnet) {
		return "", "", nil
	}
	return str(fr, "IPAddress"), "", nil
}

// ipv6ToUse is IPv6ToUse: the static IP name annotation's IPv6 address
// and its name, else the existing IPv6 rule's address, without its /96,
// when its subnet is the one asked for, else "". spec.loadBalancerIP
// never names the IPv6 address (#2518, kubernetes/ingress-gce master
// 3b16d969d pkg/l4/address/to_use.go, and
// kubernetes-engine/docs/concepts/service-load-balancer-parameters: "You
// can't use the spec.loadBalancerIP field to specify an IPv6 address"):
// an IPv6 one is the user's IPConfigurationError, and so is any on an
// IPv6-only Service; an IPv4 one on a dual-stack Service is the IPv4
// rule's alone.
func (r *Reconciler) ipv6ToUse(c Cluster, s Service, ruleRel, subnet string) (string, string, error) {
	a, name, err := r.annotatedAddress(c, s, true)
	if err != nil {
		return "", "", err
	}
	if a != nil {
		return strings.Split(str(a, "address"), "/")[0], name, nil
	}
	if s.IP != "" {
		if isIPv6(s.IP) {
			return "", "", ipv6LoadBalancerIPError(s.IP)
		}
		if !s.IPv4() {
			return "", "", loadBalancerIPOnIPv6OnlyServiceError(s.IP)
		}
	}
	fr, err := r.call(http.MethodGet, ruleRel, nil)
	if err != nil {
		return "", "", nil
	}
	if subnet != "" && relName(str(fr, "subnetwork")) != relName(subnet) {
		return "", "", nil
	}
	return strings.Split(str(fr, "IPAddress"), "/")[0], "", nil
}

// isIPv6 is k8s.io/utils/net's IsIPv6String.
func isIPv6(ip string) bool {
	a := net.ParseIP(ip)
	return a != nil && a.To4() == nil
}

// ipv6LoadBalancerIPError is to_use.go's ipv6LoadBalancerIPError: an IPv6
// spec.loadBalancerIP (#2518).
func ipv6LoadBalancerIPError(ip string) error {
	return &IPConfigurationError{IP: ip, Reason: fmt.Sprintf("spec.loadBalancerIP does not support IPv6 addresses; reserve a static IPv6 address and set its name in the %q annotation instead", StaticIPAnnotation)}
}

// loadBalancerIPOnIPv6OnlyServiceError is to_use.go's
// loadBalancerIPOnIPv6OnlyServiceError: spec.loadBalancerIP on an
// IPv6-only Service (#2518).
func loadBalancerIPOnIPv6OnlyServiceError(ip string) error {
	return &IPConfigurationError{IP: ip, Reason: fmt.Sprintf("spec.loadBalancerIP is not supported on IPv6-only Services (spec.ipFamilies: [IPv6]) because it can only specify an IPv4 address; remove spec.loadBalancerIP, or reserve a static IPv6 address and set its name in the %q annotation", StaticIPAnnotation)}
}

// relName is a resource reference's relative name (projects/...), from a
// link or a relative name.
func relName(ref string) string {
	if i := strings.Index(ref, "projects/"); i >= 0 {
		return ref[i:]
	}
	return ref
}

// holdIPv4 holds the IPv4 address of x, the Service's forwarding rule in
// mode m, as ingress-gce's EnsureInternalLoadBalancer (pkg/l4/resources/
// l4.go) and HoldExternalIPv4 (hold.go) do, and cloud-provider's
// ensureInternalLoadBalancer for the legacy internal one: the address,
// and the release to call once the rule is made, or has failed. The
// legacy internal one reads no annotation of #2516.
func (r *Reconciler) holdIPv4(c Cluster, s Service, m Mode, x res, out *Result) (string, func(), error) {
	internal := m == ModeILBSubsetting || m == ModeILBLegacy
	subnet := ""
	if internal {
		subnet, _ = x.body["subnetwork"].(string)
	}
	ls := s
	if m == ModeILBLegacy {
		ls.StaticIPNames = ""
	}
	target, name, err := r.ipv4ToUse(c, ls, x.rel, subnet, m == ModeILBLegacy, out)
	if err != nil {
		if m == ModeILBSubsetting {
			// L4.EnsureInternalLoadBalancer's wrap (pkg/l4/resources/l4.go).
			err = fmt.Errorf("EnsureInternalLoadBalancer error: address.IPv4ToUse returned error: %w", err)
		}
		return "", func() {}, err
	}
	am := &addressManager{r: r, project: c.Project, region: c.Region, name: last(x.rel), serviceName: s.Key(),
		targetIP: target, internal: internal, subnet: subnet, tryRelease: true, addressName: name, tier: "PREMIUM"}
	if m == ModeNetLBRBS {
		tier, fromAnnotation := netLBTier(s)
		am.tier = tier
		if fromAnnotation {
			// tearDownRulesIfNetworkTierMismatch and the address's.
			if err := r.tearDownRuleIfTierMismatch(x.rel, tier); err != nil {
				return "", func() {}, err
			}
			if err := am.tearDownAddressIfTierMismatch(); err != nil {
				return "", func() {}, err
			}
		}
	}
	ip, err := am.holdAddress()
	if err != nil {
		switch m {
		case ModeILBSubsetting:
			// L4.EnsureInternalLoadBalancer's wrap (pkg/l4/resources/l4.go,
			// master 3b16d969d).
			err = fmt.Errorf("EnsureInternalLoadBalancer error: addrMgr.HoldAddress() returned error %w", err)
		case ModeNetLBRBS:
			// HoldExternalIPv4 returns it as it is (pkg/l4/address/hold.go,
			// #2518).
		default:
			err = fmt.Errorf("addrMgr.HoldAddress() returned error %w", err)
		}
		return "", func() {}, err
	}
	return ip, func() { _ = am.releaseAddress() }, nil
}

// holdIPv6 holds the IPv6 address of x, a load balancer's IPv6
// forwarding rule, as ingress-gce does (kubernetes/ingress-gce master
// 3b16d969d): the backend service based external one as
// L4NetLB.ensureIPv6ForwardingRule (#2516), where Standard tier is the
// user's UnsupportedNetworkTierError, and the GKE subsetting internal one
// as L4.EnsureInternalLoadBalancer (pkg/l4/resources/l4.go, #2542), an
// INTERNAL Premium address manager of the IPv6 rule's name on the
// Service's subnet. The address is the static IP name annotation's, the
// rule's own (its ephemeral /96 promoted), or one reserved from the
// subnet's IPv6 range under the rule's name, released once the rule is
// made, or has failed.
func (r *Reconciler) holdIPv6(c Cluster, s Service, m Mode, x res) (string, func(), error) {
	subnet, _ := x.body["subnetwork"].(string)
	target, name, err := r.ipv6ToUse(c, s, x.rel, subnet)
	if err != nil {
		if m == ModeILBSubsetting {
			err = fmt.Errorf("EnsureInternalLoadBalancer error: address.IPv6ToUse returned error: %w", err)
		}
		return "", func() {}, err
	}
	am := &addressManager{r: r, project: c.Project, region: c.Region, name: last(x.rel), serviceName: s.Key(),
		targetIP: target, subnet: subnet, tryRelease: true, addressName: name, tier: "PREMIUM", ipv6: true}
	switch m {
	case ModeILBSubsetting:
		// "ILB can be created only in Premium Tier".
		am.internal = true
	case ModeNetLBRBS:
		tier, fromAnnotation := netLBTier(s)
		if tier == "STANDARD" {
			return "", func() {}, &UnsupportedNetworkTierError{Resource: "IPv6 External Load Balancer", Tier: "Standard"}
		}
		am.tier = tier
		if fromAnnotation {
			if err := r.tearDownRuleIfTierMismatch(x.rel, tier); err != nil {
				return "", func() {}, err
			}
			if err := am.tearDownAddressIfTierMismatch(); err != nil {
				return "", func() {}, err
			}
		}
	default:
		return target, func() {}, nil
	}
	ip, err := am.holdAddress()
	if err != nil {
		if m == ModeILBSubsetting {
			// L4.EnsureInternalLoadBalancer's wrap (pkg/l4/resources/l4.go).
			err = fmt.Errorf("EnsureInternalLoadBalancer error: ipv6AddrMgr.HoldAddress() returned error %w", err)
		}
		return "", func() {}, err
	}
	return strings.Split(ip, "/")[0], func() { _ = am.releaseAddress() }, nil
}

// tearDownRuleIfTierMismatch is tearDownRulesIfNetworkTierMismatch for
// one rule: it is deleted when it is in another tier.
func (r *Reconciler) tearDownRuleIfTierMismatch(rel, tier string) error {
	fr, err := r.call(http.MethodGet, rel, nil)
	if err != nil {
		return nil
	}
	if str(fr, "networkTier") == tier {
		return nil
	}
	if _, err := r.call(http.MethodDelete, rel, nil); err != nil && statusOf(err) != http.StatusNotFound {
		return err
	}
	return nil
}

// targetPoolIP is the address of the target pool load balancer's rule x,
// as cloud-provider's ensureExternalLoadBalancer
// (providers/gce/gce_loadbalancer_external.go, kubernetes/cloud-provider-gcp
// master 10340d847, read 2026-12-03) settles it (#2516): with the network
// tier annotation, the rule and the controller's address (both named as
// the load balancer) in another tier are deleted
// (deleteWrongNetworkTieredResources); a requested loadBalancerIP must be
// the user's static address in the tier (verifyUserRequestedIP), or the
// rule's own; any other address is reserved under the load balancer's
// name (ensureStaticIP, promoting the rule's ephemeral address), and
// released once the rule holds it, or when it was reserved by this sync
// and the rule is not made.
func (r *Reconciler) targetPoolIP(c Cluster, s Service, x res) (string, func(made bool), error) {
	none := func(bool) {}
	tier, err := targetPoolTier(s)
	if err != nil {
		return "", none, err
	}
	name := last(x.rel)
	region := "projects/" + c.Project + "/regions/" + c.Region
	if s.NetworkTierSet {
		_ = r.tearDownRuleIfTierMismatch(x.rel, tier)
		if a, err := r.call(http.MethodGet, region+"/addresses/"+name, nil); err == nil && str(a, "networkTier") != tier {
			_, _ = r.call(http.MethodDelete, region+"/addresses/"+name, nil)
		}
	}
	ruleIP := ""
	if fr, err := r.call(http.MethodGet, x.rel, nil); err == nil {
		ruleIP = str(fr, "IPAddress")
	}
	am := &addressManager{r: r, project: c.Project, region: c.Region, name: name, targetIP: s.IP}
	if s.IP != "" {
		// verifyUserRequestedIP.
		a, err := am.regionAddressByIP()
		if err != nil && statusOf(err) != http.StatusNotFound {
			return "", none, err
		}
		if err == nil {
			if t := str(a, "networkTier"); t != tier {
				return "", none, fmt.Errorf("requested IP %q belongs to the %s network tier; expected %s", s.IP, tierName(t), tierName(tier))
			}
			return s.IP, none, nil // the user's: never released
		}
		if s.IP != ruleIP {
			return "", none, fmt.Errorf("requested ip %q is neither static nor assigned to the LB", s.IP)
		}
	}
	// ensureStaticIP: a 409 (the name) or 400 (the address) is an
	// address that existed.
	body := map[string]any{"name": name, "description": fmt.Sprintf(`{"kubernetes.io/service-name":"%s"}`, s.Key()), "networkTier": tier}
	if ruleIP != "" {
		body["address"] = ruleIP
	}
	existed := false
	if _, err := r.call(http.MethodPost, region+"/addresses", body); err != nil {
		if c := statusOf(err); c != http.StatusConflict && c != http.StatusBadRequest {
			return "", none, fmt.Errorf("failed to ensure a static IP for load balancer (%s(%s)): error creating gce static IP address: %v", name, s.Key(), err)
		}
		existed = true
	}
	var ip string
	if ruleIP != "" {
		am.targetIP = ruleIP
		a, err := am.regionAddressByIP()
		if err != nil {
			return "", none, fmt.Errorf("failed to ensure a static IP for load balancer (%s(%s)): error getting static IP address: %v", name, s.Key(), err)
		}
		ip = str(a, "address")
	} else {
		a, err := r.call(http.MethodGet, region+"/addresses/"+name, nil)
		if err != nil {
			return "", none, fmt.Errorf("failed to ensure a static IP for load balancer (%s(%s)): error getting static IP address: %v", name, s.Key(), err)
		}
		ip = str(a, "address")
	}
	return ip, func(made bool) {
		if !existed || made {
			_, _ = r.call(http.MethodDelete, region+"/addresses/"+name, nil)
		}
	}, nil
}

// heldAddress is a held IPv6 address and its release.
type heldAddress struct {
	ip      string
	release func()
}

// hold6 is holdIPv6 of x, the IPv6 rule.
func (r *Reconciler) hold6(c Cluster, s Service, m Mode, x res) (*heldAddress, error) {
	ip, release, err := r.holdIPv6(c, s, m, x)
	if err != nil {
		return nil, err
	}
	return &heldAddress{ip: ip, release: release}, nil
}
