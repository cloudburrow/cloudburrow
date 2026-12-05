package main

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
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
// The messages are printed as the source prints them, from k8s.io/api's
// own types (#2438): Ports with %v, a set appProtocol (a *string field)
// as the address %v prints; the internal controller's
// SessionAffinityConfig with %v (k8s.io/api's generated String: nil, or
// &SessionAffinityConfig{ClientIP:&ClientIPConfig{TimeoutSeconds:*600,},})
// and TrafficDistribution with %v (a *string: its address); the
// external one's SessionAffinityConfig as "old -> new " and go-cmp's
// cmp.Diff, whose spacing go-cmp varies on purpose.

// portsString is a Service's ports as %v prints spec.ports.
func portsString(ps []corev1.ServicePort) string { return fmt.Sprintf("%v", ps) }

// portsEqualForLB is ingress-gce's portsEqualForLBService (ports.go): the
// same ports in order, by name, protocol, port, node port and target
// port.
func portsEqualForLB(a, b []corev1.ServicePort) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Name != y.Name || x.Protocol != y.Protocol || x.Port != y.Port || x.NodePort != y.NodePort ||
			x.TargetPort != y.TargetPort {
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

// changeEvent is the first spec-change Event ingress-gce's L4 controllers
// record for the Service's change from old to cur on cluster c, false for
// none: changeEvents' first that is not the L4LBConfig warning.
func changeEvent(c gkelb.Cluster, old, cur k8sService) (gkeEvent, bool) {
	for _, e := range changeEvents(c, old, cur) {
		if e.reason != reasonL4LBConfigAnnotationRemoved {
			return e, true
		}
	}
	return gkeEvent{}, false
}

// The L4LBConfig annotation and the warning both controllers record when
// an update removes it (ingress-gce pkg/l4/annotations/service.go's
// L4LBConfigKey, pkg/l4/controllers/l4lbcommon.go's
// ReasonL4LBConfigAnnotationRemoved, master, read 2026-12-03). The
// warning reads the annotation alone, not the L4LBConfig it names, so it
// is recorded although CloudBurrow serves no L4LBConfig: Google documents
// neither the resource nor the annotation for GKE (#2442, docs/gaps.md).
const (
	l4LBConfigKey                     = "networking.gke.io/l4lb-config"
	reasonL4LBConfigAnnotationRemoved = "L4LBConfigAnnotationRemoved"
)

// l4LBConfigRemoved is whether the update from old to cur removed the
// L4LBConfig annotation.
func l4LBConfigRemoved(old, cur k8sService) bool {
	_, had := old.Metadata.Annotations[l4LBConfigKey]
	_, has := cur.Metadata.Annotations[l4LBConfigKey]
	return had && !has
}

// l4LBConfigWarning is the warning's Event.
var l4LBConfigWarning = gkeEvent{"Warning", reasonL4LBConfigAnnotationRemoved, "L4LBConfig annotation has been removed", gkeLBController}

// changeEvents are the Events ingress-gce's L4 controllers' update
// handlers record for the Service's change from old to cur on cluster c,
// in order: the internal controller's needsUpdate (l4controller.go), then
// the external one's shouldProcessService and needsUpdate
// (l4netlbcontroller.go). Each records the L4LBConfig warning where its
// source does, and its first difference.
func changeEvents(c gkelb.Cluster, old, cur k8sService) []gkeEvent {
	var out []gkeEvent
	ev := func(e [2]string) gkeEvent { return gkeEvent{"Normal", e[0], e[1], gkeLBController} }
	// The internal controller runs with GKE subsetting; it skips a
	// Service of another loadBalancerClass.
	if c.Subsetting {
		cls := cur.Spec.LoadBalancerClass
		if cls == nil || *cls == gkeClassInternal {
			// The warning after the Type check, for a Service that
			// wants the internal load balancer before and after.
			ow, _ := wants(old, true)
			nw, _ := wants(cur, true)
			if ow && nw && l4LBConfigRemoved(old, cur) {
				out = append(out, l4LBConfigWarning)
			}
			if e, ok := ilbChange(old, cur); ok {
				out = append(out, ev(e))
			}
		}
	}
	// The external controller handles a Service backend service based
	// before or after the change (isRBSBasedService); its
	// shouldProcessService records the warning before needsUpdate.
	if rbs(c, old) || rbs(c, cur) {
		if l4LBConfigRemoved(old, cur) {
			out = append(out, l4LBConfigWarning)
		}
		if e, ok := netLBChange(old, cur); ok {
			out = append(out, ev(e))
		}
	}
	return out
}

// hasFinalizer is whether k carries the finalizer f.
func hasFinalizer(k k8sService, f string) bool {
	for _, g := range k.Metadata.Finalizers {
		if g == f {
			return true
		}
	}
	return false
}

// addEvents are the ADD Events ingress-gce's L4 controllers' add handlers
// record when their informer first sees the Service (#2442): the
// internal controller's for a Service that wants its load balancer or
// carries its finalizer (needsDeletion: being deleted, or no longer
// wanting it), the external one's for a backend service based Service
// (isRBSBasedService) that wants its load balancer, or carries its
// finalizer or class and is being deleted or no longer wants it
// (needsAddition, needsDeletion). Its message is the Service's key.
func addEvents(c gkelb.Cluster, k k8sService) []gkeEvent {
	var out []gkeEvent
	add := gkeEvent{"Normal", "ADD", k.key(), gkeLBController}
	cls := k.Spec.LoadBalancerClass
	if c.Subsetting && (cls == nil || *cls == gkeClassInternal) {
		if w, _ := wants(k, true); w || hasFinalizer(k, gkelb.Finalizer(gkelb.ModeILBSubsetting)) {
			out = append(out, add)
		}
	}
	if cls != nil && *cls != gkeClassExternal {
		return out
	}
	fin := hasFinalizer(k, gkelb.Finalizer(gkelb.ModeNetLBRBS))
	isRBS := k.Spec.Type == "LoadBalancer" && (fin || gkelb.ModeOf(c, lbServiceOf(k)) == gkelb.ModeNetLBRBS)
	w, _ := wants(k, false)
	if isRBS && (w || ((fin || cls != nil) && (k.Metadata.DeletionTimestamp != "" || !w))) {
		out = append(out, add)
	}
	return out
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
	if diff := cmp.Diff(o.SessionAffinityConfig, n.SessionAffinityConfig); diff != "" {
		return [2]string{"SessionAffinityConfig", "old -> new " + diff}, true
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
	case !reflect.DeepEqual(o.SessionAffinityConfig, n.SessionAffinityConfig):
		return [2]string{"SessionAffinityConfig", fmt.Sprintf("%v -> %v", o.SessionAffinityConfig, n.SessionAffinityConfig)}, true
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
	case o.TrafficDistribution != n.TrafficDistribution:
		// The pointers, as the source compares them: two reads of a
		// Service with one set always differ (#2438).
		return [2]string{"TrafficDistribution", fmt.Sprintf("%v -> %v", o.TrafficDistribution, n.TrafficDistribution)}, true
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
