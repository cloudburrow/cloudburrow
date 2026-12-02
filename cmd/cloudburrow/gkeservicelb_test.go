package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

func TestGKENodeRelayScriptAnswersOnceConnected(t *testing.T) {
	if gkeNodeRelayScript == tcpRelayScript || !strings.Contains(gkeNodeRelayScript, `or exit 1; syswrite(STDOUT,"+");`) {
		t.Fatalf("relay script: %s", gkeNodeRelayScript)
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
	k.Spec.LoadBalancerClass = new(string)
	if k.wanted() {
		t.Error("a Service of another loadBalancerClass is GKE's")
	}
}
