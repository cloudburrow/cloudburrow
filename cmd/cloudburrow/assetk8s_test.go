package main

import (
	"context"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

func k8sObj(apiVersion, kind, ns, name string, labels map[string]any, extra map[string]any) *unstructured.Unstructured {
	md := map[string]any{"name": name, "creationTimestamp": "2026-12-02T10:00:00Z",
		"managedFields": []any{map[string]any{"manager": "kubectl"}}}
	if ns != "" {
		md["namespace"] = ns
	}
	if labels != nil {
		md["labels"] = labels
	}
	o := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": md}
	for k, v := range extra {
		o[k] = v
	}
	return &unstructured.Unstructured{Object: o}
}

// fakeK8s is a cache whose clusters are fake clients holding objs, and a
// count of the list requests each resource took.
func fakeK8s(t *testing.T, objs ...runtime.Object) (*k8sAssetCache, map[string]int) {
	t.Helper()
	lists := map[schema.GroupVersionResource]string{}
	for _, k := range append(k8sKinds, k8sExtensionsIngress) {
		lists[k.gvr()] = k.Kind + "List"
	}
	counts := map[string]int{}
	c := newK8sAssetCache()
	c.connect = func(gke.Access) (dynamic.Interface, discovery.DiscoveryInterface, error) {
		dyn := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, objs...)
		dyn.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
			countsMu.Lock()
			defer countsMu.Unlock()
			counts[a.GetResource().Resource]++
			return false, nil, nil
		})
		return dyn, &fakediscovery.FakeDiscovery{Fake: &k8stesting.Fake{}}, nil
	}
	return c, counts
}

// TestK8sAssetsNamesDataAndRelationships (#2395): a cluster's objects are
// assets under Google's names, their data the object without managed
// fields (and a Secret without its values), each related to its cluster
// or namespace and a namespace to its objects; a second read is the
// watch's cache, no new listing, and a type no request wants is never
// watched.
func TestK8sAssetsNamesDataAndRelationships(t *testing.T) {
	c, counts := fakeK8s(t,
		k8sObj("v1", "Namespace", "", "shop", map[string]any{"team": "a"}, nil),
		k8sObj("v1", "Node", "", "gke-c-default-pool-1", map[string]any{"cloud.google.com/gke-nodepool": "default-pool",
			"topology.kubernetes.io/zone": "us-central1-a"}, nil),
		k8sObj("v1", "Service", "shop", "web", nil, nil),
		k8sObj("v1", "Secret", "shop", "pw", nil, map[string]any{"data": map[string]any{"p": "c2VjcmV0"}}),
		k8sObj("rbac.authorization.k8s.io/v1", "Role", "shop", "reader", nil, nil),
		k8sObj("rbac.authorization.k8s.io/v1", "RoleBinding", "shop", "readers", nil, nil),
		k8sObj("rbac.authorization.k8s.io/v1", "ClusterRole", "", "viewer", nil, nil),
		k8sObj("networking.k8s.io/v1", "Ingress", "shop", "front", nil, nil),
		k8sObj("apps/v1", "Deployment", "shop", "api", nil, nil),
	)
	cl := k8sCluster{rel: "projects/p/locations/us-central1-a/clusters/c", full: "//container.googleapis.com/projects/p/locations/us-central1-a/clusters/c",
		project: "p", location: "us-central1-a", running: true, live: true}
	types := []string{"k8s.io/Namespace", "k8s.io/Node", "k8s.io/Secret", "extensions.k8s.io/Ingress", "apps.k8s.io/Deployment",
		"rbac.authorization.k8s.io/ClusterRole"}
	need := append(append([]string{}, types...), k8sNeeds["k8s.io/Namespace"]...)
	cc, err := c.cluster(cl.rel, gke.Access{Endpoint: "x"})
	if err != nil {
		t.Fatal(err)
	}
	read := func() map[string]assetinv.Resource {
		var kinds []k8sKind
		for _, t := range need {
			k, _ := k8sKindOf(t)
			kinds = append(kinds, k)
		}
		byGVR, err := cc.objects(context.Background(), kinds, true)
		if err != nil {
			t.Fatal(err)
		}
		objs := map[string][]*unstructured.Unstructured{}
		for _, k := range kinds {
			objs[k.Type] = byGVR[k.gvr()]
		}
		out := map[string]assetinv.Resource{}
		for _, r := range (assetDeps{}).k8sClusterAssets(cl, types, objs) {
			out[r.Name] = assetinv.Derive(r)
		}
		return out
	}
	got := read()
	ns := cl.full + "/k8s/namespaces/shop"
	want := map[string]string{
		ns: "k8s.io/Namespace",
		cl.full + "/k8s/nodes/gke-c-default-pool-1":                    "k8s.io/Node",
		ns + "/secrets/pw":                                             "k8s.io/Secret",
		ns + "/extensions/ingresses/front":                             "extensions.k8s.io/Ingress",
		ns + "/apps/deployments/api":                                   "apps.k8s.io/Deployment",
		cl.full + "/k8s/rbac.authorization.k8s.io/clusterroles/viewer": "rbac.authorization.k8s.io/ClusterRole",
	}
	if len(got) != len(want) {
		t.Fatalf("assets = %v, want %v", keys(got), want)
	}
	for n, typ := range want {
		if got[n].AssetType != typ {
			t.Errorf("%s: type %q, want %q", n, got[n].AssetType, typ)
		}
	}
	nsr := got[ns]
	if nsr.Parent != cl.full || nsr.ParentType != "container.googleapis.com/Cluster" || nsr.Labels["team"] != "a" ||
		nsr.CreateTime.IsZero() || nsr.Version != "v1" || nsr.DiscoveryName != "io.k8s.api.core.v1.Namespace" {
		t.Errorf("namespace = %+v", nsr)
	}
	if md := nsr.Data["metadata"].(map[string]any); md["managedFields"] != nil {
		t.Errorf("namespace data keeps managedFields: %v", md)
	}
	relNames := func(r assetinv.Resource, rel string) []string {
		var out []string
		for _, x := range r.Related[rel] {
			out = append(out, x.Name)
		}
		return out
	}
	for rel, w := range map[string]string{
		"NAMESPACE_TO_CLUSTER":                             cl.full,
		"K8S_NAMESPACE_TO_SERVICE":                         ns + "/services/web",
		"K8S_NAMESPACE_TO_EXTENSIONS_INGRESS":              ns + "/extensions/ingresses/front",
		"K8S_NAMESPACE_TO_AUTHORIZATION_RBAC_ROLE":         ns + "/rbac.authorization.k8s.io/roles/reader",
		"K8S_NAMESPACE_TO_AUTHORIZATION_RBAC_ROLE_BINDING": ns + "/rbac.authorization.k8s.io/rolebindings/readers",
	} {
		if g := relNames(nsr, rel); len(g) != 1 || g[0] != w {
			t.Errorf("namespace %s = %v, want %s", rel, g, w)
		}
		if _, ok := assetinv.Relationships[rel]; !ok {
			t.Errorf("%s is not one of Google's relationship types", rel)
		}
	}
	node := got[cl.full+"/k8s/nodes/gke-c-default-pool-1"]
	if g := relNames(node, "NODE_TO_CLUSTER"); len(g) != 1 || g[0] != cl.full {
		t.Errorf("NODE_TO_CLUSTER = %v", g)
	}
	if g := relNames(node, "NODE_TO_COMPUTE_INSTANCE"); len(g) != 0 {
		t.Errorf("NODE_TO_COMPUTE_INSTANCE without Compute Engine = %v", g)
	}
	sec := got[ns+"/secrets/pw"]
	if _, ok := sec.Data["data"]; ok || sec.Parent != ns || sec.ParentType != "k8s.io/Namespace" {
		t.Errorf("secret = %+v", sec)
	}
	ing := got[ns+"/extensions/ingresses/front"]
	if g := relNames(ing, "K8S_EXTENSIONS_INGRESS_TO_NAMESPACE"); len(g) != 1 || g[0] != ns {
		t.Errorf("K8S_EXTENSIONS_INGRESS_TO_NAMESPACE = %v", g)
	}
	cr := got[cl.full+"/k8s/rbac.authorization.k8s.io/clusterroles/viewer"]
	if g := relNames(cr, "K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_TO_GKE_CLUSTER"); len(g) != 1 || g[0] != cl.full {
		t.Errorf("cluster role's relationship = %v", g)
	}
	if dep := got[ns+"/apps/deployments/api"]; dep.DiscoveryName != "io.k8s.api.apps.v1.Deployment" || dep.DiscoveryURI != k8sDiscoveryURI ||
		dep.Data["apiVersion"] != "apps/v1" {
		t.Errorf("deployment = %+v", dep)
	}

	// The second read is the watches' cache.
	countsMu.Lock()
	before := map[string]int{}
	for k, v := range counts {
		before[k] = v
	}
	countsMu.Unlock()
	if len(read()) != len(want) {
		t.Error("second read differs")
	}
	countsMu.Lock()
	defer countsMu.Unlock()
	for k, v := range counts {
		if before[k] != v {
			t.Errorf("second read listed %s again (%d, then %d)", k, before[k], v)
		}
	}
	if counts["pods"] != 0 || counts["gateways"] != 0 {
		t.Errorf("unwanted types were listed: %v", counts)
	}

	// A project's cluster no longer listed loses its watches.
	c.retain("p", map[string]bool{})
	if c.existing(cl.rel) != nil {
		t.Error("retain kept a deleted cluster's watches")
	}
}

// TestK8sAssetTypesAreGoogles (#2395): every Kubernetes asset type the
// source reports is one Google lists, and every relationship it builds
// is one of Google's with the source and target types Google gives it.
func TestK8sAssetTypesAreGoogles(t *testing.T) {
	google := map[string]bool{}
	for _, g := range assetinv.GoogleTypes {
		google[g] = true
	}
	for _, typ := range k8sAssetTypes() {
		if !google[typ] {
			t.Errorf("%s is not in GoogleTypes", typ)
		}
	}
	check := func(rel, src, dst string) {
		r, ok := assetinv.Relationships[rel]
		if !ok || r.Source != src || r.Target != dst {
			t.Errorf("%s: %s -> %s, Google's %+v", rel, src, dst, r)
		}
	}
	for typ, rel := range k8sToCluster {
		check(rel, typ, "container.googleapis.com/Cluster")
	}
	for typ, rel := range k8sToNamespace {
		check(rel, typ, "k8s.io/Namespace")
	}
	for rel, tt := range k8sFromNamespace {
		check(rel, "k8s.io/Namespace", tt[0])
	}
	for rel, typ := range k8sClusterChildren {
		check(rel, "container.googleapis.com/Cluster", typ)
	}
	check("NODE_TO_COMPUTE_INSTANCE", "k8s.io/Node", "compute.googleapis.com/Instance")
	check("COMPUTE_INSTANCE_TO_K8S_NODE", "compute.googleapis.com/Instance", "k8s.io/Node")
	if assetinv.Searched("k8s.io/Secret") {
		t.Error("k8s.io/Secret is searched; Google: not available in the search APIs")
	}
}

// countsMu guards fakeK8s's counts.
var countsMu sync.Mutex

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
