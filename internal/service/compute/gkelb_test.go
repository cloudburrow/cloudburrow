package compute

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
)

// gkeFakeLB also reaches Kubernetes Engine nodes: every node's port 80
// is one test server, the Service's.
type gkeFakeLB struct {
	*fakeLB
	svc   string
	asked []string
}

func (f *gkeFakeLB) GKENodeAddr(_ context.Context, node, group string, port int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, node+"|"+group)
	if port != 80 {
		return "", fmt.Errorf("no port %d", port)
	}
	return f.svc, nil
}

// TestGKENodeTargetPool (#2350, round 7): a target pool holds a
// Kubernetes Engine node's instance, reports it healthy, and its
// forwarding rule's traffic reaches the node through GKENodeAddr;
// GKENodeInstances and GKEPodZone name the cluster's nodes.
func TestGKENodeTargetPool(t *testing.T) {
	_, base, _ := lbFixture(t)
	f := &gkeFakeLB{fakeLB: base, svc: named(t, "svc").Listener.Addr().String()}
	s, err := New(Options{VMs: fakeVMs{}, LB: f})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	lbCall(t, s, "POST", "global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false})
	lbCall(t, s, "POST", "regions/us-central1/subnetworks", obj{"name": "sub", "network": "global/networks/vpc", "ipCidrRange": "10.0.0.0/24"})
	const cl = "projects/p/locations/us-central1/clusters/c"
	node := GKENode{Name: "gke-c-pool-1", Project: "p", Zone: "us-central1-a", Network: "projects/p/global/networks/vpc",
		Subnetwork: "projects/p/regions/us-central1/subnetworks/sub", Cluster: cl, Pool: "default-pool", Underlay: "172.18.0.5",
		PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14", Tags: []string{"gke-c-1234-node"}}
	other := node
	other.Name, other.Zone, other.Underlay, other.PodRange = "gke-c-pool-2", "us-central1-b", "172.18.0.6", "10.4.2.0/24"
	s.SetGKENodes([]GKENode{node, other})
	insts, tags := s.GKENodeInstances(cl)
	if strings.Join(insts, ",") != "projects/p/zones/us-central1-a/instances/gke-c-pool-1,projects/p/zones/us-central1-b/instances/gke-c-pool-2" ||
		strings.Join(tags, ",") != "gke-c-1234-node" {
		t.Fatalf("instances %v tags %v", insts, tags)
	}
	if z := s.GKEPodZone(cl, net.ParseIP("10.4.2.9")); z != "us-central1-b" {
		t.Fatalf("pod zone %q", z)
	}
	r := "regions/us-central1/"
	lbCall(t, s, "POST", r+"targetPools", obj{"name": "a1", "instances": []any{insts[0]}})
	lbCall(t, s, "POST", r+"forwardingRules", obj{"name": "a1", "target": r + "targetPools/a1", "portRange": "80", "IPProtocol": "TCP"})
	addr := str(lbCall(t, s, "GET", r+"forwardingRules/a1", nil), "cloudburrowAddress")
	if code, body, _ := get(t, http.DefaultClient, "http://"+addr+"/p"); code != 200 || !strings.HasPrefix(body, "svc ") {
		t.Fatalf("through the node: %d %q", code, body)
	}
	f.mu.Lock()
	asked := strings.Join(f.asked, ",")
	f.mu.Unlock()
	if !strings.Contains(asked, insts[0]+"|projects/p/regions/us-central1/targetPools/a1") {
		t.Fatalf("GKENodeAddr asked %q", asked)
	}
	h := lbCall(t, s, "POST", r+"targetPools/a1/getHealth", obj{"instance": insts[0]})
	if str(objOf(listOf(h["healthStatus"])[0]), "healthState") != "HEALTHY" {
		t.Fatalf("pool health: %v", h)
	}
	lbCall(t, s, "POST", r+"targetPools/a1/addInstance", obj{"instances": []any{obj{"instance": insts[1]}}})
	if _, err := s.Call("POST", "p", r+"targetPools/a1/addInstance", nil, obj{"instances": []any{obj{"instance": "zones/us-central1-a/instances/nope"}}}); err == nil {
		t.Fatal("an instance that is neither a VM nor a node: no error")
	}
}
