package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// TestGKELoadBalancerPTR (#2350, round 7): a LoadBalancer Service's load
// balancer address (its status, which gkeservicelb.go's controller, #2365,
// writes) has a PTR to the Service's name; a loopback address (an
// ephemeral external address here) has none.
func TestGKELoadBalancerPTR(t *testing.T) {
	var svcs []k8sDNSService
	if err := json.Unmarshal([]byte(`[
	 {"metadata":{"name":"web","namespace":"default","uid":"0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"},
	  "spec":{"type":"LoadBalancer","clusterIP":"10.96.0.5","clusterIPs":["10.96.0.5"],"ports":[{"port":443,"protocol":"TCP"},{"port":80}]},
	  "status":{"loadBalancer":{"ingress":[{"ip":"203.0.113.7"}]}}}]`), &svcs); err != nil {
		t.Fatal(err)
	}
	_, ptrs := gkeRecords("cluster.local", false, svcs, nil)
	if ptrs["203.0.113.7"] != "web.default.svc.cluster.local." {
		t.Fatalf("PTRs: %v", ptrs)
	}
	svcs[0].Status.LoadBalancer.Ingress[0].IP = "127.0.0.1"
	if _, ptrs := gkeRecords("cluster.local", false, svcs, nil); ptrs["127.0.0.1"] != "" {
		t.Fatalf("loopback PTR: %v", ptrs)
	}
}

// TestGKEStubSpecs (#2350, round 7): kube-dns's stubDomains and
// upstreamNameservers become the cluster's forwarding zones.
func TestGKEStubSpecs(t *testing.T) {
	cl := gke.DNSCluster{Name: "projects/p1/locations/us-central1/clusters/c1", Project: "p1", Network: "projects/p1/global/networks/default"}
	out := gkeStubSpecs(cl, map[string][]string{"Corp.Example": {"10.0.0.53", "10.0.0.54:53", "fd00::1", "bad"}, "none.example": {"bad"}},
		[]string{"10.0.0.99"})
	if len(out) != 2 {
		t.Fatalf("specs: %+v", out)
	}
	if out[0].DNSName != "corp.example." || strings.Join(out[0].Forward, ",") != "10.0.0.53,10.0.0.54" || !out[0].ClusterBound ||
		!strings.HasPrefix(out[0].Zone, "gke-c1-") || strings.HasSuffix(out[0].Zone, "-dns") {
		t.Fatalf("stub: %+v", out[0])
	}
	if out[1].DNSName != "." || !strings.HasSuffix(out[1].Zone, "-upstream") || out[1].Forward[0] != "10.0.0.99" {
		t.Fatalf("upstream: %+v", out[1])
	}
}

// TestGKEHeadlessQuota (#2350, round 7): a headless Service's pods past
// 3,500 IPv4 addresses get no records.
func TestGKEHeadlessQuota(t *testing.T) {
	var svcs []k8sDNSService
	_ = json.Unmarshal([]byte(`[{"metadata":{"name":"h","namespace":"default"},"spec":{"type":"ClusterIP","clusterIP":"None"}}]`), &svcs)
	sl := k8sEndpointSlice{}
	sl.Metadata.Namespace = "default"
	sl.Metadata.Labels = map[string]string{"kubernetes.io/service-name": "h"}
	for i := 0; i < gkeHeadlessIPv4Quota+10; i++ {
		var ep struct {
			Addresses  []string `json:"addresses"`
			Hostname   string   `json:"hostname"`
			Conditions struct {
				Ready *bool `json:"ready"`
			} `json:"conditions"`
		}
		ep.Addresses = []string{fmt.Sprintf("10.%d.%d.%d", 20+i/65536, (i/256)%256, i%256)}
		sl.Endpoints = append(sl.Endpoints, ep)
	}
	_, ptrs := gkeRecords("cluster.local", false, svcs, []k8sEndpointSlice{sl})
	if len(ptrs) != gkeHeadlessIPv4Quota {
		t.Fatalf("%d PTRs; want %d", len(ptrs), gkeHeadlessIPv4Quota)
	}
}
