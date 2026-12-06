package main

import (
	"encoding/json"
	"errors"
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
		if ip, port := gkeNodeSource(a, "172.18.0.3"); ip+" "+port != want {
			t.Errorf("%s: %s %s", src, ip, port)
		}
	}
	// An IPv6 rule's node address takes an IPv6 client (#2481); a client
	// of the other family is the node's own.
	for src, want := range map[string]string{"[2600:1900:4000:1::]:4000": "2600:1900:4000:1:: 4000", "[::1]:4000": " 0", "10.0.0.2:4000": " 0"} {
		if ip, port := gkeNodeSource(netip.MustParseAddrPort(src), "fc00:f853:ccd:e793::3"); ip+" "+port != want {
			t.Errorf("IPv6 %s: %s %s", src, ip, port)
		}
	}
	if ip, _ := gkeNodeSource(netip.MustParseAddrPort("[2600:1900:4000:1::]:4000"), "172.18.0.3"); ip != "" {
		t.Errorf("an IPv6 client of an IPv4 node address: %s", ip)
	}
	for _, want := range []string{"ip -6 rule add fwmark 0x2365/0x2365 lookup 2365", "ip -6 route replace local ::/0 dev lo table 2365", "table ip6 cloudburrow-lb6"} {
		if !strings.Contains(gkeNodeScript, want) {
			t.Errorf("the node script has no %s", want)
		}
	}
	if !strings.Contains(gkeNodeSourceScript, "setsockopt($s,41,75,") {
		t.Error("the source script does not set IPV6_TRANSPARENT")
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

// The resource annotations are set and the stale ones removed, and each
// controller's Events have its reasons, messages and source.
func TestGKEServiceLBAnnotationsAndEvents(t *testing.T) {
	var k k8sService
	k.Metadata.Namespace, k.Metadata.Name = "default", "mix"
	k.Metadata.Annotations = map[string]string{"service.kubernetes.io/l3-forwarding-rule": "k8s2-l3-x", "other": "kept",
		"service.kubernetes.io/backend-service": "k8s2-x"}
	p, ok := annotationsPatch(k, map[string]string{"service.kubernetes.io/backend-service": "k8s2-x", "service.kubernetes.io/tcp-forwarding-rule": "k8s2-tcp-x"})
	if !ok || p != `{"metadata":{"annotations":{"service.kubernetes.io/l3-forwarding-rule":null,"service.kubernetes.io/tcp-forwarding-rule":"k8s2-tcp-x"}}}` {
		t.Fatalf("patch %v %s", ok, p)
	}
	k.Metadata.Annotations = map[string]string{"other": "kept"}
	if _, ok := annotationsPatch(k, nil); ok {
		t.Error("a patch with nothing to change")
	}
	k.Spec.IPFamilies = []string{"IPv4"}
	for _, c := range []struct {
		got  gkeEvent
		want string
	}{
		{ensuredEvent(gkelb.ModeNetLBRBS, k), "Normal SyncLoadBalancerSuccessful loadbalancer-controller: Successfully ensured IPv4 External LoadBalancer resources"},
		{ensuredEvent(gkelb.ModeILBSubsetting, k), "Normal SyncLoadBalancerSuccessful loadbalancer-controller: Successfully ensured IPv4 load balancer resources"},
		{ensuredEvent(gkelb.ModeNetLBTargetPool, k), "Normal EnsuredLoadBalancer service-controller: Ensured load balancer"},
		{failedEvent(gkelb.ModeNetLBRBS, errors.New("e")), "Warning SyncExternalLoadBalancerFailed loadbalancer-controller: Error ensuring Resource for L4 External LoadBalancer, err: e"},
		{failedEvent(gkelb.ModeILBSubsetting, errors.New("e")), "Warning SyncLoadBalancerFailed loadbalancer-controller: Error syncing load balancer: e"},
		{failedEvent(gkelb.ModeILBLegacy, errors.New("e")), "Warning SyncLoadBalancerFailed service-controller: Error syncing load balancer: failed to ensure load balancer: e"},
	} {
		if g := c.got.typ + " " + c.got.reason + " " + c.got.component + ": " + c.got.message; g != c.want {
			t.Errorf("got %q\nwant %q", g, c.want)
		}
	}
	a, b := deletionEvents("gke.networking.io/l4-netlb-v2", "default/mix")
	if a.message != "Deleting L4 External LoadBalancer for default/mix" || b.message != "Deleted L4 External LoadBalancer" {
		t.Errorf("deletion %v %v", a, b)
	}
	a, b = deletionEvents("service.kubernetes.io/load-balancer-cleanup", "default/mix")
	if a.component != "service-controller" || a.message != "Deleting load balancer" || b.reason != "DeletedLoadBalancer" {
		t.Errorf("legacy deletion %v %v", a, b)
	}
	k.Metadata.Finalizers = []string{"x", "gke.networking.io/l4-ilb-v2"}
	if ourFinalizer(k) != "gke.networking.io/l4-ilb-v2" {
		t.Error("ourFinalizer")
	}
}
