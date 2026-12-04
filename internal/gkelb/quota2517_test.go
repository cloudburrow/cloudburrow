package gkelb_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// netRule is a Cloud Quotas preference of 1 for one network's internal
// forwarding rules quota, by its network_id.
type netRule struct{ id string }

func (p netRule) Value(project, service, quotaID string, dims map[string]string) (int64, bool) {
	return 1, service == "compute.googleapis.com" && quotaID == compute.InternalRulesQuotaID && dims["network_id"] == p.id
}

// INTERNAL_FORWARDING_RULES_PER_NETWORK is per VPC network (#2517): a
// preference for one network_id limits that network alone, and the
// quota's usage, for Cloud Quotas' safety check, is the network's count,
// or the busiest network's without the dimension.
func TestInternalForwardingRuleQuotaPerNetwork2517(t *testing.T) {
	s, _ := fixture(t)
	r := &gkelb.Reconciler{API: s}
	id := fmt.Sprint(get(t, s, nw)["id"])
	if _, err := s.Call(http.MethodPost, cluster.Project, "global/networks", nil, map[string]any{"name": "other", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	other := fmt.Sprint(get(t, s, "projects/proj/global/networks/other")["id"])
	quotalimit.Use(netRule{other})
	mk := func(name, uid string, port int) gkelb.Service {
		return gkelb.Service{Namespace: "default", Name: name, UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f" + uid, Internal: true,
			Ports: []gkelb.Port{{Protocol: "TCP", Port: port, NodePort: 30000 + port}}}
	}
	svcs := []gkelb.Service{mk("a", "f1", 80), mk("b", "f2", 81)}
	res, _, _ := r.Sync(cluster, nodeList, svcs, nil)
	if res["default/a"].Err != nil || res["default/b"].Err != nil {
		t.Fatalf("another network's preference limited this one: %v, %v", res["default/a"].Err, res["default/b"].Err)
	}
	quotalimit.Use(netRule{id})
	t.Cleanup(func() { quotalimit.Use(nil) })
	res, _, _ = r.Sync(cluster, nodeList, append(svcs, mk("c", "f3", 82)), nil)
	if err := res["default/c"].Err; !gkelb.IsInternalForwardingRuleQuotaExceededError(err) {
		t.Fatalf("past this network's preference: %v", err)
	}
	for _, c := range []struct {
		dims map[string]string
		want int64
	}{{map[string]string{"network_id": id}, 2}, {map[string]string{"network_id": other}, 0}, {nil, 2}} {
		if got := s.InternalRulesQuotaUsage(cluster.Project, c.dims); got != c.want {
			t.Errorf("usage in %v: %d, want %d", c.dims, got, c.want)
		}
	}
}
