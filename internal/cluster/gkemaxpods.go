package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Maximum pods per node (#2575). GKE gives each node of a VPC-native
// cluster a range of the cluster's pod range sized by its node pool's
// maximum pods per node, "at least twice as many addresses as the maximum
// number of Pods per node" (a /24 for 65 to 128 pods, down to a /28 for 8),
// and the node runs at most that many pods
// (kubernetes-engine/docs/how-to/flexible-pod-cidr, read 2026-12-07). kind's
// controller manager gives every node a range of one size, so a cluster
// made since #2575 has its node IPAM off (kindconfig.go's NodePodRanges)
// and CloudBurrow gives each node, as it registers, the first free range
// of its pool's size (gkenodeipv6.go's assignNodePodRanges), and its
// kubelet the pool's maxPods. With no free range left, the node is not
// made, as on GKE: "Instance [node name] creation failed: IP space of
// [cluster subnet] is exhausted" (kubernetes-engine/docs/concepts/
// alias-ips, read 2026-12-07).
//
// GKE's control plane takes no pod range. A Standard cluster's kind
// control plane node is no GKE node, so it takes its range outside the
// cluster's (SetControlPlanePodRange: the Kubernetes Engine API picks one
// of the instance's own reserved 10.96.0.0/12 that no range of the
// project's networks overlaps), and the pods kind runs on it (CoreDNS as
// kube-dns, and kind's local-path provisioner) go to the cluster's nodes,
// where GKE runs kube-dns (systemPodsOffControlPlane): no pod of the
// cluster has an address outside its range, and every range of it is
// its nodes'.

// SetControlPlanePodRange is the pod range the next Create of kind gives a
// Standard cluster's control plane node: one outside the cluster's (#2575).
func (g *GKE) SetControlPlanePodRange(kind, cidr string) {
	g.podMu.Lock()
	defer g.podMu.Unlock()
	if g.controlPlanePods == nil {
		g.controlPlanePods = map[string]string{}
	}
	g.controlPlanePods[kind] = cidr
}

// ConfigurePodsPerNode records pool's maximum pods per node and its
// nodes' pod range size (/bits) for the nodes it gets from now on
// (#2575): GKE's maxPodsConstraint, which a node pool keeps for its life.
func (g *GKE) ConfigurePodsPerNode(_ context.Context, kind, pool string, maxPods, bits int) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	if maxPods < 1 || bits < 1 || bits > 32 {
		return fmt.Errorf("pool %s: %d pods per node in a /%d", pool, maxPods, bits)
	}
	zoneMu.Lock()
	defer zoneMu.Unlock()
	pz := g.readZones(kind, pool)
	pz.MaxPods, pz.PodBits = maxPods, bits
	return g.writeZones(kind, pool, pz)
}

// poolPodsPerNode is pool's maximum pods per node (0 for the kubelet's
// default) and its nodes' pod range size, /24 by default (GKE's for 110
// pods).
func (g *GKE) poolPodsPerNode(kind, pool string) (maxPods, bits int) {
	zoneMu.Lock()
	defer zoneMu.Unlock()
	pz := g.readZones(kind, pool)
	if pz.PodBits == 0 {
		return pz.MaxPods, 24
	}
	return pz.MaxPods, pz.PodBits
}

// AssignsPodRanges is whether kind's nodes take their pod ranges from
// CloudBurrow, sized by their pools' maximum pods per node: a cluster made
// before #2575 gives every node a /24 (kind's node IPAM).
func (g *GKE) AssignsPodRanges(kind string) bool {
	_, _, ok := g.assignsPodRanges(kind)
	return ok
}

// systemPodsOff are the Deployments kind runs on its control plane node,
// which a Standard cluster's nodes run instead: CoreDNS (GKE's kube-dns
// runs on the nodes) and kind's local-path provisioner.
var systemPodsOff = [][2]string{{"kube-system", "coredns"}, {"local-path-storage", "local-path-provisioner"}}

// systemPodsOffSelectors are the label selectors of systemPodsOff's pods.
var systemPodsOffSelectors = map[string]string{"coredns": "k8s-app=kube-dns", "local-path-provisioner": "app=local-path-provisioner"}

// settlePoll is how often SettleSystemPods looks at the control plane's
// pods.
var settlePoll = 2 * time.Second

// SettleSystemPods waits, once a Standard cluster's nodes have joined,
// until the pods systemPodsOffControlPlane moved (kube-dns's, and kind's
// local-path provisioner's) have left its control plane node, Terminating
// ones included: on GKE a RUNNING cluster's kube-dns pods run on its
// nodes, with addresses of its pod range, and the control plane's range
// is none of the cluster's (#2575). A cluster whose control plane took a
// range of the cluster's (no SetControlPlanePodRange) keeps them there.
// When they cannot move within timeout (no node takes them, as when every
// node is tainted), it stops waiting: they stay Pending, as on GKE.
func (g *GKE) SettleSystemPods(ctx context.Context, kind string, timeout time.Duration) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	g.podMu.Lock()
	cp4 := g.controlPlanePods[kind]
	g.podMu.Unlock()
	if cp4 == "" || !g.AssignsPodRanges(kind) {
		return nil
	}
	r, cp := g.runner(), kind+"-control-plane"
	deadline := time.Now().Add(timeout)
	for {
		left := ""
		for _, d := range systemPodsOff {
			out, err := r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "-n", d[0], "get", "pods", "-l", systemPodsOffSelectors[d[1]],
				"--field-selector", "spec.nodeName="+cp, "-o", "name")
			if err != nil {
				return fmt.Errorf("list %s/%s's pods on the control plane: %w", d[0], d[1], err)
			}
			left += strings.TrimSpace(out)
		}
		if left == "" || !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(settlePoll):
		}
	}
}

// systemPodsOffControlPlane moves kind's own pods off a Standard cluster's
// control plane node: their Deployments no longer tolerate its taint, so
// their pods are made again on the cluster's nodes (the old ones serve
// until the new ones are Ready). CoreDNS keeps its CriticalAddonsOnly
// toleration.
func (g *GKE) systemPodsOffControlPlane(ctx context.Context, kind string) error {
	r := g.runner()
	for _, d := range systemPodsOff {
		tol := `[]`
		if d[1] == "coredns" {
			tol = `[{"key":"CriticalAddonsOnly","operator":"Exists"}]`
		}
		patch := `{"spec":{"template":{"spec":{"tolerations":` + tol + `}}}}`
		if _, err := r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "-n", d[0], "patch", "deployment", d[1], "--type", "merge", "-p", patch); err != nil {
			if strings.Contains(err.Error(), "NotFound") || strings.Contains(err.Error(), "not found") {
				continue
			}
			return fmt.Errorf("move %s/%s to the cluster's nodes: %w", d[0], d[1], err)
		}
	}
	return nil
}

// keepSystemPodsOff moves kind's own pods off a Standard cluster's control
// plane again (systemPodsOffControlPlane) after kubeadm has applied its
// add-ons, when the cluster's nodes take their ranges from CloudBurrow and
// its control plane is tainted (a Standard cluster's).
func (g *GKE) keepSystemPodsOff(ctx context.Context, kind string) error {
	if !g.AssignsPodRanges(kind) {
		return nil
	}
	out, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "node", kind+"-control-plane", "-o", "jsonpath={.spec.taints[*].key}")
	if err != nil {
		return fmt.Errorf("read the control plane's taints: %w", err)
	}
	if !strings.Contains(out, "node-role.kubernetes.io/control-plane") {
		return nil
	}
	return g.systemPodsOffControlPlane(ctx, kind)
}
