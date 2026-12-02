package cluster

import (
	"strings"
	"testing"
)

// kind's Corefile, as kind v0.31 writes it.
const kindCorefile = `.:53 {
    errors
    health {
       lameduck 5s
    }
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {
       pods insecure
       fallthrough in-addr.arpa ip6.arpa
       ttl 30
    }
    prometheus :9153
    forward . /etc/resolv.conf {
       max_concurrent 1000
    }
    cache 30
    loop
    reload
    loadbalance
}
`

func TestCorefileWithDNS(t *testing.T) {
	vm, err := CorefileWithDNS(kindCorefile, DNSForward{Zones: []string{"corp.internal.", "a.example.com."}, Target: "192.168.65.254:9077"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"a.example.com:53 {\n    rewrite edns0 subnet set 32 128\n    forward . 192.168.65.254:9077 {\n        force_tcp\n    }\n}\ncorp.internal:53 {",
		"    reload 2s 1s\n", "kubernetes cluster.local", "forward . /etc/resolv.conf"} {
		if !strings.Contains(vm, want) {
			t.Errorf("missing %q in\n%s", want, vm)
		}
	}
	// Rewritten whole: the old zones are gone, the main block kept once.
	gke, err := CorefileWithDNS(vm, DNSForward{Zones: []string{"corp.internal."}, Target: "192.168.65.254:9077", View: "gke=cb-x-gke-1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gke, "a.example.com") || strings.Count(gke, ".:53 {") != 1 || strings.Count(gke, dnsBlockBegin) != 1 ||
		!strings.Contains(gke, "rewrite edns0 local set 0xffee gke=cb-x-gke-1") {
		t.Errorf("rewritten:\n%s", gke)
	}
	// No zones: no block, idempotent.
	none, _ := CorefileWithDNS(gke, DNSForward{})
	if strings.Contains(none, dnsBlockBegin) || strings.Contains(none, "corp.internal") {
		t.Errorf("emptied:\n%s", none)
	}
	again, _ := CorefileWithDNS(none, DNSForward{})
	if again != none {
		t.Error("not idempotent")
	}
	for _, bad := range []DNSForward{{Zones: []string{"a b."}, Target: "x:1"}, {Zones: []string{"a."}, Target: "x:1", View: "a b"}} {
		if _, err := CorefileWithDNS(kindCorefile, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
