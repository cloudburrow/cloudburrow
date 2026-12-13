package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// Additional pod ranges and node pools' own pod ranges on the console
// (#2665), where Google's console has them. The cluster's Details,
// Networking: Cluster Pod IPv4 range (default), Cluster Pod IPv4 ranges
// (additional) with its Edit ("In the Networking section, next to Cluster
// Pod IPv4 ranges (additional), click Edit. In the Edit additional Cluster
// Pod IPv4 ranges dialog, click Pod secondary CIDR ranges ... Click Save
// Changes", kubernetes-engine/docs/how-to/multi-pod-cidr, read
// 2026-12-13), and each range's utilization. Create cluster's Networking
// takes the additional ranges too, and each further pool a range of its
// own; Add node pool's Networking a pool's range, an existing secondary
// range of the subnet or one GKE creates; the Node pools tab shows each
// pool's range and its utilization. Google documents no console steps for
// a pool's range or for utilization (re-read 2026-12-13): those labels are
// UNVERIFIED.

const (
	gkeAdditionalRangesLabel = "Cluster Pod IPv4 ranges (additional)"
	gkePoolRangeColumn       = "Pod IPv4 address range"
	gkePoolUtilColumn        = "Pod IPv4 range utilization"
	gkeEditRangesTitle       = "Edit additional Cluster Pod IPv4 ranges"
	gkeExistingPodRange      = "Use an existing secondary range"
	gkeNewPodRange           = "Create a new secondary range"
)

// gkeRangeNames reads a comma- or line-separated list of range names.
func gkeRangeNames(v string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '\n' || r == ' ' || r == '\t' || r == '\r' }) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// gkePercent is a utilization (0 to 1) as the console shows it.
func gkePercent(u float64) string {
	return strconv.FormatFloat(u*100, 'f', -1, 64) + "%"
}

// gkeAdditionalRangesText is the cluster's additional pod ranges, each
// with its utilization; "None" without any.
func gkeAdditionalRangesText(ip *containerpb.IPAllocationPolicy) string {
	names := ip.GetAdditionalPodRangesConfig().GetPodRangeNames()
	if len(names) == 0 {
		return "None"
	}
	util := map[string]float64{}
	for _, ri := range ip.GetAdditionalPodRangesConfig().GetPodRangeInfo() {
		util[ri.GetRangeName()] = ri.GetUtilization()
	}
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, n+" ("+gkePercent(util[n])+" used)")
	}
	return strings.Join(parts, ", ")
}

// gkePodRangeProperties are Details' Networking rows of the pod ranges
// after the default range (Cluster pod IPv4 range): its utilization and
// the additional ranges, with their Edit.
func gkePodRangeProperties(c *containerpb.Cluster) []console.Property {
	ip := c.GetIpAllocationPolicy()
	if !ip.GetUseIpAliases() {
		return nil
	}
	add := console.Property{Label: gkeAdditionalRangesLabel, Value: gkeAdditionalRangesText(ip)}
	if !c.GetAutopilot().GetEnabled() {
		add.Action, add.ActionText = "podranges", gkeEditRangesTitle
	}
	return []console.Property{{Label: "Default Pod IPv4 range utilization", Value: gkePercent(ip.GetDefaultPodIpv4RangeUtilization())}, add}
}

// gkeAdditionalRangesAction is the Edit additional Cluster Pod IPv4 ranges
// dialog.
func gkeAdditionalRangesAction(c *containerpb.Cluster) console.Action {
	if !c.GetIpAllocationPolicy().GetUseIpAliases() {
		return console.Action{ID: "podranges", Label: gkeEditRangesTitle, Unavailable: "Additional Pod IPv4 ranges need a VPC-native cluster."}
	}
	if c.GetAutopilot().GetEnabled() {
		return console.Action{ID: "podranges", Label: gkeEditRangesTitle, Unavailable: "Autopilot manages this cluster's Pod address ranges."}
	}
	return console.Action{ID: "podranges", Label: gkeEditRangesTitle, Title: gkeEditRangesTitle, Submit: "Save Changes", Fields: []console.Field{
		{Name: "ranges", Label: "Pod secondary CIDR ranges", Type: "text",
			Default: strings.Join(c.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames(), ", "),
			Pattern: `^[a-z0-9\-,\s]*$`,
			Help: "Comma-separated names of the node subnet's secondary ranges. A range a node pool uses cannot be removed; " +
				"a new pool takes an additional range when the default range has no room for its nodes."},
	}}
}

// gkeAdditionalRangesUpdate is the UpdateCluster the dialog's ranges
// make: the added and the removed names, nil when nothing changed.
func gkeAdditionalRangesUpdate(c *containerpb.Cluster, v string) *containerpb.ClusterUpdate {
	want := gkeRangeNames(v)
	have := c.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames()
	in := func(xs []string, s string) bool {
		for _, x := range xs {
			if x == s {
				return true
			}
		}
		return false
	}
	u := &containerpb.ClusterUpdate{}
	for _, n := range want {
		if !in(have, n) {
			if u.AdditionalPodRangesConfig == nil {
				u.AdditionalPodRangesConfig = &containerpb.AdditionalPodRangesConfig{}
			}
			u.AdditionalPodRangesConfig.PodRangeNames = append(u.AdditionalPodRangesConfig.PodRangeNames, n)
		}
	}
	for _, n := range have {
		if !in(want, n) {
			if u.RemovedAdditionalPodRangesConfig == nil {
				u.RemovedAdditionalPodRangesConfig = &containerpb.AdditionalPodRangesConfig{}
			}
			u.RemovedAdditionalPodRangesConfig.PodRangeNames = append(u.RemovedAdditionalPodRangesConfig.PodRangeNames, n)
		}
	}
	if u.AdditionalPodRangesConfig == nil && u.RemovedAdditionalPodRangesConfig == nil {
		return nil
	}
	return u
}

// podRangesAct saves the Edit additional Cluster Pod IPv4 ranges dialog:
// the additions and the removals, one UpdateCluster each, as gcloud's
// --additional-pod-ipv4-ranges and --remove-additional-pod-ipv4-ranges.
func (p gkeClustersProvider) podRangesAct(ctx context.Context, name string, c *containerpb.Cluster, v map[string]string) error {
	if a := gkeAdditionalRangesAction(c); a.Unavailable != "" {
		return fmt.Errorf("%s", a.Unavailable)
	}
	u := gkeAdditionalRangesUpdate(c, v["ranges"])
	if u == nil {
		return nil
	}
	if u.AdditionalPodRangesConfig != nil {
		if _, err := p.gkeAPI().UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name,
			Update: &containerpb.ClusterUpdate{AdditionalPodRangesConfig: u.AdditionalPodRangesConfig}}); err != nil {
			return gkeStatusErr(err)
		}
		if u.RemovedAdditionalPodRangesConfig != nil {
			if err := p.waitClusterIdle(ctx, name); err != nil {
				return err
			}
		}
	}
	if u.RemovedAdditionalPodRangesConfig != nil {
		_, err := p.gkeAPI().UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name,
			Update: &containerpb.ClusterUpdate{RemovedAdditionalPodRangesConfig: u.RemovedAdditionalPodRangesConfig}})
		return gkeStatusErr(err)
	}
	return nil
}

// waitClusterIdle waits for the cluster's running operations to end, so
// a second update is not refused as a concurrent one.
func (p gkeClustersProvider) waitClusterIdle(ctx context.Context, name string) error {
	parts := strings.Split(name, "/")
	if len(parts) < 6 {
		return fmt.Errorf("bad cluster name %s", name)
	}
	parent := strings.Join(parts[:4], "/")
	for {
		ops, err := p.gkeAPI().ListOperations(ctx, &containerpb.ListOperationsRequest{Parent: parent})
		if err != nil {
			return gkeStatusErr(err)
		}
		busy := false
		for _, op := range ops.GetOperations() {
			if strings.HasSuffix(op.GetTargetLink(), "/clusters/"+parts[5]) && op.GetStatus() != containerpb.Operation_DONE {
				busy = true
			}
		}
		if !busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-gkeTick():
		}
	}
}

// gkePoolRangeFields are Add node pool's Networking pod range fields.
func gkePoolRangeFields(c *containerpb.Cluster) []console.Field {
	if !c.GetIpAllocationPolicy().GetUseIpAliases() {
		return nil
	}
	return []console.Field{
		{Name: "ownRange", Label: "Specify a Pod address range for this node pool", Type: "checkbox", Section: "Networking",
			Help: "Without one the pool's nodes take their ranges of the cluster's default Pod range, or of an additional range when it has no room."},
		{Name: "rangeMode", Label: "Pod address range", Type: "radio", Options: []string{gkeExistingPodRange, gkeNewPodRange}, Default: gkeExistingPodRange,
			Section: "Networking", ShowWhen: "ownRange"},
		{Name: "podRange", Label: "Pod secondary CIDR range", Type: "text", Section: "Networking", ShowWhen: "ownRange&rangeMode=" + gkeExistingPodRange,
			Pattern: `^[a-z0-9\-]*$`, Help: "The name of a secondary range of the node subnet, at least a /24."},
		{Name: "newRangeName", Label: "Pod secondary CIDR range name", Type: "text", Section: "Networking", ShowWhen: "ownRange&rangeMode=" + gkeNewPodRange,
			Pattern: `^([a-z]([a-z0-9\-]{0,61}[a-z0-9])?)?$`, Help: "Empty for a name GKE chooses."},
		{Name: "podCidr", Label: "Pod IPv4 address range", Type: "text", Section: "Networking", ShowWhen: "ownRange&rangeMode=" + gkeNewPodRange,
			Pattern: `^\s*([0-9.]*\/[0-9]+)?\s*$`, Help: "A range such as 10.8.0.0/16, or a size such as /20 (a /14 when empty). GKE adds it to the node subnet and removes it with the pool."},
	}
}

// gkePoolNetworkConfig is the pool's networkConfig from Add node pool's
// fields (nil for the cluster's ranges).
func gkePoolNetworkConfig(v map[string]string) *containerpb.NodeNetworkConfig {
	if own := v["ownRange"]; own != "true" && own != "on" {
		return nil
	}
	if v["rangeMode"] == gkeNewPodRange {
		return &containerpb.NodeNetworkConfig{CreatePodRange: true, PodRange: strings.TrimSpace(v["newRangeName"]),
			PodIpv4CidrBlock: strings.TrimSpace(v["podCidr"])}
	}
	if r := strings.TrimSpace(v["podRange"]); r != "" {
		return &containerpb.NodeNetworkConfig{PodRange: r}
	}
	return nil
}

// gkePoolRangeText is a pool's pod range on the Node pools tab.
func gkePoolRangeText(np *containerpb.NodePool) (string, string) {
	nc := np.GetNetworkConfig()
	if nc.GetPodIpv4CidrBlock() == "" {
		return "—", "—"
	}
	r := nc.GetPodIpv4CidrBlock()
	if nc.GetPodRange() != "" {
		r = nc.GetPodRange() + " (" + r + ")"
	}
	return r, gkePercent(nc.GetPodIpv4RangeUtilization())
}
