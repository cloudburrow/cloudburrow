package compute

import (
	"net/netip"
	"strings"
	"testing"
)

// TestGKEClusterFirewalls (#2365): a cluster's automatic rules are made in
// its network with GKE's names, sources, entries and priorities, a rule
// already there is kept, and deleting them removes the cluster's own only.
func TestGKEClusterFirewalls(t *testing.T) {
	s, _ := newTestServer(t, fpTestOptions())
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
	call("POST", "global/firewalls", obj{"name": "gke-c-12345678-vms-keep", "network": nw, "allowed": []any{obj{"IPProtocol": "icmp"}}})
	names, err := s.SetGKEClusterFirewalls(GKEClusterFirewalls{Network: nw, Subnetwork: sub, Prefix: "gke-c-12345678",
		NodeTag: "gke-c-12345678-node", PodRange: "10.4.0.0/14", MasterRange: "172.16.0.0/28"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names, ","); got != "gke-c-12345678-vms,gke-c-12345678-all,gke-c-12345678-master,gke-c-12345678-inkubelet,gke-c-12345678-exkubelet" {
		t.Fatalf("names %s", got)
	}
	get := func(name string) obj { return call("GET", "global/firewalls/"+name, nil) }
	for _, c := range []struct {
		name, src, entries string
		prio               float64
		deny               bool
	}{
		{"vms", "10.0.0.0/24", "icmp:,tcp:1-65535,udp:1-65535", 1000, false},
		{"all", "10.4.0.0/14", "tcp:,udp:,icmp:,esp:,ah:,sctp:", 1000, false},
		{"master", "172.16.0.0/28", "tcp:443 10250", 1000, false},
		{"inkubelet", "10.4.0.0/14", "tcp:10255", 999, false},
		{"exkubelet", "0.0.0.0/0", "tcp:10255", 1000, true},
	} {
		o := get("gke-c-12345678-" + c.name)
		key := "allowed"
		if c.deny {
			key = "denied"
		}
		var entries []string
		for _, e := range sliceOf(o[key]) {
			m := e.(map[string]any)
			entries = append(entries, str(m, "IPProtocol")+":"+strings.Join(strsAny(m["ports"]), " "))
		}
		if strings.Join(strsAny(o["sourceRanges"]), ",") != c.src || strings.Join(entries, ",") != c.entries || o["priority"] != c.prio ||
			strings.Join(strsAny(o["targetTags"]), ",") != "gke-c-12345678-node" || str(o, "direction") != "INGRESS" || str(o, "network") != nw {
			t.Errorf("%s: %v", c.name, o)
		}
	}
	if tags := strsAny(get("gke-c-12345678-inkubelet")["sourceTags"]); strings.Join(tags, ",") != "gke-c-12345678-node" {
		t.Errorf("inkubelet's source tags %v", tags)
	}
	// A second call (a retried creation) keeps them.
	if _, err := s.SetGKEClusterFirewalls(GKEClusterFirewalls{Network: nw, Subnetwork: sub, Prefix: "gke-c-12345678", NodeTag: "gke-c-12345678-node"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteGKEClusterFirewalls(nw, "gke-c-12345678"); err != nil {
		t.Fatal(err)
	}
	list := call("GET", "global/firewalls", nil)
	var left []string
	for _, it := range sliceOf(list["items"]) {
		if n := str(it.(map[string]any), "name"); strings.HasPrefix(n, "gke-") {
			left = append(left, n)
		}
	}
	if strings.Join(left, ",") != "gke-c-12345678-vms-keep" {
		t.Errorf("after the delete: %v", left)
	}
	// An auto mode network's node range is 10.128.0.0/9; no master range,
	// no -master rule.
	call("POST", "global/networks", obj{"name": "auto", "autoCreateSubnetworks": true})
	names, err = s.SetGKEClusterFirewalls(GKEClusterFirewalls{Network: "projects/proj/global/networks/auto",
		Subnetwork: "projects/proj/regions/us-central1/subnetworks/auto", Prefix: "gke-d-1", NodeTag: "gke-d-1-node", PodRange: "10.8.0.0/14"})
	if err != nil || strings.Contains(strings.Join(names, ","), "master") {
		t.Fatalf("auto: %v %v", names, err)
	}
	if src := strsAny(get("gke-d-1-vms")["sourceRanges"]); strings.Join(src, ",") != "10.128.0.0/9" {
		t.Errorf("auto mode -vms sources %v", src)
	}
	if _, err := s.SetGKEClusterFirewalls(GKEClusterFirewalls{Network: "projects/proj/global/networks/none", Prefix: "gke-e-1", NodeTag: "gke-e-1-node"}); err == nil {
		t.Error("a missing network was accepted")
	}
}

// TestGKENodeIntraClusterAndLogging (#2365): a node's table filters its
// pods' traffic with the cluster's other pods and the internet, and notes
// a logged rule's TCP and UDP connections in a set of its own, which
// GKENodeFirewallLog turns into a Firewall Rules Logging record of the
// node's instance.
func TestGKENodeIntraClusterAndLogging(t *testing.T) {
	opts := fpTestOptions()
	opts.VMs = fakeVMs{}
	var logs []FirewallLogEntry
	opts.FirewallLog = func(e FirewallLogEntry) { logs = append(logs, e) }
	s, _ := newTestServer(t, opts)
	const nw, sub = "projects/proj/global/networks/vpc", "projects/proj/regions/us-central1/subnetworks/sub"
	call := func(method, path string, body obj) {
		t.Helper()
		if _, err := s.Call(method, "proj", path, nil, body); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	call("POST", "global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false})
	call("POST", "regions/us-central1/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"})
	call("POST", "global/firewalls", obj{"name": "deny-pods", "network": nw, "sourceRanges": []any{"10.4.0.0/14"}, "priority": 900.0,
		"denied": []any{obj{"IPProtocol": "tcp", "ports": []any{"9000"}}}, "logConfig": obj{"enable": true}})
	call("POST", "global/firewalls", obj{"name": "out", "network": nw, "direction": "EGRESS", "destinationRanges": []any{"203.0.113.0/24"},
		"allowed": []any{obj{"IPProtocol": "all"}}, "logConfig": obj{"enable": true, "metadata": "EXCLUDE_ALL_METADATA"}})
	states := s.SetGKENodes([]GKENode{{Name: "node-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub,
		Cluster: "projects/proj/locations/us-central1-a/clusters/c", Pool: "default-pool", Underlay: "172.18.0.5",
		PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14", Exempt: []string{"172.18.0.2", "172.18.0.1"}}})
	if len(states) != 1 {
		t.Fatalf("states %+v", states)
	}
	conf, ok := s.GKENodeConfig("node-1", "proj", "us-central1-a")
	if !ok {
		t.Fatal("no configuration")
	}
	for _, want := range []string{
		"set fwlog-deny-pods {\n    type ipv4_addr . inet_service . ipv4_addr . inet_service . inet_proto\n    flags dynamic,timeout\n    timeout 5s\n  }",
		"set fwlog-out {",
		`ip saddr { 10.4.0.0/14 } meta l4proto tcp th dport { 9000 } add @fwlog-deny-pods { ip saddr . th sport . ip daddr . th dport . meta l4proto } drop comment "deny-pods priority 900"`,
		`ct original ip daddr { 203.0.113.0/24 } meta l4proto { tcp, udp } add @fwlog-out { ip saddr . th sport . ip daddr . th dport . meta l4proto } accept comment "out priority 1000"`,
		`ct original ip daddr { 203.0.113.0/24 } accept comment "out priority 1000"`,
		`iifname "eth0" ip saddr 10.4.0.0/14 ip daddr 10.4.1.0/24 jump vpc-ingress`,
		`oifname "eth0" ip saddr 10.4.1.0/24 ip daddr 10.4.0.0/14 jump vpc-egress`,
		// Private ranges outside the network are under the egress rules
		// too (round 3); only the exempt addresses are not.
		`oifname "eth0" ip saddr 10.4.1.0/24 ip daddr != { 127.0.0.0/8, 172.18.0.1, 172.18.0.2 } jump vpc-egress`,
		`oifname "eth0" udp dport 4789 accept comment "the VXLAN underlay"`,
		`oifname "eth0" ip daddr != { 127.0.0.0/8, 172.18.0.1, 172.18.0.2 } jump vpc-egress`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("the node's configuration lacks %q:\n%s", want, conf)
		}
	}
	s.GKENodeFirewallLog("node-1", "proj", "us-central1-a", "fwlog-deny-pods", netip.MustParseAddrPort("10.4.2.5:40000"),
		netip.MustParseAddrPort("10.4.1.7:9000"), 6)
	s.GKENodeFirewallLog("node-1", "proj", "us-central1-a", "fwlog-out", netip.MustParseAddrPort("10.4.1.7:40001"),
		netip.MustParseAddrPort("203.0.113.10:443"), 6)
	s.GKENodeFirewallLog("node-1", "proj", "us-central1-a", "fwlog-gone", netip.MustParseAddrPort("10.4.1.7:40001"),
		netip.MustParseAddrPort("203.0.113.10:443"), 6)
	if len(logs) != 2 {
		t.Fatalf("%d records, want 2: %+v", len(logs), logs)
	}
	in, eg := logs[0].Payload, logs[1].Payload
	rd := in["rule_details"].(map[string]any)
	if in["disposition"] != "DENIED" || rd["direction"] != "INGRESS" || rd["reference"] != "network:vpc/firewall:deny-pods" {
		t.Errorf("the ingress record: %v", in)
	}
	if inst, _ := in["instance"].(map[string]any); inst["vm_name"] != "node-1" || inst["zone"] != "us-central1-a" {
		t.Errorf("the ingress record's instance: %v", in["instance"])
	}
	if c := in["connection"].(map[string]any); c["src_ip"] != "10.4.2.5" || c["dest_port"] != 9000 || c["protocol"] != 6 {
		t.Errorf("the ingress record's connection: %v", c)
	}
	if eg["disposition"] != "ALLOWED" || eg["rule_details"].(map[string]any)["direction"] != "EGRESS" || eg["instance"] != nil {
		t.Errorf("the egress record (metadata excluded): %v", eg)
	}
	if logs[0].Project != "proj" || logs[0].Labels["subnetwork_name"] != "sub" {
		t.Errorf("the record's resource: %+v", logs[0])
	}
}
