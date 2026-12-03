package main

import (
	"encoding/json"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

func svcOf(t *testing.T, js string) k8sService {
	t.Helper()
	var k k8sService
	if err := json.Unmarshal([]byte(js), &k); err != nil {
		t.Fatal(err)
	}
	return k
}

// The spec-change Events of ingress-gce's L4 controllers (#2427), with
// their reasons and messages as needsUpdate records them; the messages'
// %v renderings were checked against k8s.io/api's types (2026-12-03).
func TestGKEServiceChangeEvents2427(t *testing.T) {
	c := gkelb.Cluster{Subsetting: true, Version: "1.35.1-gke.1"}
	rbsBase := `{"metadata":{"name":"s","namespace":"d","uid":"u1","annotations":{"cloud.google.com/l4-rbs":"enabled"}},
		"spec":{"type":"LoadBalancer","externalTrafficPolicy":"Cluster","sessionAffinity":"None","ipFamilies":["IPv4"],
		"ports":[{"name":"dns","protocol":"TCP","port":53,"targetPort":5353,"nodePort":30053}]}}`
	ilbBase := `{"metadata":{"name":"s","namespace":"d","uid":"u1","annotations":{"networking.gke.io/load-balancer-type":"Internal"}},
		"spec":{"type":"LoadBalancer","externalTrafficPolicy":"Cluster","sessionAffinity":"None",
		"ports":[{"protocol":"UDP","port":53,"targetPort":"dns","nodePort":30054}]}}`
	edit := func(js string, f func(*k8sService)) k8sService {
		k := svcOf(t, js)
		f(&k)
		return k
	}
	for _, tc := range []struct {
		name          string
		old, cur      k8sService
		reason, msg   string
		none          bool
		wantComponent string
	}{
		{name: "netlb ports", old: svcOf(t, rbsBase), cur: edit(rbsBase, func(k *k8sService) { k.Spec.Ports[0].NodePort = 30099 }),
			reason: "Ports", msg: "[{dns TCP <nil> 53 {0 5353 } 30053}] -> [{dns TCP <nil> 53 {0 5353 } 30099}]"},
		{name: "netlb source ranges", old: svcOf(t, rbsBase), cur: edit(rbsBase, func(k *k8sService) { k.Spec.LoadBalancerSourceRanges = []string{"10.0.0.0/8"} }),
			reason: "LoadBalancerSourceRanges", msg: "[] -> [10.0.0.0/8]"},
		{name: "netlb affinity", old: svcOf(t, rbsBase), cur: edit(rbsBase, func(k *k8sService) { k.Spec.SessionAffinity = "ClientIP" }),
			reason: "SessionAffinity", msg: "None -> ClientIP"},
		{name: "netlb policy", old: svcOf(t, rbsBase), cur: edit(rbsBase, func(k *k8sService) { k.Spec.ExternalTrafficPolicy = "Local" }),
			reason: "ExternalTrafficPolicy", msg: "Cluster -> Local"},
		{name: "netlb ip", old: svcOf(t, rbsBase), cur: edit(rbsBase, func(k *k8sService) { k.Spec.LoadBalancerIP = "203.0.113.9" }),
			reason: "LoadbalancerIP", msg: " -> 203.0.113.9"},
		{name: "netlb annotations", old: svcOf(t, rbsBase), cur: edit(rbsBase, func(k *k8sService) {
			k.Metadata.Annotations["service.kubernetes.io/healthcheck"] = "k8s2-x"
		}), reason: "Annotations", msg: "map[cloud.google.com/l4-rbs:enabled] -> map[cloud.google.com/l4-rbs:enabled service.kubernetes.io/healthcheck:k8s2-x]"},
		{name: "netlb type", old: svcOf(t, rbsBase), cur: edit(rbsBase, func(k *k8sService) { k.Spec.Type = "ClusterIP" }),
			reason: "Type", msg: "Type : LoadBalancer, LBType : External -> Type : ClusterIP"},
		{name: "ilb ports", old: svcOf(t, ilbBase), cur: edit(ilbBase, func(k *k8sService) { k.Spec.Ports[0].Port = 54 }),
			reason: "Ports/SessionAffinity", msg: "Ports [{ UDP <nil> 53 {1 0 dns} 30054}], SessionAffinity None -> Ports [{ UDP <nil> 54 {1 0 dns} 30054}], SessionAffinity  None"},
		{name: "ilb status annotations only", old: svcOf(t, ilbBase), cur: edit(ilbBase, func(k *k8sService) {
			k.Metadata.Annotations["service.kubernetes.io/backend-service"] = "k8s2-x"
		}), none: true},
		{name: "ilb external ips", old: svcOf(t, ilbBase), cur: edit(ilbBase, func(k *k8sService) { k.Spec.ExternalIPs = []string{"10.1.1.1"} }),
			reason: "ExternalIP", msg: "Count: 0 -> 1"},
		{name: "ilb hc node port", old: svcOf(t, ilbBase), cur: edit(ilbBase, func(k *k8sService) { k.Spec.HealthCheckNodePort = 31000 }),
			reason: "HealthCheckNodePort", msg: "0 -> 31000"},
		{name: "ilb to external", old: svcOf(t, ilbBase), cur: edit(ilbBase, func(k *k8sService) { k.Metadata.Annotations = map[string]string{} }),
			reason: "Type", msg: "Type : LoadBalancer, LBType : Internal -> Type : LoadBalancer, LBType : External"},
		{name: "target pool: the service controller records none", old: edit(rbsBase, func(k *k8sService) { k.Metadata.Annotations = nil }),
			cur: edit(rbsBase, func(k *k8sService) { k.Metadata.Annotations = nil; k.Spec.ExternalTrafficPolicy = "Local" }), none: true},
	} {
		e, ok := changeEvent(c, tc.old, tc.cur)
		if tc.none {
			if ok {
				t.Errorf("%s: %+v, want none", tc.name, e)
			}
			continue
		}
		if !ok || e.reason != tc.reason || e.message != tc.msg || e.typ != "Normal" || e.component != gkeLBController {
			t.Errorf("%s: %+v, want Normal %s %q", tc.name, e, tc.reason, tc.msg)
		}
	}
	// Without subsetting the internal controller does not run.
	if e, ok := changeEvent(gkelb.Cluster{Version: "1.35.1-gke.1"}, svcOf(t, ilbBase),
		edit(ilbBase, func(k *k8sService) { k.Spec.HealthCheckNodePort = 31000 })); ok {
		t.Errorf("legacy internal: %+v, want none", e)
	}
}
