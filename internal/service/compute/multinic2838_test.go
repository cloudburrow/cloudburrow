package compute

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// multiNICFixture is a server with networks a, b and c, each with a
// subnet in us-central1 (and b a second one), and Packet Mirroring's
// collector rules on a and b.
func multiNICFixture(t *testing.T) *Server {
	t.Helper()
	s, err := New(Options{VMs: fakeVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		body obj
	}{
		{"global/networks", obj{"name": "a", "autoCreateSubnetworks": false}},
		{"global/networks", obj{"name": "b", "autoCreateSubnetworks": false}},
		{"global/networks", obj{"name": "c", "autoCreateSubnetworks": false}},
		{"regions/us-central1/subnetworks", obj{"name": "sa", "network": "global/networks/a", "ipCidrRange": "10.31.0.0/24"}},
		{"regions/us-central1/subnetworks", obj{"name": "sb", "network": "global/networks/b", "ipCidrRange": "10.32.0.0/24"}},
		{"regions/us-central1/subnetworks", obj{"name": "sb2", "network": "global/networks/b", "ipCidrRange": "10.33.0.0/24"}},
		{"regions/us-central1/subnetworks", obj{"name": "sc", "network": "global/networks/c", "ipCidrRange": "10.34.0.0/24"}},
		{"regions/us-central1/subnetworks", obj{"name": "sover", "network": "global/networks/c", "ipCidrRange": "10.31.0.0/16"}},
	} {
		if _, err := s.Call("POST", "p", c.path, nil, c.body); err != nil {
			t.Fatalf("%s %v: %v", c.path, c.body["name"], err)
		}
	}
	return s
}

func nicOn(sub string) obj {
	return obj{"subnetwork": "regions/us-central1/subnetworks/" + sub}
}

func multiNICBody(name, mt string, nics ...obj) obj {
	l := make([]any, len(nics))
	for i, n := range nics {
		l[i] = n
	}
	z := "zones/us-central1-a/"
	return obj{"name": name, "machineType": z + "machineTypes/" + mt,
		"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": l}
}

// TestMultiNICInsert2838: an instance takes several network interfaces
// (vpc/docs/multiple-interfaces-concepts): each its own nicN on its own
// network, up to the machine type's maximum, each on a unique subnet
// whose ranges overlap no other's; what is not served is 501.
func TestMultiNICInsert2838(t *testing.T) {
	s := multiNICFixture(t)
	const z = "zones/us-central1-a/"
	if _, err := vmCall(t, s, "POST", z+"instances", multiNICBody("two", "e2-small", nicOn("sa"), nicOn("sb"))); err != nil {
		t.Fatal(err)
	}
	o, err := s.Call("GET", "p", z+"instances/two", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	nics := sliceOf(o["networkInterfaces"])
	if len(nics) != 2 {
		t.Fatalf("interfaces: %v", nics)
	}
	n1 := objOf(nics[1])
	if str(n1, "name") != "nic1" || !strings.HasSuffix(str(n1, "network"), "/networks/b") || !strings.HasPrefix(str(n1, "networkIP"), "10.32.0.") {
		t.Fatalf("nic1: %v", n1)
	}
	// Four on a 4-vCPU type; five is one too many.
	if _, err := vmCall(t, s, "POST", z+"instances", multiNICBody("four", "n2-standard-4", nicOn("sa"), nicOn("sb"), nicOn("sc"),
		obj{"network": "global/networks/default"})); err != nil {
		t.Fatalf("four interfaces on n2-standard-4: %v", err)
	}
	for name, c := range map[string]struct {
		b    obj
		code int
		want string
	}{
		"three on e2-small": {multiNICBody("x1", "e2-small", nicOn("sa"), nicOn("sb"), nicOn("sc")), http.StatusBadRequest,
			"Too many network interfaces. The maximum number of network interfaces allowed for this machine type is 2."},
		"five on 4 vCPUs": {multiNICBody("x2", "n2-standard-4", nicOn("sa"), nicOn("sb"), nicOn("sc"), obj{"network": "global/networks/default"}, nicOn("sb2")),
			http.StatusBadRequest, "allowed for this machine type is 4."},
		"overlapping":    {multiNICBody("x3", "e2-small", nicOn("sa"), nicOn("sover")), http.StatusBadRequest, "Subnetwork CIDR ranges must be non-overlapping for NICs attached to a VM."},
		"same subnet":    {multiNICBody("x4", "e2-small", nicOn("sa"), nicOn("sa")), http.StatusBadRequest, "unique subnet"},
		"same as nic0's": {multiNICBody("x5", "n2-standard-4", nicOn("sb"), nicOn("sb2")), http.StatusNotImplemented, "is not served"},
		"same, not nic0's": {multiNICBody("x6", "n2-standard-4", nicOn("sa"), nicOn("sb"), nicOn("sb2")), http.StatusBadRequest,
			"only if that network also contains the nic0 vNIC"},
		"dynamic NIC": {multiNICBody("x7", "e2-small", nicOn("sa"), obj{"subnetwork": "regions/us-central1/subnetworks/sb", "parentNicName": "nic0", "vlan": 4.0}),
			http.StatusNotImplemented, "Dynamic NICs"},
		"dual-stack nic1": {multiNICBody("x8", "e2-small", nicOn("sa"), obj{"subnetwork": "regions/us-central1/subnetworks/sb", "stackType": "IPV4_IPV6"}),
			http.StatusNotImplemented, "stackType"},
	} {
		_, err := vmCall(t, s, "POST", z+"instances", c.b)
		if err == nil || !strings.Contains(err.Error(), c.want) || statusOf(err) != c.code {
			t.Errorf("%s: %v, want %d %q", name, err, c.code, c.want)
		}
		if _, err := s.Call("GET", "p", z+"instances/"+str(c.b, "name"), nil, nil); err == nil {
			t.Errorf("%s: the refused instance exists", name)
		}
	}
}

// statusOf is an API error's HTTP status.
func statusOf(err error) int {
	if e, ok := err.(*apiError); ok {
		return e.code
	}
	return 0
}

// TestMultiNICDataPath2838: a VM's additional interface is on its own
// network's segment: its guest gets vpc1 with that network's VNI, its
// subnet's route only (Google's DHCP gives nic0 the default route), the
// network's peers, and a firewall table of that network's rules on vpc1,
// which nic0's table leaves to it; the network's other VMs get it as a
// peer; its internal DNS name stays nic0's; and a peering that puts both
// interfaces on one segment takes nic1 off the data path.
func TestMultiNICDataPath2838(t *testing.T) {
	s := multiNICFixture(t)
	const z = "zones/us-central1-a/"
	now := time.Unix(1e9, 0)
	s.opts.Now = func() time.Time { return now }
	mk := func(name string, tags []any, nics ...obj) obj {
		t.Helper()
		b := multiNICBody(name, "e2-small", nics...)
		if tags != nil {
			b["tags"] = obj{"items": tags}
		}
		if _, err := vmCall(t, s, "POST", z+"instances", b); err != nil {
			t.Fatal(err)
		}
		o := s.res["projects/p/"+z+"instances/"+name]
		o["status"] = stRunning
		return o
	}
	two := mk("two", []any{"multi"}, nicOn("sa"), nicOn("sb"))
	pa := mk("pa", nil, nicOn("sa"))
	pb := mk("pb", nil, nicOn("sb2"))
	ipOf := func(o obj, i int) string { return str(objOf(sliceOf(o["networkInterfaces"])[i]), "networkIP") }
	for _, c := range []struct {
		body obj
	}{
		{obj{"name": "b-in", "network": "global/networks/b", "sourceRanges": []any{"10.33.0.0/24"}, "targetTags": []any{"multi"},
			"allowed": []any{obj{"IPProtocol": "udp", "ports": []any{"7792"}}}}},
		{obj{"name": "a-in", "network": "global/networks/a", "sourceRanges": []any{"10.31.0.0/24"},
			"allowed": []any{obj{"IPProtocol": "udp", "ports": []any{"7791"}}}}},
	} {
		if _, err := s.Call("POST", "p", "global/firewalls", nil, c.body); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	s.vpcConfigLocked(pa, "10.244.0.11")
	s.vpcConfigLocked(pb, "10.244.0.12")
	out, _ := s.vpcConfigLocked(two, "10.244.0.10")
	paOut, _ := s.vpcConfigLocked(pa, "10.244.0.11")
	pbOut, _ := s.vpcConfigLocked(pb, "10.244.0.12")
	s.mu.Unlock()
	two1 := ipOf(two, 1)
	vniB := strconv.FormatUint(uint64(vniOf(str(s.res["projects/p/global/networks/b"], "id"))), 10)
	for _, want := range []string{
		"nic 1 " + vniB + " 1460 " + two1 + " " + macOf(two1) + "\n",
		"nicroute 1 10.32.0.0/24\n",
		"nicpeer 1 " + ipOf(pb, 0) + " " + macOf(ipOf(pb, 0)) + " 10.244.0.12\n",
		"peer " + ipOf(pa, 0) + " " + macOf(ipOf(pa, 0)) + " 10.244.0.11\n",
		"table inet cloudburrow-nic1 {",
		"    iifname != \"vpc1\" accept\n",
		"    oifname != \"vpc1\" accept\n",
		"    iifname { \"vpc1\" } accept\n",
		"    oifname { \"vpc1\" } accept\n",
		"ip saddr { 10.244.0.11, 10.244.0.12 } udp dport 4789 accept",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("two's configuration lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "nicroute 1 10.33.0.0/24") || strings.Contains(out, "nicpeer 1 "+ipOf(pa, 0)) || strings.Contains(out, "peer "+ipOf(pb, 0)+" ") {
		t.Errorf("a route or peer crossed networks:\n%s", out)
	}
	// Each network's rules in its own table.
	nic0Table := out[strings.Index(out, "table inet cloudburrow {"):strings.Index(out, "table inet cloudburrow-nic1 {")]
	nic1Table := out[strings.Index(out, "table inet cloudburrow-nic1 {"):]
	if !strings.Contains(nic0Table, "a-in priority") || strings.Contains(nic0Table, "b-in priority") {
		t.Errorf("nic0's table:\n%s", nic0Table)
	}
	if !strings.Contains(nic1Table, `ip saddr { 10.33.0.0/24 } meta l4proto udp th dport { 7792 } accept comment "b-in priority 1000"`) || strings.Contains(nic1Table, "a-in priority") {
		t.Errorf("nic1's table:\n%s", nic1Table)
	}
	// The network's other VMs reach nic1, and nic1 is no host of theirs.
	if !strings.Contains(pbOut, "peer "+two1+" "+macOf(two1)+" 10.244.0.10\n") || strings.Contains(paOut, two1) {
		t.Errorf("peers of nic1: pb\n%s\npa\n%s", pbOut, paOut)
	}
	if strings.Contains(pbOut, "host "+two1) || !strings.Contains(paOut, "host "+ipOf(two, 0)+" two.") {
		t.Errorf("internal DNS is nic0's only: pb\n%s\npa\n%s", pbOut, paOut)
	}
	// A peering of a and b puts both interfaces on one segment.
	if _, err := s.Call("POST", "p", "global/networks/a/addPeering", nil, obj{"networkPeering": obj{"name": "ab", "network": "projects/p/global/networks/b", "exchangeSubnetRoutes": true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call("POST", "p", "global/networks/b/addPeering", nil, obj{"networkPeering": obj{"name": "ba", "network": "projects/p/global/networks/a", "exchangeSubnetRoutes": true}}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	out, _ = s.vpcConfigLocked(two, "10.244.0.10")
	s.mu.Unlock()
	if strings.Contains(out, "\nnic ") || strings.Contains(out, "cloudburrow-nic1") {
		t.Errorf("nic1 on nic0's segment stayed on the data path:\n%s", out)
	}
}

// TestMultiNICPacketMirroring2838: a policy mirrors the interface on its
// own network only ("the other interfaces aren't mirrored unless another
// policy has been configured to do so"), duplicating on that interface's
// device; its subnet selector matches that interface's subnet.
func TestMultiNICPacketMirroring2838(t *testing.T) {
	s := multiNICFixture(t)
	old := pmCollectors
	pmCollectors = func(_ *Server, rule obj) []pmCol {
		if strings.HasSuffix(str(rule, "network"), "/networks/b") {
			return []pmCol{{"10.32.0.200", ""}}
		}
		return []pmCol{{"10.31.0.200", ""}}
	}
	defer func() { pmCollectors = old }()
	for _, c := range []struct {
		path string
		body obj
	}{
		{"regions/us-central1/backendServices", obj{"name": "cola", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/a"}},
		{"regions/us-central1/forwardingRules", obj{"name": "cola", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "allPorts": true,
			"network": "global/networks/a", "subnetwork": "regions/us-central1/subnetworks/sa", "isMirroringCollector": true,
			"backendService": "projects/p/regions/us-central1/backendServices/cola"}},
		{"regions/us-central1/backendServices", obj{"name": "colb", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/b"}},
		{"regions/us-central1/forwardingRules", obj{"name": "colb", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "allPorts": true,
			"network": "global/networks/b", "subnetwork": "regions/us-central1/subnetworks/sb", "isMirroringCollector": true,
			"backendService": "projects/p/regions/us-central1/backendServices/colb"}},
	} {
		if _, err := s.Call("POST", "p", c.path, nil, c.body); err != nil {
			t.Fatalf("%s %v: %v", c.path, c.body["name"], err)
		}
	}
	const z = "zones/us-central1-a/"
	if _, err := vmCall(t, s, "POST", z+"instances", multiNICBody("two", "e2-small", nicOn("sa"), nicOn("sb"))); err != nil {
		t.Fatal(err)
	}
	rel := "projects/p/" + z + "instances/two"
	two := s.res[rel]
	two["status"] = stRunning
	table := func() string {
		s.mu.Lock()
		defer s.mu.Unlock()
		out, _ := s.vpcConfigLocked(two, "10.244.0.10")
		if i := strings.Index(out, "table ip cloudburrow-mirror {"); i >= 0 {
			return out[i:]
		}
		return ""
	}
	const coll = "regions/us-central1/packetMirrorings"
	// A policy on b selecting b's subnet: nic1 only, on vpc1.
	if _, err := s.Call("POST", "p", coll, nil, obj{"name": "pmb", "network": obj{"url": "global/networks/b"},
		"collectorIlb":      obj{"url": "projects/p/regions/us-central1/forwardingRules/colb"},
		"mirroredResources": obj{"subnetworks": []any{obj{"url": "regions/us-central1/subnetworks/sb"}}}}); err != nil {
		t.Fatal(err)
	}
	got := table()
	if !strings.Contains(got, `iifname "vpc1" counter dup to 10.32.0.200 device "vpc1" accept comment "pmb"`) ||
		!strings.Contains(got, `oifname "vpc1" counter dup to 10.32.0.200 device "vpc1" accept comment "pmb"`) || strings.Contains(got, `"vpc0"`) {
		t.Fatalf("b's policy:\n%s", got)
	}
	// A policy on a selecting the instance: nic0, on vpc0, beside it.
	if _, err := s.Call("POST", "p", coll, nil, obj{"name": "pma", "network": obj{"url": "global/networks/a"},
		"collectorIlb":      obj{"url": "projects/p/regions/us-central1/forwardingRules/cola"},
		"mirroredResources": obj{"instances": []any{obj{"url": rel}}}, "filter": obj{"direction": "INGRESS"}}); err != nil {
		t.Fatal(err)
	}
	got = table()
	if !strings.Contains(got, `iifname "vpc0" counter dup to 10.31.0.200 device "vpc0" accept comment "pma"`) ||
		strings.Contains(got, `oifname "vpc0"`) || !strings.Contains(got, `iifname "vpc1" counter dup to 10.32.0.200 device "vpc1"`) {
		t.Fatalf("both policies:\n%s", got)
	}
	// b's subnet sb2 selects no interface of the instance.
	if _, err := s.Call("PATCH", "p", coll+"/pmb", nil, obj{"mirroredResources": obj{"subnetworks": []any{obj{"url": "regions/us-central1/subnetworks/sb2"}}}}); err != nil {
		t.Fatal(err)
	}
	if got = table(); strings.Contains(got, "vpc1") {
		t.Fatalf("another subnet's policy mirrors nic1:\n%s", got)
	}
}

// TestGuestMakesNICDevicesBeforeTheRuleset2838: the guest makes each
// additional interface's vpcN before it loads the ruleset (its mirror
// rules name the device, which nft resolves when it loads them, #2893),
// replaces the interfaces' firewall tables with it, and configures vpcN
// after.
func TestGuestMakesNICDevicesBeforeTheRuleset2838(t *testing.T) {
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
	add, load, conf := strings.Index(s, `ip link add "vpc$n" type vxlan id "$nvni" dstport 4789 dev eth0 nolearning`), strings.Index(s, `nft -f "$RUN/ruleset.nft"`), strings.Index(s, `nics "$max"`)
	if add < 0 || load < 0 || conf < 0 || add > load || conf < load {
		t.Errorf("apply() must make vpcN, then load the ruleset, then configure vpcN (add %d, load %d, configure %d)", add, load, conf)
	}
	if !strings.Contains(s, `echo "table inet cloudburrow-nic$n"; echo "delete table inet cloudburrow-nic$n"`) {
		t.Error("the ruleset does not replace the interfaces' firewall tables")
	}
	for _, want := range []string{`s/^nicroute $n //p`, `s/^nicpeer $n //p`, `bridge fdb replace "$pmac" dev "$dev" dst "$pod" self permanent`} {
		if !strings.Contains(s, want) {
			t.Errorf("nics() lacks %q", want)
		}
	}
}
