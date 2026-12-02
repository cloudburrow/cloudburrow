package compute

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

// TestGKENodesOnTheirNetwork (#2365): a Kubernetes Engine node joins its
// cluster's network as a VM does (an address of the subnet, a peer of the
// network's VMs, its pod range routed to it), and the same evaluation as
// a VM's decides what reaches it and its pods: a VPC rule targeting the
// pool's network tag, a network policy's deny and goto_next, a policy
// rule targeting the pool's secure tag; getEffectiveFirewalls on the
// node's instance lists what targets it.
func TestGKENodesOnTheirNetwork(t *testing.T) {
	opts := fpTestOptions()
	opts.VMs = fakeVMs{}
	opts.FirewallTag = func(v string) (string, bool, bool) {
		if v == "tagValues/9" {
			return "projects/proj/global/networks/vpc", true, true
		}
		return "", false, false
	}
	s, _ := newTestServer(t, opts)
	const nw, sub = "projects/proj/global/networks/vpc", "projects/proj/regions/us-central1/subnetworks/sub"
	call := func(method, path string, q map[string][]string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, "proj", path, q, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	call("POST", "global/networks", nil, obj{"name": "vpc", "autoCreateSubnetworks": false})
	call("POST", "regions/us-central1/subnetworks", nil, obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"})
	call("POST", "global/firewalls", nil, obj{"name": "allow", "network": nw, "sourceRanges": []any{"10.0.0.0/8"},
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"8080", "8082"}}}})
	call("POST", "global/firewalls", nil, obj{"name": "deny-pool", "network": nw, "sourceRanges": []any{"10.0.0.0/8"}, "priority": 900.0,
		"targetTags": []any{"pool-tag"}, "denied": []any{obj{"IPProtocol": "tcp", "ports": []any{"8081"}}}})
	rule := func(prio float64, action, port string) obj {
		return obj{"priority": prio, "direction": "INGRESS", "action": action,
			"match": obj{"srcIpRanges": []any{"10.0.0.0/8"}, "layer4Configs": []any{obj{"ipProtocol": "tcp", "ports": []any{port}}}}}
	}
	call("POST", "global/firewallPolicies", nil, obj{"name": "pol"})
	call("POST", "global/firewallPolicies/pol/addRule", nil, rule(100, "deny", "8082"))
	call("POST", "global/firewallPolicies/pol/addRule", nil, rule(101, "goto_next", "8080"))
	tagged := rule(102, "allow", "8083")
	tagged["targetSecureTags"] = []any{obj{"name": "tagValues/9"}}
	call("POST", "global/firewallPolicies/pol/addRule", nil, tagged)
	call("POST", "global/firewallPolicies/pol/addAssociation", nil, obj{"name": "a", "attachmentTarget": nw})
	call("PATCH", "global/networks/vpc", nil, obj{"networkFirewallPolicyEnforcementOrder": "BEFORE_CLASSIC_FIREWALL"})

	// A VM on the subnet, its guest reporting its pod.
	vmRel := "projects/proj/zones/us-central1-a/instances/vm"
	s.mu.Lock()
	vm := obj{"name": "vm", "selfLink": vmRel, "zone": "projects/proj/zones/us-central1-a", "status": stRunning,
		"networkInterfaces": []any{map[string]any{"network": nw, "subnetwork": sub, "networkIP": "10.0.0.2"}}}
	s.res[vmRel] = vm
	s.vpcConfigLocked(vm, "10.244.0.7")
	s.mu.Unlock()

	states := s.SetGKENodes([]GKENode{{Name: "node-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub,
		Cluster: "projects/proj/locations/us-central1-a/clusters/c", Pool: "default-pool", Tags: []string{"pool-tag"},
		ServiceAccount: "proj-compute@developer.gserviceaccount.com", SecureTags: []string{"tagValues/9"},
		Underlay: "172.18.0.5", PodRange: "10.4.1.0/24"},
		{Name: "elsewhere", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: "projects/proj/regions/us-central1/subnetworks/none"}})
	if len(states) != 1 || states[0].IP != "10.0.0.3" {
		t.Fatalf("states %+v, want node-1 alone at 10.0.0.3 (the VM has 10.0.0.2)", states)
	}
	// A VM made later takes neither address.
	s.mu.Lock()
	if used := s.usedInSubnetLocked(sub); used["10.0.0.3"] == "" {
		t.Errorf("the node's address is free to a VM: %v", used)
	}
	vmConf, _ := s.vpcConfigLocked(vm, "10.244.0.7")
	s.mu.Unlock()
	for _, want := range []string{"routevia 10.4.1.0/24 10.0.0.3\n", "peer 10.0.0.3 42:01:0a:00:00:03 172.18.0.5\n",
		"host 10.0.0.3 node-1.us-central1-a.c.proj.internal node-1\n", `oifname != "vpc0" ip daddr { 172.18.0.5 } udp dport 4789 accept`} {
		if !strings.Contains(vmConf, want) {
			t.Errorf("the VM's configuration lacks %q:\n%s", want, vmConf)
		}
	}

	conf, ok := s.GKENodeConfig("node-1", "proj", "us-central1-a")
	if !ok {
		t.Fatal("no configuration for node-1")
	}
	for _, want := range []string{"addr 10.0.0.3\n", "mac 42:01:0a:00:00:03\n", "route 10.0.0.0/24\n", "peer 10.0.0.2 42:01:0a:00:00:02 10.244.0.7\n",
		"chain forward {", `iifname "vpc0" jump vpc-ingress`, `oifname "vpc0" jump vpc-egress`, `"deny-pool priority 900"`, `"pol priority 102"`} {
		if !strings.Contains(conf, want) {
			t.Errorf("the node's configuration lacks %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "routevia 10.4.1.0/24") {
		t.Errorf("the node routes its own pod range onto the network:\n%s", conf)
	}

	// The decisions for the node (and so its pods), from the VM.
	s.mu.Lock()
	node := s.gkeNodeVMNetsLocked()[0]
	stages := s.fwStagesLocked(node, "INGRESS", nil)
	vmStages := s.fwStagesLocked(vmNet{rel: vmRel, zone: "us-central1-a", network: nw, ip: "10.0.0.2"}, "INGRESS", nil)
	s.mu.Unlock()
	from := func(st []fwStage, port int) fwDecision {
		return fwDecide(st, "INGRESS", fwConn{src: netip.MustParseAddr("10.0.0.2"), dst: netip.MustParseAddr("10.4.1.9"), proto: "tcp", port: port})
	}
	for _, c := range []struct {
		port  int
		allow bool
		by    string
	}{
		{8080, true, "allow"},      // goto_next falls through to the VPC allow
		{8081, false, "deny-pool"}, // the VPC deny targeting the pool's network tag
		{8082, false, "pol"},       // BEFORE_CLASSIC: the policy's deny before the VPC allow
		{8083, true, "pol"},        // the rule targeting the pool's secure tag
	} {
		d := from(stages, c.port)
		by := ""
		if d.vpc != nil {
			by = str(d.vpc.o, "name")
		} else if d.policy != nil {
			by = fpLabel(d.policy)
		}
		if d.allow != c.allow || by != c.by {
			t.Errorf("to the node's pod on %d: allow %v by %q, want %v by %q", c.port, d.allow, by, c.allow, c.by)
		}
	}
	if d := from(vmStages, 8081); d.vpc != nil {
		t.Errorf("the pool's network tag rule applies to the VM too: %s", str(d.vpc.o, "name"))
	}
	if d := from(vmStages, 8083); d.allow {
		t.Errorf("the pool's secure tag rule applies to the VM too")
	}

	// The node's instance.
	got := call("GET", "zones/us-central1-a/instances/node-1", nil, nil)
	nic := objOf(listOf(got["networkInterfaces"])[0])
	if str(nic, "networkIP") != "10.0.0.3" || !strings.Contains(strings.Join(strsAny(objOf(got["tags"])["items"]), ","), "pool-tag") {
		t.Errorf("instances.get: %v", got)
	}
	eff := call("GET", "zones/us-central1-a/instances/node-1/getEffectiveFirewalls", map[string][]string{"networkInterface": {"nic0"}}, nil)
	var names []string
	for _, f := range listOf(eff["firewalls"]) {
		names = append(names, str(objOf(f), "name"))
	}
	if strings.Join(names, ",") != "allow,deny-pool" {
		t.Errorf("effective VPC rules %v, want allow and deny-pool", names)
	}
	pols := listOf(eff["firewallPolicys"])
	if len(pols) != 1 || len(listOf(objOf(pols[0])["rules"])) < 3 {
		t.Errorf("effective policies %v, want pol with its three rules", pols)
	}
	vmEff := call("GET", "zones/us-central1-a/instances/vm/getEffectiveFirewalls", map[string][]string{"networkInterface": {"nic0"}}, nil)
	for _, f := range listOf(vmEff["firewalls"]) {
		if str(objOf(f), "name") == "deny-pool" {
			t.Errorf("the VM's effective rules hold the pool's: %v", vmEff["firewalls"])
		}
	}
	if _, err := s.Call(http.MethodDelete, "proj", "zones/us-central1-a/instances/node-1", nil, nil); err == nil {
		t.Error("a node's instance was deleted outside its pool")
	}

	// A node gone is no member any more.
	s.SetGKENodes(nil)
	s.mu.Lock()
	vmConf, _ = s.vpcConfigLocked(vm, "10.244.0.7")
	s.mu.Unlock()
	if strings.Contains(vmConf, "10.0.0.3") {
		t.Errorf("a removed node is still the VM's peer:\n%s", vmConf)
	}
}
