package main

import (
	"maps"
	"slices"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
)

// Compute Engine's relationships (#2361), as Google's relationship types
// page names them (https://docs.cloud.google.com/asset-inventory/docs/relationship-types,
// read 2026-12-02), read from the links each resource's representation
// carries: a forwarding rule's target and backend service, a proxy's URL
// map, certificates and service, a URL map's services and buckets, a
// backend service's groups, a target pool's instances and backup pool, a
// target instance's instance, a VPN gateway's tunnels and forwarding
// rules, a tunnel's gateway, a disk's source image and snapshot, a
// managed group's group, and each group's instances (a managed group's
// by the created-by metadata Google gives them). Each link is recorded
// on the resource that holds it and, where Google has the reverse type,
// on the resource it names when that is in the project too.

type computeLink struct {
	fwd, rev string
}

// relater adds relationships to one project's resources of one source.
type relater struct {
	rs  []assetinv.Resource
	idx map[string]int
}

func newRelater(rs []assetinv.Resource) *relater {
	r := &relater{rs: rs, idx: make(map[string]int, len(rs))}
	for i, x := range rs {
		r.idx[x.Name] = i
	}
	return r
}

func (r *relater) add(i int, rel, typ, name string) {
	x := &r.rs[i]
	if x.Related == nil {
		x.Related = map[string][]assetinv.Related{}
	}
	for _, e := range x.Related[rel] {
		if e.Name == name {
			return
		}
	}
	x.Related[rel] = append(x.Related[rel], assetinv.Related{AssetType: typ, Name: name})
}

// link records l from rs[i] to target, and its reverse on target.
func (r *relater) link(i int, l computeLink, target string) {
	if target == "" || target == r.rs[i].Name {
		return
	}
	typ := assetinv.Relationships[l.fwd].Target
	j, ok := r.idx[target]
	if ok {
		typ = r.rs[j].AssetType
	}
	r.add(i, l.fwd, typ, target)
	if l.rev != "" && ok {
		r.add(j, l.rev, r.rs[i].AssetType, r.rs[i].Name)
	}
}

// computeRef is a link in a compute representation as a full resource
// name: an absolute URL, or a relative projects/... name (the created-by
// metadata's).
func computeRef(v string) string {
	if strings.HasPrefix(v, "projects/") {
		return "//compute.googleapis.com/" + v
	}
	return computeFull(v)
}

func refsOf(v any) []string {
	switch t := v.(type) {
	case string:
		if n := computeRef(t); n != "" {
			return []string{n}
		}
	case []any:
		var out []string
		for _, e := range t {
			out = append(out, refsOf(e)...)
		}
		return out
	}
	return nil
}

func collectionOf(full string) string {
	p := strings.Split(full, "/")
	if len(p) < 2 {
		return ""
	}
	return p[len(p)-2]
}

// urlMapServices are the backend services and buckets a URL map routes
// to, wherever its default, path rules, route rules and weighted
// services name them.
func urlMapServices(v any, out map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			if s, ok := e.(string); ok && (k == "defaultService" || k == "service" || k == "backendService") {
				if n := computeRef(s); n != "" {
					out[n] = true
				}
				continue
			}
			urlMapServices(e, out)
		}
	case []any:
		for _, e := range t {
			urlMapServices(e, out)
		}
	}
}

// relateCompute adds the relationships of one project's Compute Engine
// resources; members are unmanaged groups' instances by group name.
func relateCompute(rs []assetinv.Resource, members map[string][]string) {
	r := newRelater(rs)
	frTargets := map[string]computeLink{
		"targetHttpProxies":  {"COMPUTE_FORWARDING_RULE_TO_TARGET_HTTP_PROXY", "COMPUTE_TARGET_HTTP_PROXY_TO_FORWARDING_RULE"},
		"targetHttpsProxies": {"COMPUTE_FORWARDING_RULE_TO_TARGET_HTTPS_PROXY", "COMPUTE_TARGET_HTTPS_PROXY_TO_FORWARDING_RULE"},
		"targetInstances":    {"COMPUTE_FORWARDING_RULE_TO_TARGET_INSTANCE", "COMPUTE_TARGET_INSTANCE_TO_FORWARDING_RULE"},
		"targetPools":        {"COMPUTE_FORWARDING_RULE_TO_TARGET_POOL", "COMPUTE_TARGET_POOL_TO_FORWARDING_RULE"},
		"targetSslProxies":   {"COMPUTE_FORWARDING_RULE_TO_TARGET_SSL_PROXY", "COMPUTE_TARGET_SSL_PROXY_TO_FORWARDING_RULE"},
		"targetTcpProxies":   {"COMPUTE_FORWARDING_RULE_TO_TARGET_TCP_PROXY", "COMPUTE_TARGET_TCP_PROXY_TO_FORWARDING_RULE"},
		"targetVpnGateways":  {"COMPUTE_FORWARDING_RULE_TO_TARGET_VPN_GATEWAY", "COMPUTE_TARGET_VPN_GATEWAY_TO_FORWARDING_RULE"},
	}
	// A managed group's group, by manager.
	mgrGroup := map[string]string{}
	for _, x := range rs {
		if x.AssetType == "compute.googleapis.com/InstanceGroupManager" {
			mgrGroup[x.Name] = computeRef(astr(x.Data["instanceGroup"]))
		}
	}
	for i := range rs {
		x := rs[i]
		d := x.Data
		kind := strings.TrimPrefix(x.AssetType, "compute.googleapis.com/")
		switch kind {
		case "Disk":
			for _, n := range refsOf(d["sourceImage"]) {
				r.link(i, computeLink{"COMPUTE_DISK_BOOTED_FROM_IMAGE", "COMPUTE_IMAGE_BOOT_DISK"}, n)
			}
			for _, n := range refsOf(d["sourceSnapshot"]) {
				r.link(i, computeLink{"COMPUTE_DISK_BOOTED_FROM_SNAPSHOT", "COMPUTE_SNAPSHOT_BOOT_DISK"}, n)
			}
		case "ForwardingRule", "GlobalForwardingRule":
			for _, n := range refsOf(d["target"]) {
				if l, ok := frTargets[collectionOf(n)]; ok {
					r.link(i, l, n)
				}
			}
			for _, n := range refsOf(d["backendService"]) {
				r.link(i, computeLink{"COMPUTE_FORWARDING_RULE_TO_BACKEND_SERVICE", "COMPUTE_BACKEND_SERVICE_TO_FORWARDING_RULE"}, n)
			}
		case "TargetHttpProxy":
			for _, n := range refsOf(d["urlMap"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_HTTP_PROXY_TO_URLMAP", "COMPUTE_URLMAP_TO_TARGET_HTTP_PROXY"}, n)
			}
		case "TargetHttpsProxy":
			for _, n := range refsOf(d["urlMap"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_HTTPS_PROXY_TO_URLMAP", "COMPUTE_URLMAP_TO_TARGET_HTTPS_PROXY"}, n)
			}
			for _, n := range refsOf(d["sslCertificates"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_HTTPS_PROXY_TO_SSL_CERTIFICATE", "COMPUTE_SSL_CERTIFICATE_TO_TARGET_HTTPS_PROXY"}, n)
			}
		case "TargetSslProxy":
			for _, n := range refsOf(d["service"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_SSL_PROXY_TO_BACKEND_SERVICE", "COMPUTE_BACKEND_SERVICE_TO_TARGET_SSL_PROXY"}, n)
			}
			for _, n := range refsOf(d["sslCertificates"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_SSL_PROXY_TO_SSL_CERTIFICATE", "COMPUTE_SSL_CERTIFICATE_TO_TARGET_SSL_PROXY"}, n)
			}
		case "TargetTcpProxy":
			for _, n := range refsOf(d["service"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_TCP_PROXY_TO_BACKEND_SERVICE", "COMPUTE_BACKEND_SERVICE_TO_TARGET_TCP_PROXY"}, n)
			}
		case "UrlMap":
			svcs := map[string]bool{}
			urlMapServices(d, svcs)
			for _, n := range slices.Sorted(maps.Keys(svcs)) {
				switch collectionOf(n) {
				case "backendServices":
					r.link(i, computeLink{"COMPUTE_URLMAP_TO_BACKEND_SERVICE", "COMPUTE_BACKEND_SERVICE_TO_URLMAP"}, n)
				case "backendBuckets":
					r.link(i, computeLink{"COMPUTE_URLMAP_TO_BACKEND_BUCKET", "COMPUTE_BACKEND_BUCKET_TO_URLMAP"}, n)
				}
			}
		case "BackendService", "RegionBackendService":
			if bs, ok := d["backends"].([]any); ok {
				for _, b := range bs {
					m, _ := b.(map[string]any)
					for _, n := range refsOf(m["group"]) {
						switch collectionOf(n) {
						case "instanceGroups":
							r.link(i, computeLink{"COMPUTE_BACKEND_SERVICE_TO_INSTANCE_GROUP", "COMPUTE_INSTANCE_GROUP_TO_BACKEND_SERVICE"}, n)
						case "networkEndpointGroups":
							r.link(i, computeLink{"COMPUTE_BACKEND_SERVICE_TO_NETWORK_ENDPOINT_GROUP", "COMPUTE_NETWORK_ENDPOINT_GROUP_TO_BACKEND_SERVICE"}, n)
						}
					}
				}
			}
		case "BackendBucket":
			if b := astr(d["bucketName"]); b != "" {
				r.link(i, computeLink{"COMPUTE_BACKEND_BUCKET_TO_STORAGE_BUCKET", ""}, "//storage.googleapis.com/"+b)
			}
		case "TargetPool":
			for _, n := range refsOf(d["instances"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_POOL_USE_INSTANCE", "COMPUTE_INSTANCE_IS_IN_TARGET_POOL"}, n)
			}
			for _, n := range refsOf(d["backupPool"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_POOL_BACKUP_TARGET_POOL", "COMPUTE_TARGET_POOL_BACKUP_BY_TARGET_POOL"}, n)
			}
		case "TargetInstance":
			for _, n := range refsOf(d["instance"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_INSTANCE_TO_INSTANCE", "COMPUTE_INSTANCE_TO_TARGET_INSTANCE"}, n)
			}
		case "TargetVpnGateway":
			for _, n := range refsOf(d["tunnels"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_VPN_GATEWAY_TO_VPN_TUNNEL", "COMPUTE_VPN_TUNNEL_TO_TARGET_VPN_GATEWAY"}, n)
			}
			for _, n := range refsOf(d["forwardingRules"]) {
				r.link(i, computeLink{"COMPUTE_TARGET_VPN_GATEWAY_TO_FORWARDING_RULE", "COMPUTE_FORWARDING_RULE_TO_TARGET_VPN_GATEWAY"}, n)
			}
		case "VpnTunnel":
			for _, n := range refsOf(d["targetVpnGateway"]) {
				r.link(i, computeLink{"COMPUTE_VPN_TUNNEL_TO_TARGET_VPN_GATEWAY", "COMPUTE_TARGET_VPN_GATEWAY_TO_VPN_TUNNEL"}, n)
			}
		case "InstanceGroupManager":
			if g := mgrGroup[x.Name]; g != "" {
				r.link(i, computeLink{"COMPUTE_INSTANCE_GROUP_MANAGER_TO_INSTANCE_GROUP", "INSTANCEGROUP_TO_INSTANCEGROUPMANAGER"}, g)
			}
		case "InstanceGroup":
			for _, m := range members[x.Name] {
				r.link(i, computeLink{"COMPUTE_INSTANCE_GROUP_TO_INSTANCE", "INSTANCE_TO_INSTANCEGROUP"}, computeRef(m))
			}
		case "Instance":
			md, _ := d["metadata"].(map[string]any)
			items, _ := md["items"].([]any)
			for _, it := range items {
				m, _ := it.(map[string]any)
				if astr(m["key"]) != "created-by" {
					continue
				}
				mgr := computeRef(astr(m["value"]))
				if mgr == "" || collectionOf(mgr) != "instanceGroupManagers" {
					continue
				}
				r.link(i, computeLink{"INSTANCE_TO_INSTANCEGROUPMANAGER", "COMPUTE_INSTANCE_GROUP_MANAGER_TO_INSTANCE"}, mgr)
				if g := mgrGroup[mgr]; g != "" {
					r.link(i, computeLink{"INSTANCE_TO_INSTANCEGROUP", "COMPUTE_INSTANCE_GROUP_TO_INSTANCE"}, g)
				}
			}
		}
	}
}

// relateBucketsToBackendBuckets adds STORAGE_BUCKET_TO_COMPUTE_BACKEND_BUCKET
// to a project's buckets from its backend buckets (full name -> bucket).
func relateBucketsToBackendBuckets(rs []assetinv.Resource, backendBuckets map[string]string) {
	r := newRelater(rs)
	for _, bb := range slices.Sorted(maps.Keys(backendBuckets)) {
		bucket := backendBuckets[bb]
		if i, ok := r.idx["//storage.googleapis.com/"+bucket]; ok {
			r.add(i, "STORAGE_BUCKET_TO_COMPUTE_BACKEND_BUCKET", "compute.googleapis.com/BackendBucket", bb)
		}
	}
}
