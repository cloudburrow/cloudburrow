package compute

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDataflowWorkerGateway (#2266): a Dataflow job's gateway takes an
// address of its subnetwork that no VM has, carries the tag dataflow and
// the job's service account, and is a member of the network: a VM's
// ingress rule with sourceServiceAccounts naming the account (or
// sourceTags dataflow) admits the gateway's address, one naming another
// account does not; the gateway's own ruleset forwards its tunnel's
// packets onto the network under the network's egress rules that apply to
// the workers (targetServiceAccounts, targetTags) and translates them to
// its address. Cloud Run's SetGateways keeps it, Gateways leaves it out;
// the network's names and ranges are answered for the workers; dropped,
// its address is free.
func TestDataflowWorkerGateway(t *testing.T) {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	call := func(method, path string, body obj) {
		t.Helper()
		if _, err := s.Call(method, "df", path, nil, body); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	call("POST", "global/networks", obj{"name": "dfnet", "autoCreateSubnetworks": false})
	call("POST", "regions/us-central1/subnetworks", obj{"name": "dfsub", "network": "global/networks/dfnet", "ipCidrRange": "10.30.0.0/24"})
	call("POST", "zones/us-central1-a/instances", obj{"name": "broker", "machineType": "zones/us-central1-a/machineTypes/e2-small",
		"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{obj{"network": "global/networks/dfnet", "subnetwork": "regions/us-central1/subnetworks/dfsub"}}})
	sa := "df-worker@df.iam.gserviceaccount.com"
	call("POST", "global/firewalls", obj{"name": "by-account", "network": "global/networks/dfnet", "sourceServiceAccounts": []any{sa},
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"9092"}}}})
	call("POST", "global/firewalls", obj{"name": "other-account", "network": "global/networks/dfnet", "sourceServiceAccounts": []any{"other@df.iam.gserviceaccount.com"},
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"9093"}}}})
	call("POST", "global/firewalls", obj{"name": "by-tag", "network": "global/networks/dfnet", "sourceTags": []any{DataflowWorkerTag},
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"9094"}}}})
	call("POST", "global/firewalls", obj{"name": "deny-workers-out", "network": "global/networks/dfnet", "direction": "EGRESS", "priority": 900.0,
		"targetServiceAccounts": []any{sa}, "destinationRanges": []any{"10.30.0.0/24"}, "denied": []any{obj{"IPProtocol": "tcp", "ports": []any{"9095"}}}})
	call("POST", "global/firewalls", obj{"name": "deny-others-out", "network": "global/networks/dfnet", "direction": "EGRESS", "priority": 900.0,
		"targetTags": []any{"not-dataflow"}, "denied": []any{obj{"IPProtocol": "tcp", "ports": []any{"9096"}}}})
	// Ingress to the workers (guides/routes-firewall: TCP 12345 and 12346
	// between workers, by their tag): one rule targeting them, from the
	// subnetwork's range, one from VMs of the account, and one targeting
	// other instances.
	call("POST", "global/firewalls", obj{"name": "to-workers", "network": "global/networks/dfnet", "targetTags": []any{DataflowWorkerTag},
		"sourceRanges": []any{"10.30.0.0/24"}, "allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"12345-12346"}}}})
	call("POST", "global/firewalls", obj{"name": "to-workers-by-account", "network": "global/networks/dfnet", "targetServiceAccounts": []any{sa},
		"sourceServiceAccounts": []any{sa}, "allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"7001"}}}})
	call("POST", "global/firewalls", obj{"name": "to-others", "network": "global/networks/dfnet", "targetTags": []any{"not-dataflow"},
		"sourceRanges": []any{"0.0.0.0/0"}, "allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"7002"}}}})

	network := "projects/df/global/networks/dfnet"
	sub := s.WorkerSubnetwork("df", network, "", "us-central1")
	if sub != "projects/df/regions/us-central1/subnetworks/dfsub" {
		t.Fatalf("WorkerSubnetwork = %q", sub)
	}
	if got := s.WorkerSubnetwork("df", network, "dfsub", "us-central1"); got != sub {
		t.Errorf("WorkerSubnetwork by name = %q", got)
	}
	if got := s.WorkerSubnetwork("df", network, "none", "us-central1"); got != "" {
		t.Errorf("WorkerSubnetwork of a missing subnetwork = %q", got)
	}
	if !s.NetworkHasInstances(network) || s.NetworkHasInstances("projects/df/global/networks/default") {
		t.Errorf("NetworkHasInstances is wrong")
	}
	st, ok := s.PutWorkerGateway(Gateway{Key: "dataflow:df/job1", Subnetwork: sub, Tags: []string{DataflowWorkerTag}, ServiceAccount: sa})
	if !ok || !strings.HasPrefix(st.IP, "10.30.0.") || st.Network != network || st.Region != "us-central1" {
		t.Fatalf("PutWorkerGateway = %+v %v", st, ok)
	}
	if again, _ := s.PutWorkerGateway(Gateway{Key: "dataflow:df/job1", Subnetwork: sub, Tags: []string{DataflowWorkerTag}, ServiceAccount: sa}); again.IP != st.IP {
		t.Errorf("the gateway changed address: %s, was %s", again.IP, st.IP)
	}
	if _, ok := s.PutWorkerGateway(Gateway{Key: "dataflow:df/none", Subnetwork: "projects/df/regions/us-central1/subnetworks/none"}); ok {
		t.Errorf("a gateway on a missing subnetwork")
	}
	// Cloud Run's gateways do not replace it, nor list it.
	s.SetGateways(nil)
	if len(s.Gateways()) != 0 {
		t.Errorf("Gateways lists a Dataflow gateway: %v", s.Gateways())
	}
	if g, ok := s.WorkerGateway("dataflow:df/job1"); !ok || g.Pod != "" {
		t.Fatalf("WorkerGateway = %+v %v", g, ok)
	}

	// Its poll: its ruleset.
	r := httptest.NewRequest("GET", GuestPrefix+st.Token+"/cloudburrow/vpc?pod=10.244.0.40", nil)
	r.Header.Set("Metadata-Flavor", "Google")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "forward\n") || !strings.Contains(body, "addr "+st.IP+"\n") ||
		!strings.Contains(body, `oifname "vpc0" snat ip to `+st.IP) {
		t.Fatalf("the gateway's poll: %d %s", w.Code, body)
	}
	if !strings.Contains(body, `iifname "cbtun0" ct original ip daddr { 10.30.0.0/24 } meta l4proto tcp th dport { 9095 } drop comment "deny-workers-out priority 900"`) {
		t.Errorf("the workers' egress deny is not in the gateway's ruleset:\n%s", body)
	}
	if strings.Contains(body, "9096") {
		t.Errorf("an egress rule of other targets applies to the workers:\n%s", body)
	}
	if !strings.Contains(body, `iifname "cbtun0" accept comment "implied allow egress"`) {
		t.Errorf("no implied allow egress:\n%s", body)
	}
	// Ingress: a connection to the gateway's address from the network goes
	// on to the workers, under the ingress rules that apply to them.
	for _, want := range []string{
		`iifname "vpc0" ip daddr ` + st.IP + ` dnat ip to ` + WorkerTunnelIP,
		`iifname "vpc0" ip saddr { 10.30.0.0/24 } meta l4proto tcp th dport { 12345-12346 } accept comment "to-workers priority 1000"`,
		`iifname "vpc0" ip saddr { ` + st.IP + ` } meta l4proto tcp th dport { 7001 } accept comment "to-workers-by-account priority 1000"`,
		`counter drop comment "implied deny ingress"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the gateway's ruleset lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "7002") {
		t.Errorf("an ingress rule of other targets applies to the workers:\n%s", body)
	}
	if g, _ := s.WorkerGateway("dataflow:df/job1"); g.Pod != "10.244.0.40" {
		t.Errorf("the polled gateway's pod = %q", g.Pod)
	}

	// The VM's ruleset admits the gateway by its account and tag only.
	s.mu.Lock()
	inst := s.res["projects/df/zones/us-central1-a/instances/broker"]
	inst["status"] = stRunning
	conf, _ := s.vpcConfigLocked(inst, "10.244.0.9")
	s.mu.Unlock()
	for _, want := range []string{
		"ip saddr { " + st.IP + " } meta l4proto tcp th dport { 9092 } accept comment \"by-account",
		"ip saddr { " + st.IP + " } meta l4proto tcp th dport { 9094 } accept comment \"by-tag",
		"peer " + st.IP + " ",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("the VM's configuration lacks %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "9093") {
		t.Errorf("a rule of another account admits the gateway:\n%s", conf)
	}

	if h := s.WorkerHosts(network); len(h) != 1 || !strings.HasSuffix(h[0], " broker.us-central1-a.c.df.internal broker") || !strings.HasPrefix(h[0], "10.30.0.") {
		t.Errorf("WorkerHosts = %v", h)
	}
	if rg := s.NetworkRanges(network); len(rg) != 1 || rg[0] != "10.30.0.0/24" {
		t.Errorf("NetworkRanges = %v", rg)
	}
	s.DropWorkerGateway("dataflow:df/job1")
	if _, ok := s.WorkerGateway("dataflow:df/job1"); ok {
		t.Errorf("a dropped gateway is still there")
	}
}
