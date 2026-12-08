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
// in order (handle's).
func changeEvents(c gkelb.Cluster, old, cur k8sService) []gkeEvent {
	return handle(c, &old, cur).events
}

// addEvents are the Events ingress-gce's L4 controllers' add handlers
// record when their informer first sees the Service (#2442): handle's
// with no old Service.
func addEvents(c gkelb.Cluster, k k8sService) []gkeEvent {
	return handle(c, nil, k).events
}

// handled is what the two L4 controllers' Service handlers did with one
// of their informer's deliveries: the Events they recorded, in order, and
// whether each enqueued the Service for a sync, whose success records
// SyncLoadBalancerSuccessful (#2492).
type handled struct {
	events     []gkeEvent
	ilb, netLB bool
	// svc is whether Kubernetes' service controller's update handler
	// enqueued the Service (#2511): needsUpdate or needsCleanup.
	svc bool
	// resync is whether it was the informer's resync (or a relist's
	// delivery of an unchanged Service), old and new one object (#2587).
	resync bool
}

// svcNeedsUpdate is the service controller's needsUpdate
// (kubernetes/cloud-provider controllers/service/controller.go, master
// e951bd602, read 2026-12-03): whether an update from old to cur is one
// its informer's UpdateFunc enqueues (with needsCleanup). A resync's
// delivery (old equal to cur) is not.
func svcNeedsUpdate(old, cur k8sService) bool {
	// wantsLoadBalancer: a LoadBalancer Service with no class.
	wl := func(k k8sService) bool { return k.Spec.Type == "LoadBalancer" && k.Spec.LoadBalancerClass == nil }
	o, n := old.Spec, cur.Spec
	switch {
	case !wl(old) && !wl(cur):
		return false
	case wl(old) != wl(cur):
		return true
	case !reflect.DeepEqual(o.LoadBalancerSourceRanges, n.LoadBalancerSourceRanges):
		return true
	case !svcPortsEqualForLB(o.Ports, n.Ports) || o.SessionAffinity != n.SessionAffinity:
		return true
	case !reflect.DeepEqual(o.SessionAffinityConfig, n.SessionAffinityConfig):
		return true
	case o.LoadBalancerIP != n.LoadBalancerIP, !reflect.DeepEqual(o.ExternalIPs, n.ExternalIPs) && !(len(o.ExternalIPs) == 0 && len(n.ExternalIPs) == 0):
		return true
	case !reflect.DeepEqual(old.Metadata.Annotations, cur.Metadata.Annotations) && !(len(old.Metadata.Annotations) == 0 && len(cur.Metadata.Annotations) == 0):
		return true
	case old.Metadata.UID != cur.Metadata.UID, o.ExternalTrafficPolicy != n.ExternalTrafficPolicy, o.HealthCheckNodePort != n.HealthCheckNodePort:
		return true
	}
	return len(o.IPFamilies) != len(n.IPFamilies)
}

// svcPortsEqualForLB is the service controller's portsEqualForLB: its
// portEqualForLB also compares appProtocol.
func svcPortsEqualForLB(a, b []corev1.ServicePort) bool {
	if !portsEqualForLB(a, b) {
		return false
	}
	for i := range a {
		if !reflect.DeepEqual(a[i].AppProtocol, b[i].AppProtocol) {
			return false
		}
	}
	return true
}

// svcNeedsCleanup is the service controller's needsCleanup: it carries
// the load balancer cleanup finalizer and is being deleted or is no
// LoadBalancer.
func svcNeedsCleanup(k k8sService) bool {
	return hasFinalizer(k, "service.kubernetes.io/load-balancer-cleanup") && (k.Metadata.DeletionTimestamp != "" || k.Spec.Type != "LoadBalancer")
}

// The finalizers whose unexpected removal both controllers warn of
// (l4lbcommon.go's warnL4FinalizerRemoved, which ranges over a map, so
// in no set order; this is one): the legacy internal controller's, the
// internal and external ones' and the service controller's.
var l4WarnedFinalizers = []string{"gke.networking.io/l4-ilb-v1", "gke.networking.io/l4-ilb-v2", "gke.networking.io/l4-netlb-v2",
	"service.kubernetes.io/load-balancer-cleanup"}

// finalizerWarnings are warnL4FinalizerRemoved's Events: an update that
// removes one of l4WarnedFinalizers from a Service not being deleted.
func finalizerWarnings(old *k8sService, cur k8sService) []gkeEvent {
	if old == nil || cur.Metadata.DeletionTimestamp != "" {
		return nil
	}
	var out []gkeEvent
	for _, f := range l4WarnedFinalizers {
		if hasFinalizer(*old, f) && !hasFinalizer(cur, f) {
			out = append(out, gkeEvent{"Warning", "UnexpectedlyRemovedFinalizer", "Finalizer " + f + " was unexpectedly removed from the service.",
				gkeLBController})
		}
	}
	return out
}

// conflictingConfiguration is the external controller's warning for a
// Service of its class that asks for an internal load balancer by the
// annotation (l4netlbcontroller.go's shouldProcessService).
var conflictingConfiguration = gkeEvent{"Warning", "ConflictingConfiguration",
	`loadBalancerClass conflicts with networking.gke.io/load-balancer-type: "Internal" annotation. External LoadBalancer Service provisioned.`,
	gkeLBController}

// handle is what ingress-gce's L4 controllers' Service handlers do with
// one delivery of their informer (kubernetes/ingress-gce master,
// pkg/l4/controllers, read 2026-12-03): the add handlers' for a Service
// first seen (old nil), the update handlers' otherwise. A resync, or a
// relist of an unchanged Service, delivers an old equal to cur (the same
// resourceVersion: reflect.DeepEqual in the source), which each
// controller enqueues again when it wants the Service's load balancer.
//
// The internal controller (l4controller.go, run with GKE subsetting)
// goes first, as it registered its handlers first: its add handler
// records ADD and enqueues a Service that wants its load balancer or
// needs deleting; its update handler's needsUpdate warns of a removed
// finalizer, then records its first difference (and the L4LBConfig
// warning), and the Service is enqueued for a difference, a deletion or
// a resync. The external controller (l4netlbcontroller.go) runs
// shouldProcessService for both: the ConflictingConfiguration warning,
// the finalizer warnings, then for a backend service based Service the
// L4LBConfig warning, needsAddition (ADD) or needsUpdate, needsDeletion
// and the resync.
func handle(c gkelb.Cluster, old *k8sService, cur k8sService) handled {
	var h handled
	h.svc = old != nil && (svcNeedsUpdate(*old, cur) || svcNeedsCleanup(cur))
	ev := func(e [2]string) gkeEvent { return gkeEvent{"Normal", e[0], e[1], gkeLBController} }
	add := gkeEvent{"Normal", "ADD", cur.key(), gkeLBController}
	resync := old != nil && old.Metadata.ResourceVersion != "" && old.Metadata.ResourceVersion == cur.Metadata.ResourceVersion
	h.resync = resync
	cls := cur.Spec.LoadBalancerClass
	if c.Subsetting && (cls == nil || *cls == gkeClassInternal) {
		w, _ := wants(cur, true)
		ilbFin := hasFinalizer(cur, gkelb.Finalizer(gkelb.ModeILBSubsetting))
		// needsDeletion: carries the finalizer and is being deleted or no
		// longer wants the load balancer.
		del := ilbFin && (cur.Metadata.DeletionTimestamp != "" || !w)
		if old == nil {
			if w || ilbFin {
				h.events, h.ilb = append(h.events, add), true
			}
		} else {
			h.events = append(h.events, finalizerWarnings(old, cur)...)
			ow, _ := wants(*old, true)
			if ow && w && l4LBConfigRemoved(*old, cur) {
				h.events = append(h.events, l4LBConfigWarning)
			}
			e, changed := ilbChange(*old, cur)
			if changed {
				h.events = append(h.events, ev(e))
			}
			h.ilb = changed || del || (w && resync)
		}
	}
	if cls != nil && *cls != gkeClassExternal {
		return h
	}
	if cls != nil && cur.Metadata.Annotations["networking.gke.io/load-balancer-type"] == "Internal" {
		h.events = append(h.events, conflictingConfiguration)
	}
	h.events = append(h.events, finalizerWarnings(old, cur)...)
	if !isRBS(c, cur) && (old == nil || !isRBS(c, *old)) {
		return h
	}
	w, _ := wants(cur, false)
	if old == nil {
		// needsAddition, or needsDeletion: it carries the finalizer or
		// class and is being deleted or no longer wants the load balancer.
		fin := hasFinalizer(cur, gkelb.Finalizer(gkelb.ModeNetLBRBS))
		if w || ((fin || cls != nil) && (cur.Metadata.DeletionTimestamp != "" || !w)) {
			h.events, h.netLB = append(h.events, add), true
		}
		return h
	}
	if l4LBConfigRemoved(*old, cur) {
		h.events = append(h.events, l4LBConfigWarning)
	}
	e, changed := netLBChange(*old, cur)
	if changed {
		h.events = append(h.events, ev(e))
	}
	fin := hasFinalizer(cur, gkelb.Finalizer(gkelb.ModeNetLBRBS))
	del := (fin || cls != nil) && (cur.Metadata.DeletionTimestamp != "" || !w)
	h.netLB = changed || del || (w && resync)
	return h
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

// isRBS is the external controller's isRBSBasedService: a LoadBalancer
// Service with its finalizer, or whose load balancer is backend service
// based on c (by the annotation or the class).
func isRBS(c gkelb.Cluster, k k8sService) bool {
	return k.Spec.Type == "LoadBalancer" && (hasFinalizer(k, gkelb.Finalizer(gkelb.ModeNetLBRBS)) || gkelb.ModeOf(c, lbServiceOf(k)) == gkelb.ModeNetLBRBS)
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
