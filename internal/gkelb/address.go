package gkelb

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
)

// The address manager (#2510): ingress-gce's address.Manager
// (pkg/l4/address/manager.go, with IPv4ToUse of to_use.go and
// HoldExternalIPv4 of hold.go, kubernetes/ingress-gce master 3b16d969d,
// read 2026-12-03), a copy of cloud-provider's gce_address_manager.go,
// which the legacy internal load balancer uses the same way. Before a
// load balancer's IPv4 forwarding rule is made, its address is held: the
// address the rule should have (spec.loadBalancerIP, else the rule's
// own) is reserved under the rule's name, or, when that fails because it
// is reserved already, found among the user's addresses; the rule is
// then made on it, and the controller's own reservation is released
// whatever happened, leaving the address to the rule. Sync's
// target-pool load balancer (cloud-provider's ensureExternalLoadBalancer,
// which reserves its static IP otherwise) and a split mixed-protocol
// Service's two rules (ensureSplit) are not held here.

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
}

// managerTier is the network tier the held addresses are in: the
// internal load balancer's is Premium only, and CloudBurrow's external
// ones are Premium (the network tier annotation is not served).
const managerTier = "PREMIUM"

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

// holdAddress is Manager.HoldAddress for an address with no static IP
// name annotation (addressName ""): the IP held.
func (m *addressManager) holdAddress() (string, error) {
	addr, err := m.r.call(http.MethodGet, m.addressRel(), nil)
	if err != nil && statusOf(err) != http.StatusNotFound {
		return "", err
	}
	if err == nil {
		if verr := m.validateAddress(addr); verr == nil {
			return str(addr, "address"), nil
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
	if m.internal {
		body["subnetwork"] = m.subnet
	} else {
		body["networkTier"] = managerTier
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
		received := "PREMIUM"
		if received == managerTier {
			received = "STANDARD"
		}
		return "", &NetworkTierError{Resource: fmt.Sprintf("Reserved static IP (%v)", m.name), Desired: managerTier, Received: received}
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
	if t := str(fr, "networkTier"); t != "" && t != managerTier {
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
	if t := str(addr, "networkTier"); t != managerTier && !(m.internal && t == "") {
		return &NetworkTierError{Resource: fmt.Sprintf("Static IP (%v)", m.name), Desired: managerTier, Received: t}
	}
	return nil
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

// ipv4ToUse is IPv4ToUse without the static address annotation:
// spec.loadBalancerIP, else the existing rule's address when its subnet is
// the one asked for, else "".
func (r *Reconciler) ipv4ToUse(s Service, ruleRel, subnet string) string {
	if s.IP != "" && !strings.Contains(s.IP, ":") {
		return s.IP
	}
	fr, err := r.call(http.MethodGet, ruleRel, nil)
	if err != nil {
		return ""
	}
	if relName(str(fr, "subnetwork")) != relName(subnet) {
		return ""
	}
	return str(fr, "IPAddress")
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
// and the release to call once the rule is made, or has failed.
func (r *Reconciler) holdIPv4(c Cluster, s Service, m Mode, x res) (string, func(), error) {
	internal := m == ModeILBSubsetting || m == ModeILBLegacy
	subnet := ""
	if internal {
		subnet, _ = x.body["subnetwork"].(string)
	}
	am := &addressManager{r: r, project: c.Project, region: c.Region, name: last(x.rel), serviceName: s.Key(),
		targetIP: r.ipv4ToUse(s, x.rel, subnet), internal: internal, subnet: subnet, tryRelease: true}
	ip, err := am.holdAddress()
	if err != nil {
		return "", func() {}, fmt.Errorf("addrMgr.HoldAddress() returned error %w", err)
	}
	return ip, func() { _ = am.releaseAddress() }, nil
}
