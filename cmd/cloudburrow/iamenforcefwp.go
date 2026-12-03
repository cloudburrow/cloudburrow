package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// IAM on firewall policies (#2359). A hierarchical policy
// (locations/global/firewallPolicies/ID) keeps its own allow policy, which
// applies beside its folder's or organization's and their ancestors' (its
// name shows no parent, so the policy's parent is looked up); its methods
// are checked as iameval.ComputeHierarchicalPolicyChecks lists them. A
// network firewall policy's association also needs
// compute.networks.setFirewallPolicy on the network it attaches to or
// detaches from (networkFirewallPolicies.addAssociation and
// removeAssociation, regionNetworkFirewallPolicies' too, re-read
// 2026-12-02).
func useComputeFirewallPolicyIAM(e *iameval.Enforcer, svc *computeService) {
	if e.Scopes == nil {
		e.Scopes = map[string]func(string) iameval.Scope{}
	}
	e.Scopes[iameval.Compute.Name] = func(resource string) iameval.Scope {
		if !strings.HasPrefix(resource, "locations/global/firewallPolicies/") {
			return iameval.Scope{}
		}
		api := svc.API()
		if api == nil {
			return iameval.Scope{}
		}
		return iameval.Scope{Parent: api.FirewallPolicyParent(resource)}
	}
	prev := svc.wrapJSON
	svc.wrapJSON = func(next http.Handler) http.Handler {
		h := computeFirewallPolicyChecks(e, svc, next)
		if prev != nil {
			h = prev(h)
		}
		return h
	}
}

// computeNetworkAssocPath is a network firewall policy's addAssociation or
// removeAssociation.
var computeNetworkAssocPath = regexp.MustCompile(`^/compute/v1/(projects/([^/]+)/(?:global|regions/[^/]+)/firewallPolicies/[^/]+)/(addAssociation|removeAssociation)$`)

// computeFirewallPolicyChecks checks firewall policies' methods beyond
// ComputeJSON's (useComputeFirewallPolicyIAM). A hierarchical policy's
// call is checked here and then served without ComputeJSON's table, which
// has no rows for it.
func computeFirewallPolicyChecks(e *iameval.Enforcer, svc *computeService, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e == nil || e.On == nil || !e.On() || svc == nil {
			next.ServeHTTP(w, r)
			return
		}
		bearer := iameval.Bearer(r.Header.Get("Authorization"))
		authorize := func(checks []iameval.ComputeHierarchicalPolicyCheck) bool {
			for _, c := range checks {
				if err := e.Authorize(r.Context(), iameval.Compute, bearer, c.Permission, c.Resource); err != nil {
					iameval.WriteJSONStatus(w, err)
					return false
				}
			}
			return true
		}
		if g := computeNetworkAssocPath.FindStringSubmatch(r.URL.Path); g != nil && r.Method == http.MethodPost {
			if target := computeAssocTarget(r, svc, g[1], g[3]); target != "" {
				if !authorize([]iameval.ComputeHierarchicalPolicyCheck{{Permission: "compute.networks.setFirewallPolicy", Resource: target}}) {
					return
				}
			}
			next.ServeHTTP(w, r)
			return
		}
		g := iameval.ComputeHierarchicalPolicyPath.FindStringSubmatch(r.URL.Path)
		if g == nil || g[2] == "testIamPermissions" {
			next.ServeHTTP(w, r)
			return
		}
		id, verb := g[1], g[2]
		var target string
		if verb == "addAssociation" || verb == "removeAssociation" {
			target = computeAssocTarget(r, svc, "locations/global/firewallPolicies/"+id, verb)
		}
		checks, ok := iameval.ComputeHierarchicalPolicyChecks(r.Method, id, verb, r.URL.Query().Get, target)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if !authorize(checks) {
			return
		}
		// Served past ComputeJSON's table (the outer wrapper), which
		// would otherwise not match these paths anyway.
		next.ServeHTTP(w, r)
	})
}

// computeAssocTarget is the attachment target, as a relative name, of an
// addAssociation (its body's) or removeAssociation (the named
// association's) of the firewall policy rel; "" when it names none.
func computeAssocTarget(r *http.Request, svc *computeService, rel, verb string) string {
	if verb == "addAssociation" {
		var b struct {
			AttachmentTarget string `json:"attachmentTarget"`
		}
		if json.Unmarshal(readBody(r), &b) != nil || b.AttachmentTarget == "" {
			return ""
		}
		return compute.FirewallPolicyTargetRel(b.AttachmentTarget)
	}
	api := svc.API()
	if api == nil {
		return ""
	}
	return api.FirewallPolicyAssociationTarget(rel, r.URL.Query().Get("name"))
}
