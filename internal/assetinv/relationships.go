package assetinv

import (
	"regexp"
	"sort"
	"strings"
)

// RelationshipType is one of Google's relationship types: the asset type
// it starts from, the one it points at, and whether the resource search
// returns and matches it.
type RelationshipType struct {
	Name, Source, Target string
	// Search is whether searchAllResources' relationships field carries
	// it: the relationship types page notes every other one "Not
	// available in the analysis and search APIs".
	Search bool
}

// Relationships are Google's relationship types, as
// https://docs.cloud.google.com/asset-inventory/docs/relationship-types
// lists them (read 2026-12-02): each is listed, exported, kept in the
// history and fed to Pub/Sub; ten have no "Not available in the analysis
// and search APIs" note, and those the resource search returns (#2361).
var Relationships = func() map[string]RelationshipType {
	const (
		ce  = "compute.googleapis.com/"
		gke = "container.googleapis.com/"
		bt  = "bigtableadmin.googleapis.com/"
		ae  = "appengine.googleapis.com/"
		hub = "gkehub.googleapis.com/Membership"
		ac  = "anthos.googleapis.com/ConnectedCluster"
		k8s = "k8s.io/"
		rb  = "rbac.authorization.k8s.io/"
		ing = "extensions.k8s.io/Ingress"
	)
	rows := []RelationshipType{
		{"ANTHOS_CONNECTED_CLUSTER_TO_GKEHUB_MEMBERSHIPS", ac, hub, false},
		{"APP_ENGINE_APPLICATION_TO_SERVICE", ae + "Application", ae + "Service", false},
		{"APP_ENGINE_APPLICATION_TO_VERSION", ae + "Application", ae + "Version", false},
		{"APP_ENGINE_SERVICE_TO_VERSION", ae + "Service", ae + "Version", false},
		{"SERVICE_TO_APPLICATION", ae + "Service", ae + "Application", true},
		{"VERSION_TO_APPLICATION", ae + "Version", ae + "Application", true},
		{"VERSION_TO_SERVICE", ae + "Version", ae + "Service", true},
		{"BIGTABLE_APP_PROFILE_TO_INSTANCE", bt + "AppProfile", bt + "Instance", false},
		{"BIGTABLE_CLUSTER_TO_INSTANCE", bt + "Cluster", bt + "Instance", false},
		{"BIGTABLE_INSTANCE_TO_APP_PROFILE", bt + "Instance", bt + "AppProfile", false},
		{"BIGTABLE_INSTANCE_TO_CLUSTER", bt + "Instance", bt + "Cluster", false},
		{"BIGTABLE_INSTANCE_TO_TABLE", bt + "Instance", bt + "Table", false},
		{"BIGTABLE_TABLE_TO_INSTANCE", bt + "Table", bt + "Instance", false},
		{"COMPUTE_BACKEND_BUCKET_TO_STORAGE_BUCKET", ce + "BackendBucket", "storage.googleapis.com/Bucket", false},
		{"COMPUTE_BACKEND_BUCKET_TO_URLMAP", ce + "BackendBucket", ce + "UrlMap", false},
		{"COMPUTE_BACKEND_SERVICE_TO_FORWARDING_RULE", ce + "BackendService", ce + "ForwardingRule", false},
		{"COMPUTE_BACKEND_SERVICE_TO_INSTANCE_GROUP", ce + "BackendService", ce + "InstanceGroup", false},
		{"COMPUTE_BACKEND_SERVICE_TO_NETWORK_ENDPOINT_GROUP", ce + "BackendService", ce + "NetworkEndpointGroup", false},
		{"COMPUTE_BACKEND_SERVICE_TO_TARGET_SSL_PROXY", ce + "BackendService", ce + "TargetSslProxy", false},
		{"COMPUTE_BACKEND_SERVICE_TO_TARGET_TCP_PROXY", ce + "BackendService", ce + "TargetTcpProxy", false},
		{"COMPUTE_BACKEND_SERVICE_TO_URLMAP", ce + "BackendService", ce + "UrlMap", false},
		{"COMPUTE_DISK_BOOTED_FROM_IMAGE", ce + "Disk", ce + "Image", false},
		{"COMPUTE_DISK_BOOTED_FROM_SNAPSHOT", ce + "Disk", ce + "Snapshot", false},
		{"COMPUTE_DISK_USED_BY_INSTANCE", ce + "Disk", ce + "Instance", false},
		{"COMPUTE_FORWARDING_RULE_TO_BACKEND_SERVICE", ce + "ForwardingRule", ce + "BackendService", false},
		{"COMPUTE_FORWARDING_RULE_TO_TARGET_HTTP_PROXY", ce + "ForwardingRule", ce + "TargetHttpProxy", false},
		{"COMPUTE_FORWARDING_RULE_TO_TARGET_HTTPS_PROXY", ce + "ForwardingRule", ce + "TargetHttpsProxy", false},
		{"COMPUTE_FORWARDING_RULE_TO_TARGET_INSTANCE", ce + "ForwardingRule", ce + "TargetInstance", false},
		{"COMPUTE_FORWARDING_RULE_TO_TARGET_POOL", ce + "ForwardingRule", ce + "TargetPool", false},
		{"COMPUTE_FORWARDING_RULE_TO_TARGET_SSL_PROXY", ce + "ForwardingRule", ce + "TargetSslProxy", false},
		{"COMPUTE_FORWARDING_RULE_TO_TARGET_TCP_PROXY", ce + "ForwardingRule", ce + "TargetTcpProxy", false},
		{"COMPUTE_FORWARDING_RULE_TO_TARGET_VPN_GATEWAY", ce + "ForwardingRule", ce + "TargetVpnGateway", false},
		{"COMPUTE_IMAGE_BOOT_DISK", ce + "Image", ce + "Disk", false},
		{"COMPUTE_INSTANCE_IS_IN_TARGET_POOL", ce + "Instance", ce + "TargetPool", true},
		{"COMPUTE_INSTANCE_TO_K8S_NODE", ce + "Instance", k8s + "Node", false},
		{"COMPUTE_INSTANCE_TO_TARGET_INSTANCE", ce + "Instance", ce + "TargetInstance", false},
		{"COMPUTE_INSTANCE_USE_DISK", ce + "Instance", ce + "Disk", false},
		{"INSTANCE_TO_INSTANCEGROUP", ce + "Instance", ce + "InstanceGroup", true},
		{"INSTANCE_TO_INSTANCEGROUPMANAGER", ce + "Instance", ce + "InstanceGroupManager", true},
		{"COMPUTE_INSTANCE_GROUP_TO_BACKEND_SERVICE", ce + "InstanceGroup", ce + "BackendService", false},
		{"COMPUTE_INSTANCE_GROUP_TO_INSTANCE", ce + "InstanceGroup", ce + "Instance", false},
		{"INSTANCEGROUP_TO_INSTANCEGROUPMANAGER", ce + "InstanceGroup", ce + "InstanceGroupManager", true},
		{"COMPUTE_INSTANCE_GROUP_MANAGER_TO_INSTANCE", ce + "InstanceGroupManager", ce + "Instance", false},
		{"COMPUTE_INSTANCE_GROUP_MANAGER_TO_INSTANCE_GROUP", ce + "InstanceGroupManager", ce + "InstanceGroup", false},
		{"COMPUTE_NETWORK_ENDPOINT_GROUP_TO_BACKEND_SERVICE", ce + "NetworkEndpointGroup", ce + "BackendService", false},
		{"COMPUTE_SNAPSHOT_BOOT_DISK", ce + "Snapshot", ce + "Disk", false},
		{"COMPUTE_SSL_CERTIFICATE_TO_TARGET_HTTPS_PROXY", ce + "SslCertificate", ce + "TargetHttpsProxy", false},
		{"COMPUTE_SSL_CERTIFICATE_TO_TARGET_SSL_PROXY", ce + "SslCertificate", ce + "TargetSslProxy", false},
		{"COMPUTE_TARGET_HTTP_PROXY_TO_FORWARDING_RULE", ce + "TargetHttpProxy", ce + "ForwardingRule", false},
		{"COMPUTE_TARGET_HTTP_PROXY_TO_URLMAP", ce + "TargetHttpProxy", ce + "UrlMap", false},
		{"COMPUTE_TARGET_HTTPS_PROXY_TO_FORWARDING_RULE", ce + "TargetHttpsProxy", ce + "ForwardingRule", false},
		{"COMPUTE_TARGET_HTTPS_PROXY_TO_SSL_CERTIFICATE", ce + "TargetHttpsProxy", ce + "SslCertificate", false},
		{"COMPUTE_TARGET_HTTPS_PROXY_TO_URLMAP", ce + "TargetHttpsProxy", ce + "UrlMap", false},
		{"COMPUTE_TARGET_INSTANCE_TO_FORWARDING_RULE", ce + "TargetInstance", ce + "ForwardingRule", false},
		{"COMPUTE_TARGET_INSTANCE_TO_INSTANCE", ce + "TargetInstance", ce + "Instance", false},
		{"COMPUTE_TARGET_POOL_BACKUP_BY_TARGET_POOL", ce + "TargetPool", ce + "TargetPool", false},
		{"COMPUTE_TARGET_POOL_BACKUP_TARGET_POOL", ce + "TargetPool", ce + "TargetPool", false},
		{"COMPUTE_TARGET_POOL_TO_FORWARDING_RULE", ce + "TargetPool", ce + "ForwardingRule", false},
		{"COMPUTE_TARGET_POOL_USE_INSTANCE", ce + "TargetPool", ce + "Instance", false},
		{"COMPUTE_TARGET_SSL_PROXY_TO_BACKEND_SERVICE", ce + "TargetSslProxy", ce + "BackendService", false},
		{"COMPUTE_TARGET_SSL_PROXY_TO_FORWARDING_RULE", ce + "TargetSslProxy", ce + "ForwardingRule", false},
		{"COMPUTE_TARGET_SSL_PROXY_TO_SSL_CERTIFICATE", ce + "TargetSslProxy", ce + "SslCertificate", false},
		{"COMPUTE_TARGET_TCP_PROXY_TO_BACKEND_SERVICE", ce + "TargetTcpProxy", ce + "BackendService", false},
		{"COMPUTE_TARGET_TCP_PROXY_TO_FORWARDING_RULE", ce + "TargetTcpProxy", ce + "ForwardingRule", false},
		{"COMPUTE_TARGET_VPN_GATEWAY_TO_FORWARDING_RULE", ce + "TargetVpnGateway", ce + "ForwardingRule", false},
		{"COMPUTE_TARGET_VPN_GATEWAY_TO_VPN_TUNNEL", ce + "TargetVpnGateway", ce + "VpnTunnel", false},
		{"COMPUTE_URLMAP_TO_BACKEND_BUCKET", ce + "UrlMap", ce + "BackendBucket", false},
		{"COMPUTE_URLMAP_TO_BACKEND_SERVICE", ce + "UrlMap", ce + "BackendService", false},
		{"COMPUTE_URLMAP_TO_TARGET_HTTP_PROXY", ce + "UrlMap", ce + "TargetHttpProxy", false},
		{"COMPUTE_URLMAP_TO_TARGET_HTTPS_PROXY", ce + "UrlMap", ce + "TargetHttpsProxy", false},
		{"COMPUTE_VPN_TUNNEL_TO_TARGET_VPN_GATEWAY", ce + "VpnTunnel", ce + "TargetVpnGateway", false},
		{"GKE_CLUSTER_TO_GKEHUB_MEMBERSHIPS", gke + "Cluster", hub, false},
		{"GKE_CLUSTER_TO_K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE", gke + "Cluster", rb + "ClusterRole", false},
		{"GKE_CLUSTER_TO_K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_BINDING", gke + "Cluster", rb + "ClusterRoleBinding", false},
		{"GKE_CLUSTER_TO_K8S_NAMESPACE", gke + "Cluster", k8s + "Namespace", false},
		{"GKE_CLUSTER_TO_K8S_NODE", gke + "Cluster", k8s + "Node", false},
		{"GKE_CLUSTER_TO_NODE_POOL", gke + "Cluster", gke + "NodePool", false},
		{"GKE_NODE_POOL_TO_CLUSTER", gke + "NodePool", gke + "Cluster", false},
		{"K8S_EXTENSIONS_INGRESS_TO_NAMESPACE", ing, k8s + "Namespace", false},
		{"GKEHUB_MEMBERSHIPS_TO_ANTHOS_CONNECTED_CLUSTER", hub, ac, false},
		{"GKEHUB_MEMBERSHIPS_TO_GKE_CLUSTER", hub, gke + "Cluster", false},
		{"K8S_NAMESPACE_TO_AUTHORIZATION_RBAC_ROLE", k8s + "Namespace", rb + "Role", false},
		{"K8S_NAMESPACE_TO_AUTHORIZATION_RBAC_ROLE_BINDING", k8s + "Namespace", rb + "RoleBinding", false},
		{"K8S_NAMESPACE_TO_EXTENSIONS_INGRESS", k8s + "Namespace", ing, false},
		{"K8S_NAMESPACE_TO_SERVICE", k8s + "Namespace", k8s + "Service", false},
		{"NAMESPACE_TO_CLUSTER", k8s + "Namespace", gke + "Cluster", true},
		{"NODE_TO_CLUSTER", k8s + "Node", gke + "Cluster", true},
		{"NODE_TO_COMPUTE_INSTANCE", k8s + "Node", ce + "Instance", true},
		{"K8S_SERVICE_TO_NAMESPACE", k8s + "Service", k8s + "Namespace", false},
		{"PUBSUB_SUBSCRIPTION_TO_TOPIC", "pubsub.googleapis.com/Subscription", "pubsub.googleapis.com/Topic", false},
		{"PUBSUB_TOPIC_TO_SUBSCRIPTION", "pubsub.googleapis.com/Topic", "pubsub.googleapis.com/Subscription", false},
		{"K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_TO_GKE_CLUSTER", rb + "ClusterRole", gke + "Cluster", false},
		{"K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_BINDING_TO_GKE_CLUSTER", rb + "ClusterRoleBinding", gke + "Cluster", false},
		{"K8S_AUTHORIZATION_RBAC_ROLE_TO_NAMESPACE", rb + "Role", k8s + "Namespace", false},
		{"K8S_AUTHORIZATION_RBAC_ROLE_BINDING_TO_NAMESPACE", rb + "RoleBinding", k8s + "Namespace", false},
		{"STORAGE_BUCKET_TO_COMPUTE_BACKEND_BUCKET", "storage.googleapis.com/Bucket", ce + "BackendBucket", false},
	}
	m := make(map[string]RelationshipType, len(rows))
	for _, r := range rows {
		m[r.Name] = r
	}
	return m
}()

// RelationshipSourceTypes are the asset types some relationship starts
// from, sorted.
func RelationshipSourceTypes() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range Relationships {
		if !seen[r.Source] {
			seen[r.Source] = true
			out = append(out, r.Source)
		}
	}
	sort.Strings(out)
	return out
}

// CheckRelationshipTypes is Google's rule for a request's
// relationship_types against its asset types (the Feed and
// ExportAssets references, the same in ListAssets and
// BatchGetAssetsHistory): with relationship types given, each must be one
// of the asset types' supported relationships, and each asset type a
// source type of one of them; with none given, every asset type must
// have relationship support. A pattern ("compute.googleapis.com.*")
// belongs when it matches such a type. It returns the types to keep,
// nil for all.
func CheckRelationshipTypes(rels, assetTypes []string, want *TypeFilter) (map[string]bool, error) {
	if len(rels) == 0 {
		for _, t := range assetTypes {
			f, err := pattern(t)
			if err != nil {
				return nil, err
			}
			if !anyMatch(f, RelationshipSourceTypes()) {
				return nil, &ParseError{Msg: "Asset type " + quote(t) + " has no relationship support."}
			}
		}
		return nil, nil
	}
	out := map[string]bool{}
	var sources []string
	for _, n := range rels {
		r, ok := Relationships[n]
		if !ok {
			return nil, &ParseError{Msg: "Relationship type " + quote(n) + " is not a supported relationship type."}
		}
		if !want.Matches(r.Source) {
			return nil, &ParseError{Msg: "Relationship type " + quote(n) + " does not belong to the supported relationship types of the requested asset types."}
		}
		out[n] = true
		sources = append(sources, r.Source)
	}
	for _, t := range assetTypes {
		f, err := pattern(t)
		if err != nil {
			return nil, err
		}
		if !anyMatch(f, sources) {
			return nil, &ParseError{Msg: "Asset type " + quote(t) + " is not a source type of the requested relationship types " + strings.Join(rels, ", ") + "."}
		}
	}
	return out, nil
}

// pattern is one asset type, or RE2 expression, as a filter.
func pattern(t string) (*TypeFilter, error) {
	re, err := regexp.Compile("^(?:" + strings.TrimSpace(t) + ")$")
	if err != nil {
		return nil, &ParseError{Msg: "Invalid asset type " + quote(t) + ": it is not a valid regular expression."}
	}
	return &TypeFilter{res: []*regexp.Regexp{re}}, nil
}

func anyMatch(f *TypeFilter, types []string) bool {
	for _, t := range types {
		if f.Matches(t) {
			return true
		}
	}
	return false
}

func quote(s string) string { return `"` + s + `"` }

// SearchRelationships are r's relationships the resource search returns.
func (r Resource) SearchRelationships() map[string][]Related {
	var out map[string][]Related
	for t, xs := range r.Related {
		if Relationships[t].Search && len(xs) > 0 {
			if out == nil {
				out = map[string][]Related{}
			}
			out[t] = xs
		}
	}
	return out
}

// RelateByName adds the relationships a source's resources have by their
// names alone: a Bigtable instance and its clusters, tables and app
// profiles, each way. rs are one source's resources of one project.
func RelateByName(rs []Resource) {
	idx := map[string]int{}
	for i, r := range rs {
		idx[r.Name] = i
	}
	add := func(i int, rel, typ, name string) {
		if rs[i].Related == nil {
			rs[i].Related = map[string][]Related{}
		}
		for _, x := range rs[i].Related[rel] {
			if x.Name == name {
				return
			}
		}
		rs[i].Related[rel] = append(rs[i].Related[rel], Related{AssetType: typ, Name: name})
	}
	children := map[string][2]string{
		"bigtableadmin.googleapis.com/Cluster":    {"BIGTABLE_INSTANCE_TO_CLUSTER", "BIGTABLE_CLUSTER_TO_INSTANCE"},
		"bigtableadmin.googleapis.com/Table":      {"BIGTABLE_INSTANCE_TO_TABLE", "BIGTABLE_TABLE_TO_INSTANCE"},
		"bigtableadmin.googleapis.com/AppProfile": {"BIGTABLE_INSTANCE_TO_APP_PROFILE", "BIGTABLE_APP_PROFILE_TO_INSTANCE"},
	}
	for i, r := range rs {
		pair, ok := children[r.AssetType]
		if !ok {
			continue
		}
		cut := strings.Index(r.Name, "/instances/")
		if cut < 0 {
			continue
		}
		rest := r.Name[cut+len("/instances/"):]
		id, _, _ := strings.Cut(rest, "/")
		inst := r.Name[:cut] + "/instances/" + id
		add(i, pair[1], "bigtableadmin.googleapis.com/Instance", inst)
		if j, ok := idx[inst]; ok {
			add(j, pair[0], r.AssetType, r.Name)
		}
	}
}
