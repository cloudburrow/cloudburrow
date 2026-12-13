package gkelb_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// A Service its work queue does not sync (Skip, #2587) keeps what its
// last sync kept, and Sync makes no call for it but its network endpoint
// groups' nodes, which ingress-gce's NEG controller keeps apart from the
// L4 controllers' queues.
func TestSkippedServiceKeepsItsLoadBalancer2587(t *testing.T) {
	s, _ := fixture(t)
	api := &counting{API: s}
	r := &gkelb.Reconciler{API: api}
	mk := func(name string, i int, internal bool) gkelb.Service {
		return gkelb.Service{Namespace: "default", Name: name, UID: fmt.Sprintf("6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f7%d", i), Internal: internal, RBS: !internal,
			Ports: []gkelb.Port{{Protocol: "TCP", Port: 80 + i, NodePort: 30080 + i}}}
	}
	svcs := []gkelb.Service{mk("ilb", 0, true), mk("rbs", 1, false)}
	res, made, _ := r.Sync(cluster, nodeList, svcs, nil)
	rbs := res["default/rbs"]
	if rbs.Err != nil || res["default/ilb"].Err != nil || len(rbs.Held) == 0 || rbs.Skipped {
		t.Fatalf("first sync: %+v, %v", rbs, res["default/ilb"].Err)
	}
	for _, rel := range rbs.Held {
		if !strings.Contains(strings.Join(made, ","), rel) {
			t.Fatalf("held %s is not among what Sync holds", rel)
		}
	}
	// A third node, in us-central1-a.
	st := s.SetGKENodes([]compute.GKENode{
		{Name: "gke-c-pool-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: "projects/proj/locations/us-central1/clusters/c", Pool: "pool", Tags: []string{"gke-c-12345678-node"}},
		{Name: "gke-c-pool-2", Project: "proj", Zone: "us-central1-b", Network: nw, Subnetwork: sub, Cluster: "projects/proj/locations/us-central1/clusters/c", Pool: "pool", Tags: []string{"gke-c-12345678-node"}},
		{Name: "gke-c-pool-3", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: "projects/proj/locations/us-central1/clusters/c", Pool: "pool", Tags: []string{"gke-c-12345678-node"}},
	})
	if len(st) != 3 {
		t.Fatalf("nodes %v", st)
	}
	three := append(append([]gkelb.Node{}, nodeList...), gkelb.Node{Name: "gke-c-pool-3", Zone: "us-central1-a"})
	skipped := svcs[1]
	skipped.Skip, skipped.Held = true, rbs.Held
	api.writes = nil
	res, again, _ := r.Sync(cluster, three, []gkelb.Service{svcs[0], skipped}, made)
	if got := res["default/rbs"]; !got.Skipped || got.Err != nil || got.Mode != gkelb.ModeNetLBRBS {
		t.Fatalf("skipped Service's result %+v", got)
	}
	if strings.Join(again, ",") != strings.Join(made, ",") {
		t.Fatalf("held %v, want %v as before", again, made)
	}
	names := map[string]bool{}
	for _, rel := range rbs.Held {
		names[rel[strings.LastIndex(rel, "/")+1:]] = true
	}
	attached := false
	for _, w := range api.writes {
		name := w[strings.LastIndex(w, "/")+1:]
		if strings.HasSuffix(w, "/attachNetworkEndpoints") {
			p := strings.TrimSuffix(w, "/attachNetworkEndpoints")
			name = p[strings.LastIndex(p, "/")+1:]
			if names[name] && strings.Contains(w, "zones/us-central1-a/") {
				attached = true
				continue
			}
		}
		if names[name] {
			t.Errorf("the skipped Service's %s was written: %s", name, w)
		}
	}
	if !attached {
		t.Errorf("the skipped Service's us-central1-a NEG did not take the new node: %v", api.writes)
	}
	// Synced again (its next enqueue), it keeps the same resources.
	res, last, _ := r.Sync(cluster, three, svcs, again)
	if res["default/rbs"].Err != nil || res["default/rbs"].Skipped || strings.Join(last, ",") != strings.Join(again, ",") {
		t.Fatalf("the next sync: %+v, held %v", res["default/rbs"], last)
	}
}

// A skipped Service that no longer exists is not in svcs: what it held
// is deleted as any Service's is.
func TestSkippedServiceGoneIsDeleted2587(t *testing.T) {
	s, _ := fixture(t)
	r := &gkelb.Reconciler{API: s}
	sv := gkelb.Service{Namespace: "default", Name: "rbs", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f81", RBS: true,
		Ports: []gkelb.Port{{Protocol: "TCP", Port: 80, NodePort: 30080}}}
	_, made, _ := r.Sync(cluster, nodeList, []gkelb.Service{sv}, nil)
	if _, left, _ := r.Sync(cluster, nodeList, nil, made); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// ingress-gce's L4 controllers parse the source ranges before their
// nodes' firewall rules (pkg/l4/utils/sourceranges.go, v1.44.2): an entry
// that is no IP range is the user's error, and so is an empty
// service.beta.kubernetes.io/load-balancer-source-ranges annotation,
// which the API server takes; cloud-provider's legacy load balancers take
// that one as everything (#2587).
func TestSourceRangesUserErrors2587(t *testing.T) {
	s, _ := fixture(t)
	r := &gkelb.Reconciler{API: s}
	mk := func(name string, i int, rbs bool) gkelb.Service {
		return gkelb.Service{Namespace: "default", Name: name, UID: fmt.Sprintf("6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f9%d", i), RBS: rbs,
			Ports: []gkelb.Port{{Protocol: "TCP", Port: 80 + i, NodePort: 30080 + i}}}
	}
	empty := mk("empty", 0, true)
	empty.SourceRangesAnnotationSet = true
	bad := mk("bad", 1, true)
	bad.SourceRangesAnnotation, bad.SourceRangesAnnotationSet, bad.SourceRanges = "10.0.0.0/8, nope", true, []string{"10.0.0.0/8", "nope"}
	spec := mk("spec", 2, true)
	spec.SourceRanges, spec.SourceRangesFromSpec = []string{" 10.0.0.0/33"}, true
	// The spec's ranges win over the annotation's, whatever it holds.
	both := mk("both", 3, true)
	both.SourceRanges, both.SourceRangesFromSpec, both.SourceRangesAnnotation, both.SourceRangesAnnotationSet = []string{"10.0.0.0/8"}, true, "", true
	legacy := mk("legacy", 4, false)
	legacy.SourceRangesAnnotationSet = true
	res, _, _ := r.Sync(cluster, nodeList, []gkelb.Service{empty, bad, spec, both, legacy}, nil)
	const ann = "Service annotation service.beta.kubernetes.io/load-balancer-source-ranges: "
	const tail = " is not valid. Expecting a comma-separated list of source IP ranges. For example, 10.0.0.0/24,192.168.2.0/24"
	for _, c := range []struct {
		key, want string
	}{
		{"default/empty", ann + tail},
		{"default/bad", ann + "10.0.0.0/8, nope" + tail},
		{"default/spec", "service.Spec.LoadBalancerSourceRanges: [10.0.0.0/33] is not valid. Expecting a list of IP ranges. For example, 10.0.0.0/24. Error msg: invalid CIDR address: 10.0.0.0/33"},
	} {
		err := res[c.key].Err
		if err == nil || err.Error() != c.want || !gkelb.IsUserError(err) {
			t.Errorf("%s: %v (user error %v), want %q", c.key, err, gkelb.IsUserError(err), c.want)
		}
	}
	for _, k := range []string{"default/both", "default/legacy"} {
		if err := res[k].Err; err != nil {
			t.Errorf("%s: %v", k, err)
		}
	}
	// The forwarding rule is made before the check, as ingress-gce makes
	// it before its nodes' firewall rules.
	if len(res["default/empty"].Held) == 0 {
		t.Error("the failed sync kept nothing")
	}
	var specErr *gkelb.InvalidLoadBalancerSourceRangesSpecError
	if !errors.As(res["default/spec"].Err, &specErr) {
		t.Errorf("spec: %T", res["default/spec"].Err)
	}
}
