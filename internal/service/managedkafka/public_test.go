package managedkafka

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCheckPublicRanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ranges []string
		ok     bool
	}{
		{[]string{"203.0.113.0/24", "198.51.100.0/24"}, true},
		{[]string{"8.8.8.8/32"}, true},
		{nil, false},
		{[]string{"8.0.0.0/8"}, false},                // larger than a /16
		{[]string{"10.1.0.0/16"}, false},              // not publicly routable
		{[]string{"2001:db8::/48"}, false},            // IPv6
		{[]string{"8.8.8.1/24"}, false},               // host bits
		{[]string{"8.8.0.0/16", "8.8.8.0/24"}, false}, // overlap
		// Google's VPC table of private ranges, but RFC 5737's.
		{[]string{"192.0.2.0/24"}, true},
		{[]string{"172.16.0.0/16"}, false},
		{[]string{"192.168.4.0/24"}, false},
		{[]string{"100.64.0.0/16"}, false},
		{[]string{"192.0.0.0/24"}, false},
		{[]string{"192.88.99.0/24"}, false},
		{[]string{"198.18.0.0/16"}, false},
		{[]string{"240.0.0.0/16"}, false},
		{[]string{"224.0.0.0/16"}, false},
		{[]string{"169.254.0.0/16"}, false},
		{[]string{"127.0.0.0/16"}, false},
		{[]string{"0.0.0.0/16"}, false},
		{[]string{"255.255.255.255/32"}, false},
	} {
		if err := checkPublicRanges(tc.ranges); (err == nil) != tc.ok {
			t.Errorf("%v: %v", tc.ranges, err)
		} else if err != nil && status.Code(err) != codes.InvalidArgument {
			t.Errorf("%v: %v", tc.ranges, err)
		}
	}
	many := make([]string, 501)
	for i := range many {
		many[i] = net.IPv4(8, byte(i>>8), byte(i), 0).String() + "/24"
	}
	if checkPublicRanges(many) == nil {
		t.Error("501 ranges")
	}
}

func TestFrontAdmits(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, &fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}})
	c := createAndWait(t, s, "c1")
	f := &Front{srv: s}
	addr := func(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 5} }
	for _, ip := range []string{"127.0.0.1", "10.0.0.5", "192.168.1.9", "172.18.0.2"} {
		if !f.admits(c.GetName(), addr(ip)) {
			t.Errorf("a private address, %s, is refused", ip)
		}
	}
	if f.admits(c.GetName(), addr("8.8.8.8")) {
		t.Error("a public address reaches a private cluster")
	}
	s.mu.Lock()
	s.clusters[c.GetName()].Spec.Public = true
	s.clusters[c.GetName()].Spec.PublicRanges = []string{"8.8.8.0/24"}
	s.mu.Unlock()
	if !f.admits(c.GetName(), addr("8.8.8.8")) || f.admits(c.GetName(), addr("9.9.9.9")) {
		t.Error("a public cluster's ranges")
	}
}

func TestDiscoveryRecords(t *testing.T) {
	t.Parallel()
	d := "c.us-central1.managedkafka.p.cloud.goog"
	for _, tc := range []struct{ brokers, want int }{{3, 1}, {29, 1}, {30, 2}, {59, 2}, {60, 3}} {
		got := DiscoveryRecords(Spec{Domain: d, Brokers: tc.brokers})
		if len(got) != tc.want || got[0] != "discovery-1."+d {
			t.Errorf("%d brokers: %v", tc.brokers, got)
		}
	}
}

func TestDiskRules(t *testing.T) {
	t.Parallel()
	spec := sized(Spec{}, testCluster("p").GetCapacityConfig()) // 3 brokers of 1 vCPU
	if defaultDiskGiB(spec) != 100 || effectiveDisk(spec, 0) != 100 || effectiveDisk(spec, 300) != 300 {
		t.Errorf("default disk: %d", defaultDiskGiB(spec))
	}
	for _, tc := range []struct {
		gib, current int64
		ok           bool
	}{{100, 0, true}, {99, 0, false}, {MaxBrokerDiskGiB, 0, true}, {MaxBrokerDiskGiB + 1, 0, false}, {200, 300, false}} {
		if err := checkDisk(tc.gib, spec, tc.current); (err == nil) != tc.ok {
			t.Errorf("%d GiB over %d: %v", tc.gib, tc.current, err)
		}
	}
}

// The JSON API serves public clusters and the brokers' disk as the
// discovery document publishes them, and as gcloud updates them.
func TestRESTPublicClusterAndDisk(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, &fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}})
	srv := httptest.NewServer(NewRESTHandler(s))
	defer srv.Close()
	call := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	wait := func(op map[string]any) {
		name, _ := op["name"].(string)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.WaitDone(ctx, name)
	}
	const parent = "/v1/projects/p/locations/us-central1/clusters"
	body := func(access, extra string) string {
		return `{"capacityConfig":{"vcpuCount":"3","memoryBytes":"3221225472"},"gcpConfig":{"accessConfig":{"networkConfigs":[{"subnet":"projects/p/regions/us-central1/subnetworks/default"}]` +
			access + `}}` + extra + `}`
	}
	if code, m := call("POST", parent+"?clusterId=bad", body(`,"publicClusterConfig":{}`, "")); code != http.StatusBadRequest {
		t.Errorf("a public cluster without ranges: %d %v", code, m)
	}
	if code, m := call("POST", parent+"?clusterId=small", body("", `,"brokerCapacityConfig":{"diskSizeGib":"50"}`)); code != http.StatusBadRequest {
		t.Errorf("a 50 GiB disk: %d %v", code, m)
	}
	code, op := call("POST", parent+"?clusterId=pub", body(`,"publicClusterConfig":{"allowedSourceIpRanges":["203.0.113.0/24"]}`, `,"brokerCapacityConfig":{"diskSizeGib":"200"}`))
	if code != http.StatusOK {
		t.Fatalf("create: %d %v", code, op)
	}
	wait(op)
	_, c := call("GET", parent+"/pub?view=CLUSTER_VIEW_FULL", "")
	js, _ := json.Marshal(c)
	for _, want := range []string{`"allowedSourceIpRanges":["203.0.113.0/24"]`, `"brokerCapacityConfig":{"diskSizeGib":"200"}`,
		`"effectiveCapacityConfig":{"brokerCount":"3","brokerDiskSizeGib":"200"}`, `"publicClusterDetails":{`, `"networkConfigs"`} {
		if !strings.Contains(string(js), want) {
			t.Errorf("the full view has no %s: %s", want, js)
		}
	}
	_, c = call("GET", parent+"/pub", "")
	if c["effectiveCapacityConfig"] != nil {
		t.Errorf("the basic view has the effective capacity: %v", c)
	}
	// gcloud's --allowed-source-ip-ranges, --broker-disk, then
	// --no-public-cluster.
	code, op = call("PATCH", parent+"/pub?updateMask=gcpConfig.accessConfig.publicClusterConfig,brokerCapacityConfig.diskSizeGib",
		`{"gcpConfig":{"accessConfig":{"publicClusterConfig":{"allowedSourceIpRanges":["198.51.100.0/24"]}}},"brokerCapacityConfig":{"diskSizeGib":"300"}}`)
	if code != http.StatusOK {
		t.Fatalf("update: %d %v", code, op)
	}
	wait(op)
	_, c = call("GET", parent+"/pub?view=CLUSTER_VIEW_FULL", "")
	js, _ = json.Marshal(c)
	if !strings.Contains(string(js), `"allowedSourceIpRanges":["198.51.100.0/24"]`) || !strings.Contains(string(js), `"brokerDiskSizeGib":"300"`) ||
		!strings.Contains(string(js), `"networkConfigs"`) {
		t.Errorf("after the update: %s", js)
	}
	if code, m := call("PATCH", parent+"/pub?updateMask=brokerCapacityConfig.diskSizeGib", `{"brokerCapacityConfig":{"diskSizeGib":"250"}}`); code != http.StatusBadRequest {
		t.Errorf("a smaller disk: %d %v", code, m)
	}
	code, op = call("PATCH", parent+"/pub?updateMask=gcpConfig.accessConfig.publicClusterConfig", `{}`)
	if code != http.StatusOK {
		t.Fatalf("--no-public-cluster: %d %v", code, op)
	}
	wait(op)
	_, c = call("GET", parent+"/pub", "")
	js, _ = json.Marshal(c)
	if strings.Contains(string(js), "publicCluster") {
		t.Errorf("after --no-public-cluster: %s", js)
	}
}
