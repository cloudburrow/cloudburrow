package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// TestGKELoadBalancerServices (#2350, round 7): which Services get a
// target pool-based load balancer, its name, and the PTR of its address.
func TestGKELoadBalancerServices(t *testing.T) {
	var svcs []k8sService
	if err := json.Unmarshal([]byte(`[
	 {"metadata":{"name":"web","namespace":"default","uid":"0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"},
	  "spec":{"type":"LoadBalancer","clusterIP":"10.96.0.5","clusterIPs":["10.96.0.5"],"ports":[{"port":443,"protocol":"TCP"},{"port":80}]},
	  "status":{"loadBalancer":{"ingress":[{"ip":"203.0.113.7"}]}}},
	 {"metadata":{"name":"ilb","namespace":"default","uid":"u2","annotations":{"networking.gke.io/load-balancer-type":"Internal"}},
	  "spec":{"type":"LoadBalancer","ports":[{"port":80}]}},
	 {"metadata":{"name":"rbs","namespace":"default","uid":"u3","annotations":{"cloud.google.com/l4-rbs":"enabled"}},
	  "spec":{"type":"LoadBalancer","ports":[{"port":80}]}},
	 {"metadata":{"name":"legacy","namespace":"default","uid":"u4"},
	  "spec":{"type":"LoadBalancer","loadBalancerClass":"networking.gke.io/l4-regional-external-legacy","ports":[{"port":80}]}},
	 {"metadata":{"name":"udp","namespace":"default","uid":"u5"},"spec":{"type":"LoadBalancer","ports":[{"port":53,"protocol":"UDP"}]}},
	 {"metadata":{"name":"cip","namespace":"default","uid":"u6"},"spec":{"type":"ClusterIP","ports":[{"port":80}]}}]`), &svcs); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, sv := range svcs {
		if gkeLBWanted(sv) {
			got = append(got, sv.Metadata.Name)
		}
	}
	if strings.Join(got, ",") != "web,legacy" {
		t.Fatalf("wanted: %v", got)
	}
	if n := gkeLBName(svcs[0].Metadata.UID); n != "a0a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5" || len(n) != 32 {
		t.Fatalf("name %q", n)
	}
	if p := gkeLBPorts(svcs[0]); len(p) != 2 || p[0] != 80 || p[1] != 443 {
		t.Fatalf("ports %v", p)
	}
	_, ptrs := gkeRecords("cluster.local", false, svcs[:1], nil)
	if ptrs["203.0.113.7"] != "web.default.svc.cluster.local." {
		t.Fatalf("PTRs: %v", ptrs)
	}
	svcs[0].Status.LoadBalancer.Ingress[0].IP = "127.0.0.1"
	if _, ptrs := gkeRecords("cluster.local", false, svcs[:1], nil); ptrs["127.0.0.1"] != "" {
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
	var svcs []k8sService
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
