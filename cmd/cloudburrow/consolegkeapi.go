package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// The Kubernetes clusters page over the Kubernetes Engine API (#1913): with
// `gke` among the services, the page lists the project's served clusters
// beside the instance's own, and Create cluster (Autopilot or Standard),
// Edit, Upgrade and Delete call the API, as Google's console does.

// gkeAPI is the served API, nil when this instance does not serve it.
func (p gkeClustersProvider) gkeAPI() *gke.Server {
	if p.svc == nil {
		return nil
	}
	return p.svc.API()
}

// gkeOwnClusterNote is why the instance's own cluster cannot be edited,
// upgraded or deleted here, when the API is served.
const gkeOwnClusterNote = "Not available locally: this is the instance's own kind cluster, made by `cloudburrow up` and removed by `cloudburrow delete`; " +
	"it is not a Kubernetes Engine cluster. Create cluster makes one."

// served lists the project's clusters.
func (p gkeClustersProvider) served(ctx context.Context, project string) []*containerpb.Cluster {
	api := p.gkeAPI()
	if api == nil || project == "" {
		return nil
	}
	l, err := api.ListClusters(ctx, &containerpb.ListClustersRequest{Parent: "projects/" + project + "/locations/-"})
	if err != nil {
		return nil
	}
	return l.GetClusters()
}

// servedCluster finds a served cluster by name; the instance's own cluster
// name is never one.
func (p gkeClustersProvider) servedCluster(ctx context.Context, project, name string) *containerpb.Cluster {
	if name == p.name {
		return nil
	}
	for _, c := range p.served(ctx, project) {
		if c.GetName() == name {
			return c
		}
	}
	return nil
}

func gkeMode(c *containerpb.Cluster) string {
	if c.GetAutopilot().GetEnabled() {
		return "Autopilot"
	}
	return "Standard"
}

func gkeStatusText(c *containerpb.Cluster) string {
	switch c.GetStatus() {
	case containerpb.Cluster_RUNNING:
		return "Running"
	case containerpb.Cluster_PROVISIONING:
		return "Provisioning"
	case containerpb.Cluster_RECONCILING:
		return "Reconciling"
	case containerpb.Cluster_STOPPING:
		return "Stopping"
	case containerpb.Cluster_DEGRADED:
		return "Degraded"
	}
	return "Error"
}

func gkeLabels(m map[string]string) string {
	if len(m) == 0 {
		return "—"
	}
	var parts []string
	for k, v := range m {
		parts = append(parts, k+": "+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

func gkeChannel(c *containerpb.Cluster) string {
	ch := c.GetReleaseChannel().GetChannel()
	if ch == containerpb.ReleaseChannel_UNSPECIFIED {
		return "None"
	}
	s := strings.ToLower(ch.String())
	return strings.ToUpper(s[:1]) + s[1:] + " channel"
}

// servedRow is a served cluster's row of the list.
func (p gkeClustersProvider) servedRow(ctx context.Context, project string, c *containerpb.Cluster) console.Resource {
	cpu, memory := p.servedTotals(ctx, project, c)
	return console.Resource{Name: c.GetName(), Status: gkeStatusText(c), Fields: map[string]string{
		"Location": c.GetLocation(), "Tier": "Standard", "Mode": gkeMode(c),
		"Number of nodes": strconv.Itoa(int(c.GetCurrentNodeCount())), "Total vCPUs": cpu, "Total memory": memory,
		"Notifications": "—", "Labels": gkeLabels(c.GetResourceLabels()),
	}}
}

// kubeconfigOf is where a served cluster's kubeconfig is.
func (p gkeClustersProvider) kubeconfigOf(project string, c *containerpb.Cluster) string {
	kind := gke.KindName(p.name, "projects/"+project+"/locations/"+c.GetLocation()+"/clusters/"+c.GetName())
	return filepath.Join(p.gkeDir, kind, "kubeconfig")
}

// servedDetail is a served cluster's page: the API's record, and its nodes
// read from the cluster itself.
func (p gkeClustersProvider) servedDetail(ctx context.Context, project string, c *containerpb.Cluster) console.Detail {
	basics := console.PropertyGroup{Heading: "Cluster basics", Properties: []console.Property{
		{Label: "Name", Value: c.GetName()},
		{Label: "Mode", Value: gkeMode(c)},
		{Label: "Location type", Value: map[bool]string{true: "Zonal", false: "Regional"}[len(c.GetLocations()) == 1]},
		{Label: "Control plane location", Value: c.GetLocation()},
		{Label: "Default node zones", Value: strings.Join(c.GetLocations(), ", "), Action: "zones", ActionText: "Edit zones"},
		{Label: "Release channel", Value: gkeChannel(c)},
		{Label: "Version", Value: c.GetCurrentMasterVersion()},
		{Label: "Automatic upgrades", Value: gkeUpgradeInfoText(p.upgradeInfo(ctx, project, c))},
		{Label: "Total size", Value: strconv.Itoa(int(c.GetCurrentNodeCount()))},
		{Label: "External endpoint", Value: unsetAs(c.GetEndpoint(), "—")},
		{Label: "Created", Value: unsetAs(shortTime(c.GetCreateTime()), "—")},
		{Label: "Labels", Value: gkeLabels(c.GetResourceLabels())},
		{Label: "Fleet registration", Value: gkeFleetText(c)},
	}}
	if c.GetStatusMessage() != "" {
		basics.Properties = append(basics.Properties, console.Property{Label: "Status message", Value: c.GetStatusMessage()})
	}
	networking := console.PropertyGroup{Heading: "Networking", Properties: []console.Property{
		{Label: "Network", Value: c.GetNetwork()}, {Label: "Subnet", Value: c.GetSubnetwork()},
		{Label: "Cluster pod IPv4 range", Value: c.GetClusterIpv4Cidr()}, {Label: "Service IPv4 range", Value: c.GetServicesIpv4Cidr()},
		{Label: "Default maximum pods per node", Value: gkeMaxPodsText(c.GetDefaultMaxPodsConstraint())},
	}}
	// The additional pod ranges and the ranges' utilization (#2665).
	networking.Properties = append(networking.Properties, gkePodRangeProperties(c)...)
	networking.Properties = append(networking.Properties, []console.Property{
		{Label: "Network policy", Value: gkeEnabledText(enforcesNetworkPolicy(c)), Action: "netpolicy", ActionText: "Edit network policy"},
		{Label: "Private cluster", Value: gkeEnabledText(c.GetPrivateClusterConfig().GetEnablePrivateNodes())},
		{Label: "DNS provider", Value: gkeDNSProviderText(c.GetNetworkConfig().GetDnsConfig()), Action: "dnsprovider", ActionText: "Edit DNS provider"},
	}...)
	if dc := c.GetNetworkConfig().GetDnsConfig(); dc.GetClusterDns() == containerpb.DNSConfig_CLOUD_DNS {
		networking.Properties = append(networking.Properties, console.Property{Label: "Cloud DNS scope", Value: gkeDNSScopeText(dc)})
	}
	// NodeLocal DNSCache (#2866).
	networking.Properties = append(networking.Properties, console.Property{Label: "NodeLocal DNSCache", Value: gkeEnabledText(gkeNodeLocalDNSCache(c))})
	if pc := c.GetPrivateClusterConfig(); pc.GetEnablePrivateNodes() {
		networking.Properties = append(networking.Properties,
			console.Property{Label: "Control plane address range", Value: unsetAs(pc.GetMasterIpv4CidrBlock(), "—")},
			console.Property{Label: "Private endpoint", Value: unsetAs(pc.GetPrivateEndpoint(), "—")},
			console.Property{Label: "Control plane global access", Value: gkeEnabledText(pc.GetMasterGlobalAccessConfig().GetEnabled())})
	}
	networking.Properties = append(networking.Properties, console.Property{Label: "Control plane authorized networks",
		Value: gkeAuthorizedNetworksText(c.GetMasterAuthorizedNetworksConfig()), Action: "authnets", ActionText: "Edit control plane authorized networks"})
	security := console.PropertyGroup{Heading: "Security", Properties: []console.Property{
		{Label: "Legacy authorization", Value: gkeEnabledText(c.GetLegacyAbac().GetEnabled()), Action: "abac", ActionText: "Edit legacy authorization"},
		gkeRotationProperty(p.rotation(project, c)),
	}}
	features := console.PropertyGroup{Heading: "Features", Properties: []console.Property{
		{Label: "Logging", Value: gkeLoggingText(c), Action: "logging", ActionText: "Edit logging"},
		{Label: "Cloud Monitoring", Value: gkeMonitoringText(c), Action: "monitoring", ActionText: "Edit Cloud Monitoring"},
	}}
	details := console.Section{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{basics, networking, security, features}}
	pools := p.poolListing(ctx, project, c)
	// Google's Nodes tab holds the cluster's node pools and its nodes:
	// two sections drawn as one tab, Nodes, with Node pools and Nodes on a
	// strip inside it.
	poolsSection := console.Section{ID: "nodepools", Label: "Node pools", Group: "Nodes", Listing: pools}
	if a := p.addPoolAction(c); a.ID != "" {
		poolsSection.Actions = []console.Action{a}
	}
	var nodes, storage console.Listing
	if gkeServedReadable(c) {
		kc := p.kubeconfigOf(project, c)
		nodes = gkeNodesListing(ctx, kc, gkeClustersProvider{kubeconfig: kc}.facts(ctx), "")
		storage = gkeVolumesListing(ctx, kc)
	} else {
		why := "The cluster is " + strings.ToLower(gkeStatusText(c)) + "."
		nodes = console.Listing{NameColumn: "Name", Noun: "nodes", Unavailable: why}
		storage = console.Listing{NameColumn: "Persistent volume", Noun: "persistent volumes", Unavailable: why}
	}
	if v := p.upgradeTarget(ctx, project, c); v != "" {
		for i, prop := range basics.Properties {
			if prop.Label == "Version" {
				basics.Properties[i].Action, basics.Properties[i].ActionText = "upgrade", "Upgrade available"
			}
		}
		details.Groups[0] = basics
	}
	return console.Detail{
		Summary: stored(
			console.Property{Label: "Status", Value: gkeStatusText(c)},
			console.Property{Label: "Location", Value: c.GetLocation()},
			console.Property{Label: "Version", Value: c.GetCurrentMasterVersion()},
		),
		Sections: []console.Section{details, poolsSection, {ID: "nodes", Label: "Nodes", Group: "Nodes", Listing: nodes},
			{ID: "storage", Label: "Storage", Listing: storage}, gkeObservability(), gkeLogs(),
			p.operationsSection(ctx, project, c)},
	}
}

// gkeServedReadable is whether a served cluster's Kubernetes API can be
// read: it is running, or reconciling an update.
func gkeServedReadable(c *containerpb.Cluster) bool {
	return c.GetStatus() == containerpb.Cluster_RUNNING || c.GetStatus() == containerpb.Cluster_RECONCILING
}

// servedTotals are a served cluster's Total vCPUs and Total memory, read
// from its nodes, as the list shows them; "—" while it cannot be read.
func (p gkeClustersProvider) servedTotals(ctx context.Context, project string, c *containerpb.Cluster) (string, string) {
	if !gkeServedReadable(c) {
		return "—", "—"
	}
	f := gkeClustersProvider{kubeconfig: p.kubeconfigOf(project, c)}.facts(ctx)
	if f.unavailable != "" || len(f.nodes) == 0 {
		return "—", "—"
	}
	return gkeCoresText(f.cpu), gkeMemory(f.memory)
}

// servedVersions are the versions the API serves in the cluster's
// location, GetServerConfig's valid master versions.
func (p gkeClustersProvider) servedVersions(ctx context.Context, project string, c *containerpb.Cluster) []string {
	cfg, err := p.gkeAPI().GetServerConfig(ctx, &containerpb.GetServerConfigRequest{Name: "projects/" + project + "/locations/" + c.GetLocation()})
	if err != nil {
		return nil
	}
	return cfg.GetValidMasterVersions()
}

// gkeNewer are the versions newer than from, newest first.
func gkeNewer(versions []string, from string) []string {
	var out []string
	for _, v := range versions {
		if v != from && gkeVersionLess(from, v) {
			out = append(out, v)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return gkeVersionLess(out[j], out[i]) })
	return out
}

// upgradeTarget is the newest served version newer than the cluster's
// control plane, or "".
func (p gkeClustersProvider) upgradeTarget(ctx context.Context, project string, c *containerpb.Cluster) string {
	if t := gkeNewer(p.servedVersions(ctx, project, c), c.GetCurrentMasterVersion()); len(t) > 0 {
		return t[0]
	}
	return ""
}

// gkePoolTargets are the versions a node pool can be upgraded to: newer
// than its own, and no newer than the control plane's, as Google's "node
// pools cannot run a newer version than the control plane".
func gkePoolTargets(versions []string, c *containerpb.Cluster, np *containerpb.NodePool) []string {
	var out []string
	for _, v := range gkeNewer(versions, np.GetVersion()) {
		if !gkeVersionLess(c.GetCurrentMasterVersion(), v) {
			out = append(out, v)
		}
	}
	return out
}

// gkeVersionLess compares X.Y.Z-gke.N versions numerically.
func gkeVersionLess(a, b string) bool {
	num := func(s string) []int {
		var out []int
		for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
			n, _ := strconv.Atoi(f)
			out = append(out, n)
		}
		return out
	}
	x, y := num(a), num(b)
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return len(x) < len(y)
}

var gkeChannels = map[string]containerpb.ReleaseChannel_Channel{
	"Rapid channel": containerpb.ReleaseChannel_RAPID, "Regular channel": containerpb.ReleaseChannel_REGULAR,
	"Stable channel": containerpb.ReleaseChannel_STABLE, "Extended channel": containerpb.ReleaseChannel_EXTENDED,
}

func (p gkeClustersProvider) servedActions(ctx context.Context, project string, c *containerpb.Cluster) []console.Action {
	upgrade := console.Action{ID: "upgrade", Label: "Upgrade", Unavailable: "No newer Kubernetes Engine version is available locally: " +
		"the versions served are the kind node images this instance has (" + c.GetCurrentMasterVersion() + ")."}
	if targets := gkeNewer(p.servedVersions(ctx, project, c), c.GetCurrentMasterVersion()); len(targets) > 0 {
		// Google's Upgrade control plane: the target version, and the
		// note that the node pools follow separately.
		upgrade = console.Action{ID: "upgrade", Label: "Upgrade", Title: "Upgrade control plane", Submit: "Save changes", Fields: []console.Field{
			{Name: "version", Label: "Target version", Type: "select", Options: targets, Default: targets[0],
				Help: "Current version: " + c.GetCurrentMasterVersion() + ". The control plane is upgraded first; each node pool is upgraded on its own, from the Nodes tab."},
			{Name: "soak", Label: "Control plane soak duration (hours, optional)", Type: "text", Pattern: `^([0-9]+)?$`,
				Help: "A minor upgrade with a soak of 6 to 168 hours is rollback-safe: the control plane keeps the previous minor version's behaviour until you complete the upgrade or the soak ends."}}}
	}
	labels := ""
	for k, v := range c.GetResourceLabels() {
		labels += k + "=" + v + "\n"
	}
	actions := []console.Action{
		{ID: "connect", Label: "Connect", Submit: "OK", Fields: []console.Field{
			{Name: "command", Label: "Command-line access", Type: "textarea", Immutable: true,
				Default: "gcloud container clusters get-credentials " + c.GetName() + " --location " + c.GetLocation() + " --project " + project,
				Help: "With this instance's gcloud configuration (`cloudburrow gcloud-setup`). kubectl authenticates with the cluster's client certificate " +
					"(created with Issue a client certificate, and gcloud's container/use_client_certificate)."},
		}},
		{ID: "edit", Label: "Edit", Submit: "Save", Fields: []console.Field{
			{Name: "channel", Label: "Release channel", Type: "select", Options: []string{"Rapid channel", "Regular channel", "Stable channel", "Extended channel"}, Default: gkeChannel(c)},
			{Name: "labels", Label: "Labels", Type: "textarea", Default: strings.TrimSpace(labels), Help: "One key=value per line."},
		}},
		upgrade,
		gkeMaintenanceAction(c),
		gkeNetworkPolicyAction(c),
		gkeDNSProviderAction(c),
		gkeAdditionalRangesAction(c),
		gkeAuthorizedNetworksAction(c),
		gkeLegacyAbacAction(c),
		gkeZonesAction(c),
	}
	info := p.upgradeInfo(ctx, project, c)
	actions = append(actions, gkeCompleteUpgradeAction(info), gkeRollbackUpgradeAction(info))
	_, rotating := p.rotation(project, c)
	actions = append(actions, gkeRotationActions(rotating)...)
	actions = append(actions, gkeTelemetryActions(c)...)
	return append(actions,
		console.Action{ID: "delete", Label: "Delete", Destructive: true, Confirm: c.GetName(), Leaves: true},
		p.addPoolAction(c),
	)
}

// upgradeInfo is FetchClusterUpgradeInfo's, nil when it fails.
func (p gkeClustersProvider) upgradeInfo(ctx context.Context, project string, c *containerpb.Cluster) *containerpb.ClusterUpgradeInfo {
	info, err := p.gkeAPI().FetchClusterUpgradeInfo(ctx, &containerpb.FetchClusterUpgradeInfoRequest{
		Name: "projects/" + project + "/locations/" + c.GetLocation() + "/clusters/" + c.GetName()})
	if err != nil {
		return nil
	}
	return info
}

// rotation is when the cluster's credential rotation started, if one is
// in progress.
func (p gkeClustersProvider) rotation(project string, c *containerpb.Cluster) (time.Time, bool) {
	return p.gkeAPI().Rotation("projects/" + project + "/locations/" + c.GetLocation() + "/clusters/" + c.GetName())
}

func gkeStatusErr(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(status.Convert(err).Message())
}

func (p gkeClustersProvider) servedAct(ctx context.Context, project string, c *containerpb.Cluster, action string, v map[string]string) error {
	api := p.gkeAPI()
	name := "projects/" + project + "/locations/" + c.GetLocation() + "/clusters/" + c.GetName()
	switch action {
	case "connect":
		return nil
	case "addpool":
		return p.addPool(ctx, name, c, v)
	case "delete":
		_, err := api.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: name})
		return gkeStatusErr(err)
	case "upgrade":
		u := &containerpb.ClusterUpdate{DesiredMasterVersion: v["version"]}
		if h := strings.TrimSpace(v["soak"]); h != "" {
			n, err := strconv.Atoi(h)
			if err != nil {
				return fmt.Errorf("the soak duration must be a number of hours")
			}
			u.DesiredRollbackSafeUpgrade = &containerpb.RollbackSafeUpgrade{ControlPlaneSoakDuration: durationpb.New(time.Duration(n) * time.Hour)}
		}
		_, err := api.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: u})
		return gkeStatusErr(err)
	case "zones", "rotate-start", "rotate-complete", "complete-upgrade", "rollback-upgrade", "logging", "monitoring":
		return p.moreSettingsAct(ctx, name, action, v)
	case "netpolicy", "abac":
		return p.settingsAct(ctx, name, c, action, v)
	case "dnsprovider":
		return p.dnsProviderAct(ctx, name, c, v)
	case "podranges":
		return p.podRangesAct(ctx, name, c, v)
	case "authnets":
		u := &containerpb.ClusterUpdate{DesiredMasterAuthorizedNetworksConfig: gkeAuthorizedNetworks(v["enabled"] == "true" || v["enabled"] == "on", v["cidrs"])}
		if c.GetPrivateClusterConfig().GetEnablePrivateNodes() {
			on := v["global"] == "true" || v["global"] == "on"
			u.DesiredMasterAuthorizedNetworksConfig.PrivateEndpointEnforcementEnabled = proto.Bool(v["enforce"] == "true" || v["enforce"] == "on")
			if on != c.GetPrivateClusterConfig().GetMasterGlobalAccessConfig().GetEnabled() {
				u.DesiredPrivateClusterConfig = &containerpb.PrivateClusterConfig{MasterGlobalAccessConfig: &containerpb.PrivateClusterMasterGlobalAccessConfig{Enabled: on}}
			}
		}
		_, err := api.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: u})
		return gkeStatusErr(err)
	case "maintenance":
		mp, err := gkeParseMaintenance(v["window"], v["exclusions"])
		if err != nil {
			return err
		}
		mp.ResourceVersion = c.GetMaintenancePolicy().GetResourceVersion()
		_, err = api.SetMaintenancePolicy(ctx, &containerpb.SetMaintenancePolicyRequest{Name: name, MaintenancePolicy: mp})
		return gkeStatusErr(err)
	case "edit":
		labels := map[string]string{}
		for _, line := range strings.Split(v["labels"], "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			k, val, ok := strings.Cut(line, "=")
			if !ok {
				return fmt.Errorf("label %q is not key=value", line)
			}
			labels[strings.TrimSpace(k)] = strings.TrimSpace(val)
		}
		if ch, ok := gkeChannels[v["channel"]]; ok && ch != c.GetReleaseChannel().GetChannel() {
			if _, err := api.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name,
				Update: &containerpb.ClusterUpdate{DesiredReleaseChannel: &containerpb.ReleaseChannel{Channel: ch}}}); err != nil {
				return gkeStatusErr(err)
			}
		}
		if gkeLabels(labels) != gkeLabels(c.GetResourceLabels()) {
			// The update's operation is done by the time it is read
			// again; the fingerprint is the current one's.
			for i := 0; i < 50; i++ {
				cur, err := api.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
				if err != nil {
					return gkeStatusErr(err)
				}
				_, err = api.SetLabels(ctx, &containerpb.SetLabelsRequest{Name: name, ResourceLabels: labels, LabelFingerprint: cur.GetLabelFingerprint()})
				if err == nil || !strings.Contains(err.Error(), "incompatible operation") {
					return gkeStatusErr(err)
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-gkeTick():
				}
			}
			return errors.New("the cluster is still busy; try again")
		}
		return nil
	}
	return fmt.Errorf("unknown action %s", action)
}

// servedCreate is Create cluster over the API.
func (p gkeClustersProvider) servedCreate(ctx context.Context, project string, v map[string]string) (string, error) {
	location := strings.TrimSpace(v["region"])
	if v["locationType"] == "Zonal" {
		location = strings.TrimSpace(v["zone"])
	}
	c := &containerpb.Cluster{Name: strings.TrimSpace(v["name"]), InitialClusterVersion: strings.TrimSpace(v["version"]),
		Network: v["network"], Subnetwork: v["subnet"],
		ReleaseChannel: &containerpb.ReleaseChannel{Channel: gkeChannels[v["channel"]]},
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{
			IssueClientCertificate: v["clientCert"] == "true" || v["clientCert"] == "on"}}}
	// The Pod and Service address ranges (#2546).
	if ip := gkeRangesPolicy(v); ip != nil {
		c.IpAllocationPolicy = ip
	}
	// The additional pod ranges (#2665).
	if names := gkeRangeNames(v["additionalRanges"]); len(names) > 0 {
		if c.IpAllocationPolicy == nil {
			c.IpAllocationPolicy = &containerpb.IPAllocationPolicy{UseIpAliases: true}
		}
		c.IpAllocationPolicy.AdditionalPodRangesConfig = &containerpb.AdditionalPodRangesConfig{PodRangeNames: names}
	}
	if v["access"] == "Private cluster" {
		c.PrivateClusterConfig = &containerpb.PrivateClusterConfig{EnablePrivateNodes: true,
			EnablePrivateEndpoint: v["externalCP"] != "true" && v["externalCP"] != "on",
			MasterIpv4CidrBlock:   strings.TrimSpace(v["masterRange"])}
		if v["globalAccess"] == "true" || v["globalAccess"] == "on" {
			c.PrivateClusterConfig.MasterGlobalAccessConfig = &containerpb.PrivateClusterMasterGlobalAccessConfig{Enabled: true}
		}
	}
	if v["authNets"] == "true" || v["authNets"] == "on" {
		c.MasterAuthorizedNetworksConfig = gkeAuthorizedNetworks(true, v["authCidrs"])
	}
	if v["fleet"] == "true" || v["fleet"] == "on" {
		// Fleet registration (#2357), as gcloud's --enable-fleet sends it.
		c.Fleet = &containerpb.Fleet{Project: project}
	}
	if v["mode"] == "Standard" {
		n, err := strconv.Atoi(strings.TrimSpace(v["nodes"]))
		if err != nil {
			return "", fmt.Errorf("number of nodes %q is not a number", v["nodes"])
		}
		c.NodePools = []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: int32(n),
			Config: &containerpb.NodeConfig{MachineType: strings.TrimSpace(v["machine"])}}}
		// default-pool's maximum pods per node is the cluster's default
		// (#2575), which the other pools take unless they give theirs.
		if q, err := gkeMaxPods(v["maxPods"]); err != nil {
			return "", err
		} else if q != nil {
			c.DefaultMaxPodsConstraint = q
		}
		more, err := console.ParseGroup(v["pools"])
		if err != nil {
			return "", fmt.Errorf("node pools: %w", err)
		}
		for _, row := range more {
			pool := strings.TrimSpace(row["name"])
			if pool == "" {
				return "", fmt.Errorf("a node pool has no name")
			}
			n, err := strconv.Atoi(strings.TrimSpace(row["nodes"]))
			if err != nil {
				return "", fmt.Errorf("node pool %s: number of nodes %q is not a number", pool, row["nodes"])
			}
			q, err := gkeMaxPods(row["maxPods"])
			if err != nil {
				return "", fmt.Errorf("node pool %s: %w", pool, err)
			}
			np := &containerpb.NodePool{Name: pool, InitialNodeCount: int32(n), MaxPodsConstraint: q,
				Config: &containerpb.NodeConfig{MachineType: strings.TrimSpace(row["machine"]), ImageType: row["image"]}}
			if r := strings.TrimSpace(row["podRange"]); r != "" {
				np.NetworkConfig = &containerpb.NodeNetworkConfig{PodRange: r}
			}
			c.NodePools = append(c.NodePools, np)
		}
		if v["dns"] == "Cloud DNS" {
			dc := &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS, ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}
			domain := strings.TrimSpace(v["dnsDomain"])
			switch v["dnsScope"] {
			case "VPC scope":
				dc.ClusterDnsScope, dc.ClusterDnsDomain = containerpb.DNSConfig_VPC_SCOPE, domain
			case "Additive VPC scope":
				if domain == "" {
					return "", fmt.Errorf("additive VPC scope needs a custom domain")
				}
				dc.AdditiveVpcScopeDnsDomain = domain
			}
			c.NetworkConfig = &containerpb.NetworkConfig{DnsConfig: dc}
		}
		// Enable NodeLocal DNSCache (#2866): the box as it is, so a
		// cleared box disables the add-on that 1.34.1-gke.3720000 and
		// later turn on by default (#2880).
		on := v["nodeLocal"] == "true" || v["nodeLocal"] == "on"
		c.AddonsConfig = &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: on}}
	} else {
		c.Autopilot = &containerpb.Autopilot{Enabled: true}
	}
	if _, err := p.gkeAPI().CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: "projects/" + project + "/locations/" + location, Cluster: c}); err != nil {
		return "", gkeStatusErr(err)
	}
	return c.GetName(), nil
}

// gkeTitle is an enum name as a status word: RUNNING_WITH_ERROR is
// "Running with error".
func gkeTitle(s string) string {
	s = strings.ReplaceAll(strings.ToLower(s), "_", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func gkeTick() <-chan time.Time { return time.After(200 * time.Millisecond) }

// GKEClusters lists the project's served clusters for Model Garden's GKE
// deployment environment (#2148): each with its kubeconfig and, when it is
// running, its nodes' architecture, which picks the runtime's image.
func (p gkeClustersProvider) GKEClusters(ctx context.Context, project string) []console.GKETarget {
	var out []console.GKETarget
	for _, c := range p.served(ctx, project) {
		t := console.GKETarget{Name: c.GetName(), Location: c.GetLocation(), Status: c.GetStatus().String(),
			Kubeconfig: p.kubeconfigOf(project, c)}
		if c.GetStatus() == containerpb.Cluster_RUNNING {
			if arch, err := k8s.New(t.Kubeconfig, "", "").Do(ctx, "", "get", "nodes", "-o",
				"jsonpath={.items[0].status.nodeInfo.architecture}"); err == nil {
				t.Arch = strings.TrimSpace(arch)
			}
		}
		out = append(out, t)
	}
	return out
}

// ApplyGKE applies a model's GKE manifests to a served cluster (#2148).
func (p gkeClustersProvider) ApplyGKE(ctx context.Context, t console.GKETarget, plan modelgarden.GKEPlan, token string) error {
	return modelgarden.ApplyGKE(ctx, t.Kubeconfig, plan, token)
}

// gkeFleetText is a cluster's fleet registration (#2357): its fleet host
// project and membership, or that it has none.
func gkeFleetText(c *containerpb.Cluster) string {
	f := c.GetFleet()
	if f.GetProject() == "" {
		return "Not registered"
	}
	m := strings.TrimPrefix(f.GetMembership(), "//gkehub.googleapis.com/")
	return "Registered to the fleet of " + f.GetProject() + " as " + m
}

// gkeDNSProviderText is the cluster's DNS provider as the details page
// shows it (#2350, round 6).
func gkeDNSProviderText(dc *containerpb.DNSConfig) string {
	if dc.GetClusterDns() == containerpb.DNSConfig_CLOUD_DNS {
		return "Cloud DNS"
	}
	return "Kube-dns"
}

// gkeDNSScopeText is a Cloud DNS cluster's scope and its domain.
func gkeDNSScopeText(dc *containerpb.DNSConfig) string {
	switch {
	case dc.GetClusterDnsScope() == containerpb.DNSConfig_VPC_SCOPE:
		return "VPC scope (" + dc.GetClusterDnsDomain() + ")"
	case dc.GetAdditiveVpcScopeDnsDomain() != "":
		return "Additive VPC scope (" + dc.GetAdditiveVpcScopeDnsDomain() + ")"
	}
	return "Cluster scope"
}

// gkeRangesPolicy is Create cluster's Pod and Service address ranges as
// an ipAllocationPolicy (#2546), nil when none is given: ranges or sizes
// with Automatically create secondary ranges, else the subnet's ranges
// by name.
func gkeRangesPolicy(v map[string]string) *containerpb.IPAllocationPolicy {
	ip := &containerpb.IPAllocationPolicy{UseIpAliases: true}
	if auto := v["autoRanges"]; auto == "true" || auto == "on" || auto == "" {
		ip.ClusterIpv4CidrBlock, ip.ServicesIpv4CidrBlock = strings.TrimSpace(v["podCidr"]), strings.TrimSpace(v["svcCidr"])
	} else {
		ip.ClusterSecondaryRangeName, ip.ServicesSecondaryRangeName = strings.TrimSpace(v["podRangeName"]), strings.TrimSpace(v["svcRangeName"])
	}
	if ip.ClusterIpv4CidrBlock == "" && ip.ServicesIpv4CidrBlock == "" && ip.ClusterSecondaryRangeName == "" && ip.ServicesSecondaryRangeName == "" {
		return nil
	}
	return ip
}
