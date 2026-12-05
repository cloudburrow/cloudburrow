package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

// The Events GKE records when a LoadBalancer Service's spec changes
// (#2427). ingress-gce's L4 controllers compare each update of a Service
// with the one before and record the first difference they meet, as
// needsUpdate in pkg/l4/controllers/l4netlbcontroller.go (the backend
// service based external load balancer) and l4controller.go (GKE
// subsetting's internal one) do (kubernetes/ingress-gce master, read
// 2026-12-03). Kubernetes' service controller, which makes the legacy
// target pool and instance group based ones, records no Event for a
// change (cloud-provider controllers/service/controller.go needsUpdate
// only logs), so they get none.
//
// Not recorded (docs/gaps.md, 2026-12-03): SessionAffinityConfig, whose
// messages print a pointer or a cmp.Diff, and the internal controller's
// TrafficDistribution, a pointer printed with %v.

// k8sServicePort is one of a Service's ports as the API serves it.
type k8sServicePort struct {
	Name        string
	Protocol    string
	AppProtocol *string
	Port        int
	TargetPort  json.RawMessage
	NodePort    int
}

// goString is the port as Go's %v prints a v1.ServicePort value in a
// slice: {Name Protocol AppProtocol Port TargetPort NodePort}, its
// TargetPort an intstr.IntOrString {Type IntVal StrVal}, a nil
// AppProtocol <nil>. A set AppProtocol is a pointer, which %v prints as
// its address; its value is printed here instead (docs/gaps.md).
func (p k8sServicePort) goString() string {
	app := "<nil>"
	if p.AppProtocol != nil {
		app = *p.AppProtocol
	}
	target := "{0 0 }"
	var n int
	var str string
	if json.Unmarshal(p.TargetPort, &n) == nil {
		target = "{0 " + strconv.Itoa(n) + " }"
	} else if json.Unmarshal(p.TargetPort, &str) == nil {
		target = "{1 0 " + str + "}"
	}
	return fmt.Sprintf("{%s %s %s %d %s %d}", p.Name, p.Protocol, app, p.Port, target, p.NodePort)
}

// portsString is a Service's ports as %v prints spec.ports.
func portsString(ps []k8sServicePort) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.goString()
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// portsEqualForLB is ingress-gce's portsEqualForLBService (ports.go): the
// same ports in order, by name, protocol, port, node port and target
// port.
func portsEqualForLB(a, b []k8sServicePort) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Name != y.Name || x.Protocol != y.Protocol || x.Port != y.Port || x.NodePort != y.NodePort ||
			string(x.TargetPort) != string(y.TargetPort) {
			return false
		}
	}
	return true
}

// listString is a string slice as %v prints it.
func listString(v []string) string { return "[" + strings.Join(v, " ") + "]" }

// mapString is a map[string]string as %v prints it: map[k:v ...], keys
// sorted.
func mapString(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ":" + m[k]
	}
	return "map[" + strings.Join(parts, " ") + "]"
}

// lbType is ingress-gce's GetLoadBalancerAnnotationType: Internal by the
// class or the type annotation, External otherwise.
func lbType(k k8sService) string {
	if c := k.Spec.LoadBalancerClass; c != nil {
		switch *c {
		case gkeClassInternal:
			return "Internal"
		case gkeClassExternal:
			return "External"
		}
	}
	for _, a := range []string{"networking.gke.io/load-balancer-type", "cloud.google.com/load-balancer-type"} {
		if v, ok := k.Metadata.Annotations[a]; ok {
			if v == "Internal" || v == "internal" {
				return "Internal"
			}
			return "External"
		}
	}
	return "External"
}

// wants are ingress-gce's WantsL4ILB and WantsL4NetLB: whether the
// Service wants an internal (external) load balancer, and its type as
// their Type Events print it.
func wants(k k8sService, internal bool) (bool, string) {
	if k.Spec.Type != "LoadBalancer" {
		return false, "Type : " + k.Spec.Type
	}
	if c := k.Spec.LoadBalancerClass; c != nil {
		if internal {
			return *c == gkeClassInternal, "Type : " + k.Spec.Type
		}
		return *c == gkeClassExternal, "Type : " + k.Spec.Type
	}
	t := lbType(k)
	return (t == "Internal") == internal, "Type : " + k.Spec.Type + ", LBType : " + t
}

// onlyStatusAnnotationsChanged is ingress-gce's
// OnlyStatusAnnotationsChanged: every changed annotation is the NEG
// status or a service.kubernetes.io one, which the controllers write.
func onlyStatusAnnotationsChanged(a, b map[string]string) bool {
	status := func(k string) bool {
		return k == "cloud.google.com/neg-status" || strings.HasPrefix(k, "service.kubernetes.io")
	}
	for k, v := range b {
		if w, ok := a[k]; (!ok || w != v) && !status(k) {
			return false
		}
	}
	for k, v := range a {
		if w, ok := b[k]; (!ok || w != v) && !status(k) {
			return false
		}
	}
	return true
}

// changeEvent is the Event ingress-gce's L4 controllers record for the
// Service's change from old to cur on cluster c, false for none.
func changeEvent(c gkelb.Cluster, old, cur k8sService) (gkeEvent, bool) {
	ev := func(reason, msg string) (gkeEvent, bool) {
		return gkeEvent{"Normal", reason, msg, gkeLBController}, true
	}
	// The internal controller runs with GKE subsetting; it skips a
	// Service of another loadBalancerClass.
	if c.Subsetting {
		cls := cur.Spec.LoadBalancerClass
		if cls == nil || *cls == gkeClassInternal {
			if e, ok := ilbChange(old, cur); ok {
				return ev(e[0], e[1])
			}
		}
	}
	// The external controller handles a Service backend service based
	// before or after the change (isRBSBasedService).
	if rbs(c, old) || rbs(c, cur) {
		if e, ok := netLBChange(old, cur); ok {
			return ev(e[0], e[1])
		}
	}
	return gkeEvent{}, false
}

// rbs is whether k is a backend service based external load balancer's
// Service on c.
func rbs(c gkelb.Cluster, k k8sService) bool {
	if !k.wanted() {
		return false
	}
	return gkelb.ModeOf(c, lbServiceOf(k)) == gkelb.ModeNetLBRBS
}

// netLBChange is l4netlbcontroller.go's needsUpdate: the reason and
// message of the first difference.
func netLBChange(old, cur k8sService) ([2]string, bool) {
	ow, ot := wants(old, false)
	nw, nt := wants(cur, false)
	if ow != nw {
		return [2]string{"Type", ot + " -> " + nt}, true
	}
	if !nw && !ow {
		return [2]string{}, false
	}
	o, n := old.Spec, cur.Spec
	switch {
	case !reflect.DeepEqual(o.LoadBalancerSourceRanges, n.LoadBalancerSourceRanges):
		return [2]string{"LoadBalancerSourceRanges", listString(o.LoadBalancerSourceRanges) + " -> " + listString(n.LoadBalancerSourceRanges)}, true
	case !portsEqualForLB(o.Ports, n.Ports):
		return [2]string{"Ports", portsString(o.Ports) + " -> " + portsString(n.Ports)}, true
	case o.SessionAffinity != n.SessionAffinity:
		return [2]string{"SessionAffinity", o.SessionAffinity + " -> " + n.SessionAffinity}, true
	}
	if e, ok := ipChange(old, cur); ok {
		return e, true
	}
	switch {
	case !reflect.DeepEqual(old.Metadata.Annotations, cur.Metadata.Annotations):
		return [2]string{"Annotations", mapString(old.Metadata.Annotations) + " -> " + mapString(cur.Metadata.Annotations)}, true
	case o.ExternalTrafficPolicy != n.ExternalTrafficPolicy:
		return [2]string{"ExternalTrafficPolicy", o.ExternalTrafficPolicy + " -> " + n.ExternalTrafficPolicy}, true
	case o.HealthCheckNodePort != n.HealthCheckNodePort:
		return [2]string{"HealthCheckNodePort", strconv.Itoa(o.HealthCheckNodePort) + " -> " + strconv.Itoa(n.HealthCheckNodePort)}, true
	case !reflect.DeepEqual(o.IPFamilies, n.IPFamilies):
		// With the dual-stack flag (UNVERIFIED, re-read 2026-12-03 in
		// ingress-gce's pkg/l4/controllers: that GKE runs it on,
		// docs/gaps.md).
		return [2]string{"IPFamilies", listString(o.IPFamilies) + " -> " + listString(n.IPFamilies)}, true
	}
	return [2]string{}, false
}

// ilbChange is l4controller.go's needsUpdate.
func ilbChange(old, cur k8sService) ([2]string, bool) {
	ow, ot := wants(old, true)
	nw, nt := wants(cur, true)
	if ow != nw {
		return [2]string{"Type", ot + " -> " + nt}, true
	}
	if !nw && !ow {
		return [2]string{}, false
	}
	o, n := old.Spec, cur.Spec
	switch {
	case !reflect.DeepEqual(o.LoadBalancerSourceRanges, n.LoadBalancerSourceRanges):
		return [2]string{"LoadBalancerSourceRanges", listString(o.LoadBalancerSourceRanges) + " -> " + listString(n.LoadBalancerSourceRanges)}, true
	case !portsEqualForLB(o.Ports, n.Ports) || o.SessionAffinity != n.SessionAffinity:
		// Two spaces before the last %v, as in the source.
		return [2]string{"Ports/SessionAffinity", "Ports " + portsString(o.Ports) + ", SessionAffinity " + o.SessionAffinity +
			" -> Ports " + portsString(n.Ports) + ", SessionAffinity  " + n.SessionAffinity}, true
	}
	if e, ok := ipChange(old, cur); ok {
		return e, true
	}
	switch {
	case !reflect.DeepEqual(old.Metadata.Annotations, cur.Metadata.Annotations) &&
		!onlyStatusAnnotationsChanged(old.Metadata.Annotations, cur.Metadata.Annotations):
		return [2]string{"Annotations", mapString(old.Metadata.Annotations) + " -> " + mapString(cur.Metadata.Annotations)}, true
	case old.Metadata.UID != cur.Metadata.UID:
		return [2]string{"UID", old.Metadata.UID + " -> " + cur.Metadata.UID}, true
	case o.ExternalTrafficPolicy != n.ExternalTrafficPolicy:
		return [2]string{"ExternalTrafficPolicy", o.ExternalTrafficPolicy + " -> " + n.ExternalTrafficPolicy}, true
	case o.HealthCheckNodePort != n.HealthCheckNodePort:
		return [2]string{"HealthCheckNodePort", strconv.Itoa(o.HealthCheckNodePort) + " -> " + strconv.Itoa(n.HealthCheckNodePort)}, true
	case !reflect.DeepEqual(o.IPFamilies, n.IPFamilies):
		return [2]string{"IPFamilies", listString(o.IPFamilies) + " -> " + listString(n.IPFamilies)}, true
	}
	return [2]string{}, false
}

// ipChange is both controllers' loadBalancerIP and externalIPs checks.
func ipChange(old, cur k8sService) ([2]string, bool) {
	o, n := old.Spec, cur.Spec
	if o.LoadBalancerIP != n.LoadBalancerIP {
		return [2]string{"LoadbalancerIP", o.LoadBalancerIP + " -> " + n.LoadBalancerIP}, true
	}
	if len(o.ExternalIPs) != len(n.ExternalIPs) {
		return [2]string{"ExternalIP", "Count: " + strconv.Itoa(len(o.ExternalIPs)) + " -> " + strconv.Itoa(len(n.ExternalIPs))}, true
	}
	for i := range o.ExternalIPs {
		if o.ExternalIPs[i] != n.ExternalIPs[i] {
			return [2]string{"ExternalIP", "Added: " + n.ExternalIPs[i]}, true
		}
	}
	return [2]string{}, false
}
