package gkelb_test

import (
	"net/http"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// oneRule is a Cloud Quotas preference of 1 for the internal forwarding
// rules quota.
type oneRule struct{}

func (oneRule) Value(project, service, quotaID string, dims map[string]string) (int64, bool) {
	return 1, service == "compute.googleapis.com" && quotaID == compute.InternalRulesQuotaID
}

// Compute Engine enforces INTERNAL_FORWARDING_RULES_PER_NETWORK (#2511):
// past the quota an INTERNAL rule is Google's 403 QUOTA_EXCEEDED, which
// ingress-gce's IsInternalForwardingRuleQuotaExceededError tells and
// counts as the user's; an external rule does not count.
func TestInternalForwardingRuleQuota2511(t *testing.T) {
	s, _ := fixture(t)
	r := &gkelb.Reconciler{API: s}
	quotalimit.Use(oneRule{})
	t.Cleanup(func() { quotalimit.Use(nil) })
	mk := func(name, uid string, port int, internal bool) gkelb.Service {
		return gkelb.Service{Namespace: "default", Name: name, UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f" + uid, RBS: !internal, Internal: internal,
			Ports: []gkelb.Port{{Protocol: "TCP", Port: port, NodePort: 30000 + port}}}
	}
	res, _, _ := r.Sync(cluster, nodeList, []gkelb.Service{mk("a", "a1", 80, true), mk("b", "a2", 81, true), mk("x", "a3", 82, false)}, nil)
	if res["default/a"].Err != nil || res["default/x"].Err != nil {
		t.Fatalf("within the quota: %v, %v", res["default/a"].Err, res["default/x"].Err)
	}
	err := res["default/b"].Err
	if code(err) != http.StatusForbidden || !gkelb.IsInternalForwardingRuleQuotaExceededError(err) || !gkelb.IsUserError(err) {
		t.Fatalf("past the quota: %v (status %d), want 403 QUOTA_EXCEEDED", err, code(err))
	}
	const want = "QUOTA_EXCEEDED - Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded.  Limit: 1.0 globally."
	if _, err := s.Call(http.MethodPost, cluster.Project, "regions/us-central1/forwardingRules", nil, map[string]any{"name": "direct",
		"loadBalancingScheme": "INTERNAL", "backendService": res["default/a"].Annotations["service.kubernetes.io/backend-service"], "network": nw,
		"subnetwork": sub, "ports": []any{"90"}}); err == nil || err.Error() != want {
		t.Errorf("a direct insert: %v, want %q", err, want)
	}
	// The default is 500.
	quotalimit.Use(nil)
	res, _, _ = r.Sync(cluster, nodeList, []gkelb.Service{mk("a", "a1", 80, true), mk("b", "a2", 81, true)}, nil)
	if res["default/b"].Err != nil {
		t.Errorf("within the default quota: %v", res["default/b"].Err)
	}
}
