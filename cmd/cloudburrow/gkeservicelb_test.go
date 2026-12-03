package main

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

// The node's source script sends from the client's address
// (IP_TRANSPARENT and the mark rule 2365 routes back) and answers once
// connected; the node script keeps the mark's table and rule, and the
// node's relay (#2365, round 5).
func TestGKENodeSourceAndRelayScripts(t *testing.T) {
	for _, want := range []string{`setsockopt($s,0,19,pack("i",1))`, `setsockopt($s,SOL_SOCKET,36,pack("i",0x23650000))`,
		`syswrite(STDOUT,"+")`, `exit 3`} {
		if !strings.Contains(gkeNodeSourceScript, want) {
			t.Errorf("the source script has no %s", want)
		}
	}
	for _, want := range []string{"ip rule add fwmark 0x2365/0x2365 lookup 2365", "ip route replace local 0.0.0.0/0 dev lo table 2365",
		"ct mark set ct mark | 0x23650000", "meta mark set meta mark | 0x2365\n", "setsid perl \"$RUN/noderelay.pl\"", "substr($h,16,4)=inet_aton($ip)"} {
		if !strings.Contains(gkeNodeScript, want) {
			t.Errorf("the node script has no %s", want)
		}
	}
	if fmt.Sprintf("%#x", gkeNodeSourceMark) != "0x23650000" {
		t.Error("the mark")
	}
	for src, want := range map[string]string{"10.0.0.2:4000": "10.0.0.2 4000", "127.0.0.1:4000": " 0", "": " 0"} {
		var a netip.AddrPort
		if src != "" {
			a = netip.MustParseAddrPort(src)
		}
		if ip, port := gkeNodeSource(a); ip+" "+port != want {
			t.Errorf("%s: %s %s", src, ip, port)
		}
	}
}

func TestGKEServiceLBPatches(t *testing.T) {
	var k k8sService
	if err := json.Unmarshal([]byte(`{"metadata":{"name":"web","namespace":"default","uid":"u-1",
		"annotations":{"networking.gke.io/load-balancer-type":"Internal","service.beta.kubernetes.io/load-balancer-source-ranges":"10.0.0.0/8, 192.168.0.0/16"},
		"finalizers":["keep","service.kubernetes.io/load-balancer-cleanup"]},
		"spec":{"type":"LoadBalancer","externalTrafficPolicy":"Local","healthCheckNodePort":31000,"sessionAffinity":"ClientIP",
		"ports":[{"protocol":"TCP","port":80,"nodePort":30080}]},
		"status":{"loadBalancer":{"ingress":[{"ip":"10.0.0.5","ipMode":"VIP"}]}}}`), &k); err != nil {
		t.Fatal(err)
	}
	s := lbServiceOf(k)
	if !k.wanted() || !s.Internal || !s.Local || s.HealthCheckNodePort != 31000 || !s.ClientIP || s.UID != "u-1" ||
		strings.Join(s.SourceRanges, ",") != "10.0.0.0/8,192.168.0.0/16" || len(s.Ports) != 1 || s.Ports[0].NodePort != 30080 {
		t.Fatalf("service %+v", s)
	}
	// The mode's finalizer replaces another mode's.
	if p, ok := finalizersPatch(k, gkelb.Finalizer(gkelb.ModeILBSubsetting)); !ok ||
		p != `{"metadata":{"finalizers":["keep","gke.networking.io/l4-ilb-v2"]}}` {
		t.Errorf("add: %s %v", p, ok)
	}
	if _, ok := finalizersPatch(k, gkelb.Finalizer(gkelb.ModeILBLegacy)); ok {
		t.Error("an unchanged finalizer is patched")
	}
	if p, ok := finalizersPatch(k, ""); !ok || p != `{"metadata":{"finalizers":["keep"]}}` {
		t.Errorf("remove: %s %v", p, ok)
	}
	if _, ok := statusPatch(k, "10.0.0.5"); ok {
		t.Error("an unchanged status is patched")
	}
	if p, ok := statusPatch(k, "127.0.0.1"); !ok || p != `{"status":{"loadBalancer":{"ingress":[{"ip":"127.0.0.1","ipMode":"Proxy"}]}}}` {
		t.Errorf("status: %s", p)
	}
	// An address of its own (an external Service's, #2365 round 5) is a
	// VIP kube-proxy takes, as on Google.
	if p, ok := statusPatch(k, "203.0.113.4"); !ok || p != `{"status":{"loadBalancer":{"ingress":[{"ip":"203.0.113.4","ipMode":"VIP"}]}}}` {
		t.Errorf("status: %s", p)
	}
	k.Spec.LoadBalancerClass = new(string)
	if k.wanted() {
		t.Error("a Service of another loadBalancerClass is GKE's")
	}
	// GKE's own classes.
	for class, internal := range map[string]bool{gkeClassInternal: true, gkeClassExternal: false} {
		c := class
		k.Spec.LoadBalancerClass = &c
		k.Metadata.Annotations = nil
		s := lbServiceOf(k)
		if !k.wanted() || s.Internal != internal || s.RBS == internal {
			t.Errorf("%s: %+v", class, s)
		}
	}
}
