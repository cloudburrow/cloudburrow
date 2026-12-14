package compute

import (
	"strings"
	"testing"
)

// pmFixture is a server with a custom mode network, a subnet, an
// internal passthrough backend service and a mirroring collector rule.
func pmFixture(t *testing.T) *Server {
	t.Helper()
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		body obj
	}{
		{"global/networks", obj{"name": "net", "autoCreateSubnetworks": false}},
		{"global/networks", obj{"name": "other", "autoCreateSubnetworks": false}},
		{"regions/us-central1/subnetworks", obj{"name": "sub", "network": "global/networks/net", "ipCidrRange": "10.10.0.0/24"}},
		{"regions/us-central1/subnetworks", obj{"name": "osub", "network": "global/networks/other", "ipCidrRange": "10.20.0.0/24"}},
		{"regions/us-central1/backendServices", obj{"name": "col", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/net"}},
		{"regions/us-central1/forwardingRules", obj{"name": "col", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "allPorts": true,
			"network": "global/networks/net", "subnetwork": "regions/us-central1/subnetworks/sub", "isMirroringCollector": true,
			"backendService": "projects/p/regions/us-central1/backendServices/col"}},
		{"regions/us-central1/backendServices", obj{"name": "plain", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/net"}},
		{"regions/us-central1/forwardingRules", obj{"name": "plain", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "ports": []any{"80"},
			"network": "global/networks/net", "subnetwork": "regions/us-central1/subnetworks/sub",
			"backendService": "projects/p/regions/us-central1/backendServices/plain"}},
	} {
		if _, err := s.Call("POST", "p", c.path, nil, c.body); err != nil {
			t.Fatalf("%s %v: %v", c.path, c.body["name"], err)
		}
	}
	return s
}

func pmBody(name string, extra obj) obj {
	b := obj{"name": name, "network": obj{"url": "global/networks/net"},
		"collectorIlb":      obj{"url": "projects/p/regions/us-central1/forwardingRules/col"},
		"mirroredResources": obj{"subnetworks": []any{obj{"url": "regions/us-central1/subnetworks/sub"}}}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// TestPacketMirroringResource: insert's defaults and output shape, and
// the documented refusals.
func TestPacketMirroringResource(t *testing.T) {
	s := pmFixture(t)
	const coll = "regions/us-central1/packetMirrorings"
	if _, err := s.Call("POST", "p", coll, nil, pmBody("pm", nil)); err != nil {
		t.Fatal(err)
	}
	o, err := s.Call("GET", "p", coll+"/pm", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := objOf(o["filter"])
	if str(o, "kind") != "compute#packetMirroring" || str(o, "enable") != "TRUE" || o["priority"] != float64(1000) || str(f, "direction") != "BOTH" {
		t.Fatalf("defaults: %v", o)
	}
	if u := str(objOf(o["network"]), "url"); u != "projects/p/global/networks/net" || str(objOf(o["network"]), "canonicalUrl") == "" {
		t.Fatalf("network: %v", o["network"])
	}
	for name, c := range map[string]struct {
		b    obj
		want string
	}{
		"no collector flag": {pmBody("x1", obj{"collectorIlb": obj{"url": "projects/p/regions/us-central1/forwardingRules/plain"}}), "isMirroringCollector"},
		"no sources":        {pmBody("x2", obj{"mirroredResources": obj{}}), "at least one mirrored"},
		"six tags":          {pmBody("x3", obj{"mirroredResources": obj{"tags": []any{"a", "b", "c", "d", "e", "f"}}}), "at most 5 tags"},
		"six subnets": {pmBody("x4", obj{"mirroredResources": obj{"subnetworks": []any{obj{"url": "a"}, obj{"url": "b"}, obj{"url": "c"},
			obj{"url": "d"}, obj{"url": "e"}, obj{"url": "f"}}}}), "at most 5 subnetworks"},
		"other network subnet": {pmBody("x5", obj{"mirroredResources": obj{"subnetworks": []any{obj{"url": "regions/us-central1/subnetworks/osub"}}}}), "policy's network"},
		"31 filters": {pmBody("x6", obj{"filter": obj{"cidrRanges": []any{"10.0.0.0/8", "10.1.0.0/16", "10.2.0.0/16", "10.3.0.0/16", "10.4.0.0/16", "10.5.0.0/16",
			"10.6.0.0/16", "10.7.0.0/16", "10.8.0.0/16", "10.9.0.0/16", "10.10.0.0/16", "10.11.0.0/16", "10.12.0.0/16", "10.13.0.0/16", "10.14.0.0/16", "10.15.0.0/16"},
			"IPProtocols": []any{"tcp", "udp"}}}), "at most 30"},
		"bad range":     {pmBody("x7", obj{"filter": obj{"cidrRanges": []any{"10.0.0.0/33"}}}), "cidrRanges[0]"},
		"bad protocol":  {pmBody("x8", obj{"filter": obj{"IPProtocols": []any{"gre2"}}}), "IPProtocols[0]"},
		"bad direction": {pmBody("x9", obj{"filter": obj{"direction": "SIDEWAYS"}}), "direction"},
		"bad enable":    {pmBody("x10", obj{"enable": "MAYBE"}), "enable"},
		"bad priority":  {pmBody("x11", obj{"priority": float64(70000)}), "priority"},
		"identical":     {pmBody("x12", nil), "identical"},
		"no network":    {obj{"name": "x13"}, "network"},
	} {
		if _, err := s.Call("POST", "p", coll, nil, c.b); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// Disable, then the network cannot change; the collector is in use.
	if _, err := s.Call("PATCH", "p", coll+"/pm", nil, obj{"enable": "FALSE"}); err != nil {
		t.Fatal(err)
	}
	if o, _ := s.Call("GET", "p", coll+"/pm", nil, nil); str(o, "enable") != "FALSE" {
		t.Fatalf("patch enable: %v", o["enable"])
	}
	if _, err := s.Call("PATCH", "p", coll+"/pm", nil, obj{"network": obj{"url": "global/networks/other"}}); err == nil {
		t.Fatal("network changed")
	}
	if _, err := s.Call("DELETE", "p", "regions/us-central1/forwardingRules/col", nil, nil); err == nil || !strings.Contains(err.Error(), "already being used") {
		t.Fatalf("collector delete: %v", err)
	}
	agg, err := s.Call("GET", "p", "aggregated/packetMirrorings", nil, nil)
	if err != nil || len(listOf(objOf(objOf(agg["items"])["regions/us-central1"])["packetMirrorings"])) != 1 {
		t.Fatalf("aggregated: %v %v", agg, err)
	}
	if _, err := s.Call("DELETE", "p", coll+"/pm", nil, nil); err != nil {
		t.Fatal(err)
	}
	// A collector rule takes only internal passthrough rules.
	if _, err := s.Call("POST", "p", "regions/us-central1/forwardingRules", nil, obj{"name": "ext", "loadBalancingScheme": "EXTERNAL",
		"IPProtocol": "TCP", "isMirroringCollector": true, "target": "x"}); err == nil {
		t.Fatal("external collector accepted")
	}
}

// TestPacketMirroringGuestTable: the guest's nftables duplicate matching
// packets to the collector, most specific filter first, nothing for a
// disabled policy, a collector itself, or an unselected VM.
func TestPacketMirroringGuestTable(t *testing.T) {
	s := pmFixture(t)
	old := pmCollectors
	pmCollectors = func(*Server, obj) []pmCol { return []pmCol{{"10.10.0.9", "fd20:a:b:c:0:9::"}} }
	defer func() { pmCollectors = old }()
	const coll = "regions/us-central1/packetMirrorings"
	if _, err := s.Call("POST", "p", coll, nil, pmBody("wide", obj{"mirroredResources": obj{"tags": []any{"web"}}})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call("POST", "p", coll, nil, pmBody("narrow", obj{"mirroredResources": obj{"tags": []any{"web"}, "subnetworks": []any{obj{"url": "regions/us-central1/subnetworks/sub"}}},
		"filter": obj{"cidrRanges": []any{"10.10.0.0/24"}, "IPProtocols": []any{"udp"}, "direction": "EGRESS"}})); err != nil {
		t.Fatal(err)
	}
	inst := obj{"name": "vm", "zone": "projects/p/zones/us-central1-a", "tags": map[string]any{"items": []any{"web"}},
		"networkInterfaces": []any{map[string]any{"network": "projects/p/global/networks/net", "subnetwork": "projects/p/regions/us-central1/subnetworks/sub", "networkIP": "10.10.0.2"}}}
	self, _ := vmNetOf("projects/p/zones/us-central1-a/instances/vm", inst)
	nft := s.mirrorNFTLocked(self, inst)
	in, eg, _ := strings.Cut(nft, "chain egress")
	if !strings.Contains(in, `iifname "vpc0" counter dup to 10.10.0.9 device "vpc0" accept comment "wide"`) || strings.Contains(in, "narrow") {
		t.Fatalf("ingress:\n%s", nft)
	}
	narrow := strings.Index(eg, `oifname "vpc0" ip daddr { 10.10.0.0/24 } meta l4proto { 17 } counter dup to 10.10.0.9`)
	if narrow < 0 || narrow > strings.Index(eg, `"wide"`) {
		t.Fatalf("egress order:\n%s", nft)
	}
	other := copyObj(inst)
	other["tags"] = map[string]any{"items": []any{"db"}}
	other["networkInterfaces"] = []any{map[string]any{"network": "projects/p/global/networks/net", "subnetwork": "projects/p/regions/us-central1/subnetworks/zzz", "networkIP": "10.10.0.3"}}
	if o, _ := vmNetOf("projects/p/zones/us-central1-a/instances/o", other); s.mirrorNFTLocked(o, other) != "" {
		t.Fatal("unselected VM mirrored")
	}
	col := copyObj(inst)
	col["networkInterfaces"] = []any{map[string]any{"network": "projects/p/global/networks/net", "subnetwork": "projects/p/regions/us-central1/subnetworks/sub", "networkIP": "10.10.0.9"}}
	if o, _ := vmNetOf("projects/p/zones/us-central1-a/instances/c", col); s.mirrorNFTLocked(o, col) != "" {
		t.Fatal("collector mirrors itself")
	}
	if strings.Contains(nft, "table ip6") {
		t.Fatalf("IPv6 mirrored without an IPv6 range:\n%s", nft)
	}
	// IPv6 (#2562): only for a filter's IPv6 ranges, to the collector's
	// IPv6 address, on a dual-stack VM; icmp is ICMPv6 there.
	if _, err := s.Call("POST", "p", coll, nil, pmBody("six", obj{"mirroredResources": obj{"tags": []any{"web"}},
		"filter": obj{"cidrRanges": []any{"::/0"}, "IPProtocols": []any{"icmp", "udp"}}})); err != nil {
		t.Fatal(err)
	}
	dual := copyObj(inst)
	dual["networkInterfaces"] = []any{map[string]any{"network": "projects/p/global/networks/net", "subnetwork": "projects/p/regions/us-central1/subnetworks/sub",
		"networkIP": "10.10.0.2", "ipv6Address": "fd20:a:b:c:0:2::"}}
	d, _ := vmNetOf("projects/p/zones/us-central1-a/instances/vm", dual)
	nft = s.mirrorNFTLocked(d, dual)
	_, six, _ := strings.Cut(nft, "table ip6 cloudburrow-mirror")
	if !strings.Contains(six, `iifname "vpc0" ip6 saddr { ::/0 } meta l4proto { 58, 17 } counter dup to fd20:a:b:c:0:9:: device "vpc0" accept comment "six"`) ||
		strings.Contains(six, `"wide"`) {
		t.Fatalf("IPv6 table:\n%s", nft)
	}
	if v4, _, _ := strings.Cut(nft, "table ip6"); strings.Contains(v4, `"six"`) {
		t.Fatalf("an IPv6-only policy mirrors IPv4:\n%s", nft)
	}
	if strings.Contains(s.mirrorNFTLocked(self, inst), "table ip6") {
		t.Fatal("an IPv4-only VM got an IPv6 table")
	}
	for _, n := range []string{"wide", "narrow", "six"} {
		if _, err := s.Call("PATCH", "p", coll+"/"+n, nil, obj{"enable": "FALSE"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.mirrorNFTLocked(self, inst); got != "" {
		t.Fatalf("disabled:\n%s", got)
	}
}

// TestPacketMirroringGKENodes (#2562): a Kubernetes Engine node is a VM
// of its network, which a policy selects by its network tags or its
// instance; its configuration carries the mirror table, and a node no
// policy selects gets none.
func TestPacketMirroringGKENodes(t *testing.T) {
	s := pmFixture(t)
	old := pmCollectors
	pmCollectors = func(*Server, obj) []pmCol { return []pmCol{{"10.10.0.9", ""}} }
	defer func() { pmCollectors = old }()
	const nw, sub = "projects/p/global/networks/net", "projects/p/regions/us-central1/subnetworks/sub"
	s.SetGKENodes([]GKENode{
		{Name: "gke-c-pool-1", Project: "p", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: "projects/p/locations/us-central1-a/clusters/c",
			Pool: "pool", Tags: []string{"gke-c-node"}, Underlay: "172.18.0.5", PodRange: "10.4.1.0/24"},
		{Name: "gke-d-pool-1", Project: "p", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: "projects/p/locations/us-central1-a/clusters/d",
			Pool: "pool", Tags: []string{"gke-d-node"}, Underlay: "172.18.0.6", PodRange: "10.4.2.0/24"},
	})
	const coll = "regions/us-central1/packetMirrorings"
	if _, err := s.Call("POST", "p", coll, nil, pmBody("nodes", obj{"mirroredResources": obj{"tags": []any{"gke-c-node"}}})); err != nil {
		t.Fatal(err)
	}
	conf, ok := s.GKENodeConfig("gke-c-pool-1", "p", "us-central1-a")
	if !ok || !strings.Contains(conf, "table ip cloudburrow-mirror {") || !strings.Contains(conf, `iifname "vpc0" counter dup to 10.10.0.9 device "vpc0" accept comment "nodes"`) {
		t.Fatalf("the tagged node's configuration:\n%s", conf)
	}
	if conf, _ := s.GKENodeConfig("gke-d-pool-1", "p", "us-central1-a"); strings.Contains(conf, "cloudburrow-mirror") {
		t.Fatalf("an untagged node mirrors:\n%s", conf)
	}
	// By instance: the node's selfLink.
	if _, err := s.Call("POST", "p", coll, nil, pmBody("one", obj{"mirroredResources": obj{"instances": []any{
		obj{"url": "projects/p/zones/us-central1-a/instances/gke-d-pool-1"}}}, "priority": 10.0})); err != nil {
		t.Fatal(err)
	}
	if conf, _ := s.GKENodeConfig("gke-d-pool-1", "p", "us-central1-a"); !strings.Contains(conf, `accept comment "one"`) {
		t.Fatalf("the node named by instance does not mirror:\n%s", conf)
	}
}

// TestGuestMakesVPC0BeforeItsMirrorRules2893 (#2893): a VM's mirror
// rules name vpc0 as their dup device, which nft resolves when it loads
// them, so the guest makes vpc0 (down) before it loads its ruleset: a VM a
// policy selects from its first configuration on is mirrored rather than
// refused "Interface does not exist" on every pass, and a vpc0 made
// again for a new VNI gets the ruleset loaded after it, bound to it.
func TestGuestMakesVPC0BeforeItsMirrorRules2893(t *testing.T) {
	b, err := guestFS.ReadFile("guest/root/usr/lib/cloudburrow/vpc")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	start := strings.Index(s, "\napply() {")
	if start < 0 {
		t.Fatal("no apply()")
	}
	s = s[start:]
	add, load, up := strings.Index(s, "ip link add vpc0 type vxlan"), strings.Index(s, `nft -f "$RUN/ruleset.nft"`), strings.Index(s, "ip link set vpc0 address")
	if add < 0 || load < 0 || up < 0 || add > load || up < load {
		t.Errorf("apply() must make vpc0, then load the ruleset, then bring vpc0 up (add %d, load %d, up %d)", add, load, up)
	}
	if strings.Count(s, "ip link add vpc0 type vxlan") != 1 {
		t.Error("apply() must make vpc0 in one place")
	}
}
