package main

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"

	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// TestGKERecords (#2350, round 6): Cloud DNS for GKE's records of a
// ClusterIP, a dual-stack, a headless and an ExternalName Service, and
// additive VPC scope's headless Services alone.
func TestGKERecords(t *testing.T) {
	var svcs []k8sDNSService
	if err := json.Unmarshal([]byte(`[
	 {"metadata":{"name":"web","namespace":"default"},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.5","clusterIPs":["10.96.0.5"],
	  "ports":[{"name":"http","port":80,"protocol":"TCP"},{"port":81}]}},
	 {"metadata":{"name":"dual","namespace":"default"},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.6","clusterIPs":["10.96.0.6","fd00::6"]}},
	 {"metadata":{"name":"db","namespace":"data"},"spec":{"type":"ClusterIP","clusterIP":"None","ports":[{"name":"pg","port":5432,"protocol":"TCP"}]}},
	 {"metadata":{"name":"ext","namespace":"default"},"spec":{"type":"ExternalName","externalName":"example.com"}}]`), &svcs); err != nil {
		t.Fatal(err)
	}
	var slices []k8sEndpointSlice
	if err := json.Unmarshal([]byte(`[
	 {"metadata":{"namespace":"data","labels":{"kubernetes.io/service-name":"db"}},"addressType":"IPv4",
	  "endpoints":[{"addresses":["10.20.0.7"],"hostname":"db-0","conditions":{"ready":true}},
	               {"addresses":["10.20.0.8"],"conditions":{"ready":true}},
	               {"addresses":["10.20.0.9"],"conditions":{"ready":false}}],
	  "ports":[{"name":"pg","port":5432,"protocol":"TCP"}]}]`), &slices); err != nil {
		t.Fatal(err)
	}
	recs, ptrs := gkeRecords("vpc.example", false, svcs, slices)
	var got []string
	for _, r := range recs {
		got = append(got, r.Name+" "+r.Type+" "+strings.Join(r.Rrdatas, ","))
	}
	want := []string{
		"_http._tcp.web.default.svc.vpc.example. SRV 0 100 80 web.default.svc.vpc.example.",
		"_pg._tcp.db.data.svc.vpc.example. SRV 0 100 5432 10-20-0-8.db.data.svc.vpc.example.,0 100 5432 db-0.db.data.svc.vpc.example.",
		"10-20-0-8.db.data.svc.vpc.example. A 10.20.0.8",
		"db-0.db.data.svc.vpc.example. A 10.20.0.7",
		"db.data.svc.vpc.example. A 10.20.0.7,10.20.0.8",
		"dual.default.svc.vpc.example. A 10.96.0.6",
		"dual.default.svc.vpc.example. AAAA fd00::6",
		"ext.default.svc.vpc.example. CNAME example.com.",
		"web.default.svc.vpc.example. A 10.96.0.5",
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if ptrs["10.20.0.7"] != "db-0.db.data.svc.vpc.example." || ptrs["10.96.0.5"] != "web.default.svc.vpc.example." ||
		ptrs["fd00::6"] != "dual.default.svc.vpc.example." || ptrs["10.20.0.9"] != "" || len(ptrs) != 5 {
		t.Fatalf("PTRs: %v", ptrs)
	}
	recs, ptrs = gkeRecords("add.example", true, svcs, slices)
	for _, r := range recs {
		if !strings.Contains(r.Name, "db.data.svc.add.example.") {
			t.Errorf("additive VPC scope has %s %s", r.Name, r.Type)
		}
	}
	if len(ptrs) != 2 {
		t.Errorf("additive VPC scope's PTRs: %v", ptrs)
	}
	cl := gke.DNSCluster{Name: "projects/p/locations/us-central1-c/clusters/c1", Project: "p", Network: "projects/p/global/networks/default",
		DNS: &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS, ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE, AdditiveVpcScopeDnsDomain: "add.example"}}
	z, ok := gkeZoneSpec(cl, svcs, slices)
	if !ok || !strings.HasSuffix(z.Zone, "-dns-vpc") || z.DNSName != "add.example." || !strings.HasPrefix(z.Policy, "gke-") {
		t.Fatalf("additive zone: %+v", z)
	}
	cl.DNS = &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS, ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}
	if _, ok := gkeZoneSpec(cl, svcs, slices); ok {
		t.Fatal("cluster scope alone has a VPC zone")
	}
}
