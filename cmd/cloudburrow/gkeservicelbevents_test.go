package main

import (
	"encoding/json"
	"regexp"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	corev1 "k8s.io/api/core/v1"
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

// The SessionAffinityConfig and TrafficDistribution Events and a set
// appProtocol, printed as ingress-gce's source prints them (#2438): the
// internal controller's SessionAffinityConfig with %v (k8s.io/api's
// generated String: nil, or &SessionAffinityConfig{...}) and
// TrafficDistribution with %v (a *string: its address), the external
// one's SessionAffinityConfig as "old -> new " and cmp.Diff (whose
// spacing go-cmp varies on purpose), and Ports' appProtocol as %v prints
// a *string field: its address.
func TestGKEServiceAffinityConfigTrafficDistributionEvents2438(t *testing.T) {
	c := gkelb.Cluster{Subsetting: true, Version: "1.35.1-gke.1"}
	rbsBase := `{"metadata":{"name":"s","namespace":"d","uid":"u1","annotations":{"cloud.google.com/l4-rbs":"enabled"}},
		"spec":{"type":"LoadBalancer","externalTrafficPolicy":"Cluster","sessionAffinity":"ClientIP",
		"ports":[{"name":"t","protocol":"TCP","port":80,"targetPort":8080,"nodePort":31234}]}}`
	ilbBase := `{"metadata":{"name":"s","namespace":"d","uid":"u1","annotations":{"networking.gke.io/load-balancer-type":"Internal"}},
		"spec":{"type":"LoadBalancer","externalTrafficPolicy":"Cluster","sessionAffinity":"ClientIP",
		"ports":[{"protocol":"TCP","port":80,"targetPort":8080,"nodePort":31234}]}}`
	withSAC := func(js string, secs int) k8sService {
		k := svcOf(t, js)
		if secs > 0 {
			s := int32(secs)
			k.Spec.SessionAffinityConfig = &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: &s}}
		}
		return k
	}
	check := func(name string, e gkeEvent, ok bool, reason string, msg *regexp.Regexp) {
		t.Helper()
		if !ok || e.reason != reason || !msg.MatchString(e.message) || e.typ != "Normal" || e.component != gkeLBController {
			t.Errorf("%s: %+v, want Normal %s matching %s", name, e, reason, msg)
		}
	}
	// Internal: "%v -> %v" of two *SessionAffinityConfig.
	e, ok := changeEvent(c, withSAC(ilbBase, 0), withSAC(ilbBase, 600))
	check("ilb affinity config set", e, ok, "SessionAffinityConfig", regexp.MustCompile(`^nil -> &SessionAffinityConfig\{ClientIP:&ClientIPConfig\{TimeoutSeconds:\*600,\},\}$`))
	e, ok = changeEvent(c, withSAC(ilbBase, 600), withSAC(ilbBase, 900))
	check("ilb affinity config changed", e, ok, "SessionAffinityConfig", regexp.MustCompile(`^&SessionAffinityConfig\{ClientIP:&ClientIPConfig\{TimeoutSeconds:\*600,\},\} -> &SessionAffinityConfig\{ClientIP:&ClientIPConfig\{TimeoutSeconds:\*900,\},\}$`))
	if e, ok := changeEvent(c, withSAC(ilbBase, 600), withSAC(ilbBase, 600)); ok {
		t.Errorf("ilb same affinity config: %+v, want none (reflect.DeepEqual)", e)
	}
	// External: "old -> new " and cmp.Diff of the two.
	e, ok = changeEvent(c, withSAC(rbsBase, 600), withSAC(rbsBase, 900))
	check("netlb affinity config", e, ok, "SessionAffinityConfig",
		regexp.MustCompile(`^old -> new [\s\x{a0}]*&v1\.SessionAffinityConfig\{\n-[\s\x{a0}]*ClientIP: &v1\.ClientIPConfig\{TimeoutSeconds: &600\},\n\+[\s\x{a0}]*ClientIP: &v1\.ClientIPConfig\{TimeoutSeconds: &900\},\n[\s\x{a0}]*\}\n$`))
	if e, ok := changeEvent(c, withSAC(rbsBase, 600), withSAC(rbsBase, 600)); ok {
		t.Errorf("netlb same affinity config: %+v, want none", e)
	}
	// Internal: TrafficDistribution, two *string compared and printed as
	// pointers, so two reads of one value differ.
	td := func(v string) k8sService {
		k := svcOf(t, ilbBase)
		if v != "" {
			k.Spec.TrafficDistribution = &v
		}
		return k
	}
	e, ok = changeEvent(c, td(""), td("PreferClose"))
	check("ilb traffic distribution set", e, ok, "TrafficDistribution", regexp.MustCompile(`^<nil> -> 0x[0-9a-f]+$`))
	e, ok = changeEvent(c, td("PreferClose"), td("PreferClose"))
	check("ilb traffic distribution reread", e, ok, "TrafficDistribution", regexp.MustCompile(`^0x[0-9a-f]+ -> 0x[0-9a-f]+$`))
	if e, ok := changeEvent(c, td(""), td("")); ok {
		t.Errorf("ilb no traffic distribution: %+v, want none", e)
	}
	// The external controller does not compare TrafficDistribution.
	rtd := svcOf(t, rbsBase)
	v := "PreferClose"
	rtd.Spec.TrafficDistribution = &v
	if e, ok := changeEvent(c, svcOf(t, rbsBase), rtd); ok {
		t.Errorf("netlb traffic distribution: %+v, want none", e)
	}
	// A set appProtocol is a pointer field: %v prints its address.
	app := svcOf(t, rbsBase)
	h := "http"
	app.Spec.Ports[0].AppProtocol = &h
	moved := svcOf(t, rbsBase)
	moved.Spec.Ports[0].AppProtocol = &h
	moved.Spec.Ports[0].NodePort = 31235
	e, ok = changeEvent(c, app, moved)
	check("netlb ports with appProtocol", e, ok, "Ports",
		regexp.MustCompile(`^\[\{t TCP 0x[0-9a-f]+ 80 \{0 8080 \} 31234\}\] -> \[\{t TCP 0x[0-9a-f]+ 80 \{0 8080 \} 31235\}\]$`))
}
