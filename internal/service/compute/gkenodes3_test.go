package compute

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

// TestGKENodesListedPolicyLoggingAndRemoteInstance (#2365, round 3): a
// node's instance is in instances.list and aggregatedList; a network
// firewall policy rule with enableLogging is noted in a set of its own on
// the node, whose connections GKENodeFirewallLog writes in the policy log
// format; a record names the connection's other end when it is a VM of
// the network (remote_instance, remote_vpc), and a node for an address of
// its pods.
func TestGKENodesListedPolicyLoggingAndRemoteInstance(t *testing.T) {
	opts := fpTestOptions()
	opts.VMs = fakeVMs{}
	var logs []FirewallLogEntry
	opts.FirewallLog = func(e FirewallLogEntry) { logs = append(logs, e) }
	s, _ := newTestServer(t, opts)
	const nw, sub = "projects/proj/global/networks/vpc", "projects/proj/regions/us-central1/subnetworks/sub"
	call := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, "proj", path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	call("POST", "global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false})
	call("POST", "regions/us-central1/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"})
	call("POST", "global/firewallPolicies", obj{"name": "pol"})
	call("POST", "global/firewallPolicies/pol/addRule", obj{"priority": 100.0, "direction": "INGRESS", "action": "deny", "enableLogging": true,
		"match": obj{"srcIpRanges": []any{"10.0.0.0/24"}, "layer4Configs": []any{obj{"ipProtocol": "tcp", "ports": []any{"8080"}}}}})
	call("POST", "global/firewallPolicies/pol/addAssociation", obj{"name": "a", "attachmentTarget": nw})
	node := GKENode{Name: "node-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub,
		Cluster: "projects/proj/locations/us-central1-a/clusters/c", Pool: "default-pool", Underlay: "172.18.0.5",
		PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14", Tags: []string{"gke-c-1-node"}}
	other := node
	other.Name, other.Underlay, other.PodRange = "node-2", "172.18.0.6", "10.4.2.0/24"
	states := s.SetGKENodes([]GKENode{node, other})
	if len(states) != 2 {
		t.Fatalf("states %+v", states)
	}

	// instances.list and aggregatedList.
	l := call("GET", "zones/us-central1-a/instances", nil)
	var names []string
	for _, it := range sliceOf(l["items"]) {
		names = append(names, str(objOf(it), "name"))
	}
	if strings.Join(names, ",") != "node-1,node-2" {
		t.Errorf("instances.list: %v", names)
	}
	f, err := s.Call("GET", "proj", "zones/us-central1-a/instances", map[string][]string{"filter": {`name = "node-2"`}}, nil)
	if err != nil || len(sliceOf(f["items"])) != 1 {
		t.Errorf("instances.list with a filter: %v %v", f, err)
	}
	agg := call("GET", "aggregated/instances", nil)
	z, _ := agg["items"].(map[string]any)["zones/us-central1-a"].(map[string]any)
	if l := z["instances"]; !strings.Contains(fmt.Sprint(l), "name:node-1") || !strings.Contains(fmt.Sprint(l), "name:node-2") || !strings.Contains(fmt.Sprint(l), "goog-gke-node") {
		t.Errorf("aggregatedList: %v", agg)
	}

	conf, ok := s.GKENodeConfig("node-1", "proj", "us-central1-a")
	if !ok {
		t.Fatal("no configuration")
	}
	pol := call("GET", "global/firewallPolicies/pol", nil)
	set := fpLogSet(s.res["projects/proj/global/firewallPolicies/pol"], 100)
	if !strings.HasPrefix(set, GKEPolicyLogSetPrefix) {
		t.Fatalf("set %q", set)
	}
	for _, want := range []string{
		"set " + set + " {",
		`ip saddr { 10.0.0.0/24 } meta l4proto tcp th dport { 8080 } add @` + set + ` { ip saddr . th sport . ip daddr . th dport . meta l4proto } drop comment "pol priority 100"`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("the node's configuration lacks %q:\n%s", want, conf)
		}
	}
	// node-2 (10.0.0.3) to a pod of node-1: remote_instance node-2.
	n2 := states[1].IP
	s.GKENodeFirewallLog("node-1", "proj", "us-central1-a", set, netip.MustParseAddrPort(n2+":40000"), netip.MustParseAddrPort("10.4.1.7:8080"), 6)
	if len(logs) != 1 {
		t.Fatalf("%d records, want 1", len(logs))
	}
	p := logs[0].Payload
	rd := p["rule_details"].(map[string]any)
	if p["disposition"] != "DENIED" || rd["reference"] != "network:vpc/firewallPolicy:"+str(pol, "id") || rd["priority"] != 100 ||
		rd["action"] != "DENY" || rd["direction"] != "INGRESS" {
		t.Errorf("the policy rule's record: %v", p)
	}
	if ri, _ := p["remote_instance"].(map[string]any); ri["vm_name"] != "node-2" || ri["zone"] != "us-central1-a" {
		t.Errorf("remote_instance: %v", p["remote_instance"])
	}
	if rv, _ := p["remote_vpc"].(map[string]any); rv["vpc_name"] != "vpc" || rv["subnetwork_name"] != "sub" {
		t.Errorf("remote_vpc: %v", p["remote_vpc"])
	}
	// From a pod of node-2: still node-2's instance (its alias range).
	s.GKENodeFirewallLog("node-1", "proj", "us-central1-a", set, netip.MustParseAddrPort("10.4.2.9:40001"), netip.MustParseAddrPort("10.4.1.7:8080"), 6)
	if len(logs) != 2 || logs[1].Payload["remote_instance"].(map[string]any)["vm_name"] != "node-2" {
		t.Errorf("a pod's record: %+v", logs)
	}
	// From outside the network: no remote_instance.
	s.GKENodeFirewallLog("node-1", "proj", "us-central1-a", set, netip.MustParseAddrPort("10.0.0.200:40002"), netip.MustParseAddrPort("10.4.1.7:8080"), 6)
	if len(logs) != 3 || logs[2].Payload["remote_instance"] != nil {
		t.Errorf("a record from no instance: %+v", logs[len(logs)-1])
	}
}
