package gkelb

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// ingress-gce's classification of a sync's errors as the user's (#2503),
// from kubernetes/ingress-gce master (3b16d969d, read 2026-12-03):
// pkg/l4/resources/user_error.go (IsUserError), pkg/l4/utils/errors.go
// (the error types and predicates), pkg/l4/resources/forwarding_rules.go
// (isAddressAlreadyInUseError, isConflictingPortsError) and
// pkg/utils/utils.go (IsHTTPErrorCode). The L4 controllers' syncWrapper
// returns skipUserError(err) (pkg/l4/controllers/l4lbcommon.go), so the
// work queue forgets a Service whose sync failed with one of them; the
// warning Event is the same as for any other failed sync.
//
// The predicates read an API error's HTTP status (statusOf, as
// IsHTTPErrorCode reads googleapi.Error's Code through errors.As) and its
// text, as ingress-gce matches googleapi.Error's Error().

// NetworkTierError is a network tier mismatch the user's configuration
// makes (l4utils.NetworkTierError).
type NetworkTierError struct{ Resource, Desired, Received string }

func (e *NetworkTierError) Error() string {
	return fmt.Sprintf("Network tier mismatch for resource %s, desired: %s, received: %s", e.Resource, e.Desired, e.Received)
}

// UnsupportedNetworkTierError is a network tier a resource does not take
// (l4utils.UnsupportedNetworkTierError).
type UnsupportedNetworkTierError struct{ Resource, Tier string }

func (e *UnsupportedNetworkTierError) Error() string {
	return fmt.Sprintf("Network tier %s is not supported for %s", e.Tier, e.Resource)
}

// IPConfigurationError is a load balancer IP the user misconfigured
// (l4utils.IPConfigurationError).
type IPConfigurationError struct{ IP, Reason string }

func (e *IPConfigurationError) Error() string {
	return fmt.Sprintf("IP configuration error: \"%s\" %s", e.IP, e.Reason)
}

// ConflictingPortsConfigurationError is a load balancer's ports that
// conflict with another's (l4utils.ConflictingPortsConfigurationError).
type ConflictingPortsConfigurationError struct{ Ports, Reason string }

func (e *ConflictingPortsConfigurationError) Error() string {
	return fmt.Sprintf("Conflicting ports configuration error: \"%s\" %s", e.Ports, e.Reason)
}

// InvalidSubnetConfigurationError is a subnet the user named that does
// not exist (l4utils.InvalidSubnetConfigurationError).
type InvalidSubnetConfigurationError struct{ Project, Subnet string }

func (e *InvalidSubnetConfigurationError) Error() string {
	return fmt.Sprintf("Subnetwork \"%s\" can't be found for project %s", e.Subnet, e.Project)
}

// UnsupportedLoadBalancingSchemeError and UnsupportedProtocolError are a
// forwarding rule's scheme or protocol the controller does not take
// (l4utils).
type UnsupportedLoadBalancingSchemeError struct {
	Rule, Scheme string
	Supported    []string
}

func (e *UnsupportedLoadBalancingSchemeError) Error() string {
	return fmt.Sprintf("forwarding rule %s has unsupported load balancing scheme: %s, supported schemes are: %s",
		e.Rule, e.Scheme, strings.Join(e.Supported, ", "))
}

type UnsupportedProtocolError struct {
	Rule, Protocol string
	Supported      []string
}

func (e *UnsupportedProtocolError) Error() string {
	return fmt.Sprintf("forwarding rule %s has unsupported protocol: %s, supported protocols are: %s",
		e.Rule, e.Protocol, strings.Join(e.Supported, ", "))
}

// FirewallXPNError is a firewall change a Shared VPC's host project must
// make (pkg/firewalls FirewallXPNError).
type FirewallXPNError struct {
	Internal error
	Message  string
}

func (e *FirewallXPNError) Error() string { return e.Message }

var networkTierErrorRegexp = regexp.MustCompile(`The network tier of external IP is STANDARD|PREMIUM, that of Address must be the same.`)

// IsNetworkTierMismatchGCEError is l4utils.IsNetworkTierMismatchGCEError.
func IsNetworkTierMismatchGCEError(err error) bool {
	return err != nil && networkTierErrorRegexp.MatchString(err.Error())
}

func httpCode(err error, code int) bool { return err != nil && statusOf(err) == code }

// IsIPOutOfRangeError is l4utils.IsIPOutOfRangeError.
func IsIPOutOfRangeError(err error) bool {
	return httpCode(err, http.StatusBadRequest) && strings.Contains(err.Error(), "Requested internal IP address is outside the network/subnetwork range")
}

// IsIPSpaceExhaustedError is l4utils.IsIPSpaceExhaustedError.
func IsIPSpaceExhaustedError(err error) bool {
	return httpCode(err, http.StatusBadRequest) && strings.Contains(err.Error(), "IP_SPACE_EXHAUSTED")
}

// IsFirewallPortsLimitExceededError is
// l4utils.IsFirewallPortsLimitExceededError.
func IsFirewallPortsLimitExceededError(err error) bool {
	if !httpCode(err, http.StatusRequestEntityTooLarge) {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "resource.allowed[") && strings.Contains(m, ".ports' is too large")
}

// IsConstraintViolationError is l4utils.IsConstraintViolationError.
func IsConstraintViolationError(err error) bool {
	if !httpCode(err, http.StatusPreconditionFailed) {
		return false
	}
	m := err.Error()
	return (strings.Contains(m, "Constraint") && strings.Contains(m, "violated")) || strings.Contains(m, "Operation denied by org policy")
}

// IsInternalForwardingRuleQuotaExceededError is
// l4utils.IsInternalForwardingRuleQuotaExceededError.
func IsInternalForwardingRuleQuotaExceededError(err error) bool {
	if !httpCode(err, http.StatusForbidden) {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "QUOTA_EXCEEDED") && strings.Contains(m, "INTERNAL_FORWARDING_RULES_PER_NETWORK")
}

// The texts Compute Engine answers a forwarding rule's insert with
// (pkg/l4/resources/forwarding_rules.go).
const (
	addressAlreadyInUseMessageExternal = "Specified IP address is in-use and would result in a conflict."
	addressAlreadyInUseMessageInternal = "IP_IN_USE_BY_ANOTHER_RESOURCE"
	portsConflictMessage               = "Forwarding rule's port range is conflicting with forwarding rule"
)

// isAddressAlreadyInUseError: 400 for an external rule, 409 for an
// internal one.
func isAddressAlreadyInUseError(err error) bool {
	return (httpCode(err, http.StatusBadRequest) && strings.Contains(err.Error(), addressAlreadyInUseMessageExternal)) ||
		(httpCode(err, http.StatusConflict) && strings.Contains(err.Error(), addressAlreadyInUseMessageInternal))
}

func isConflictingPortsError(err error) bool {
	return httpCode(err, http.StatusBadRequest) && strings.Contains(err.Error(), portsConflictMessage)
}

// IsUserError is resources.IsUserError: an error the user's Service or
// project causes, which ingress-gce's L4 controllers do not retry. Each
// of CloudBurrow's own spec checks is a UserError (l4utils.UserError).
func IsUserError(err error) bool {
	if err == nil {
		return false
	}
	var (
		u      UserError
		nt     *NetworkTierError
		ipc    *IPConfigurationError
		ports  *ConflictingPortsConfigurationError
		subnet *InvalidSubnetConfigurationError
		unt    *UnsupportedNetworkTierError
		scheme *UnsupportedLoadBalancingSchemeError
		proto  *UnsupportedProtocolError
		xpn    *FirewallXPNError
	)
	return errors.As(err, &nt) || errors.As(err, &ipc) || IsIPOutOfRangeError(err) || IsIPSpaceExhaustedError(err) ||
		IsFirewallPortsLimitExceededError(err) || errors.As(err, &ports) || errors.As(err, &subnet) ||
		errors.As(err, &unt) || IsConstraintViolationError(err) || IsInternalForwardingRuleQuotaExceededError(err) ||
		errors.As(err, &scheme) || errors.As(err, &proto) || errors.As(err, &xpn) || errors.As(err, &u)
}

// googleapiText is an API error as googleapi.Error's Error() writes it
// for Compute Engine's one-error answers: "googleapi: Error <code>:
// <message>, <reason>".
func googleapiText(err error) string {
	var s interface{ Status() (int, string) }
	if !errors.As(err, &s) {
		return err.Error()
	}
	code, reason := s.Status()
	if reason == "" {
		return fmt.Sprintf("googleapi: Error %d: %s", code, err.Error())
	}
	return fmt.Sprintf("googleapi: Error %d: %s, %s", code, err.Error(), reason)
}

// ruleInsertError is a forwarding rule's failed insert.
type ruleInsertError struct {
	rel  string
	body map[string]any
	err  error
}

func (e *ruleInsertError) Error() string { return fmt.Sprintf("create %s: %v", e.rel, e.err) }
func (e *ruleInsertError) Unwrap() error { return e.err }

// l4RuleError is a sync's error as ingress-gce's L4 controllers return
// it: a forwarding rule's failed insert as ensureIPv4ForwardingRule
// returns it (an address in use is an IPConfigurationError, whose
// internal rule's reason is the API's text and external rule's a fixed
// message; conflicting ports a ConflictingPortsConfigurationError); any
// other error as it is.
func l4RuleError(err error) error {
	var ri *ruleInsertError
	if !errors.As(err, &ri) {
		return err
	}
	ip := ""
	if v, ok := ri.body["IPAddress"]; ok && v != nil {
		ip = fmt.Sprint(v)
	}
	switch {
	case isAddressAlreadyInUseError(ri.err) && fmt.Sprint(ri.body["loadBalancingScheme"]) == "EXTERNAL":
		return &IPConfigurationError{IP: ip, Reason: addressAlreadyInUseMessageExternal}
	case isAddressAlreadyInUseError(ri.err):
		return &IPConfigurationError{IP: ip, Reason: googleapiText(ri.err)}
	case isConflictingPortsError(ri.err):
		pr := ""
		if v, ok := ri.body["portRange"]; ok && v != nil {
			pr = fmt.Sprint(v)
		}
		return &ConflictingPortsConfigurationError{Ports: pr, Reason: googleapiText(ri.err)}
	}
	return err
}
