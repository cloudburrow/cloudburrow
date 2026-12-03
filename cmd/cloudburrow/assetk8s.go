package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// Cloud Asset Inventory's Kubernetes objects (#2395): each served
// Kubernetes Engine cluster's Namespaces, Nodes, Pods, workloads, RBAC
// objects and the rest, under the asset types Google's supported asset
// types page lists for Google Kubernetes Engine and the names its resource
// name format page gives them (read 2026-12-02):
//
//	//container.googleapis.com/projects/P/locations/L/clusters/C/k8s/namespaces/NS/pods/POD
//
// Their data is the object the cluster's Kubernetes API returns, as
// Google's is ("version": "v1", "discoveryName":
// "io.k8s.api.apps.v1.Deployment", Kubernetes' OpenAPI document, in the
// apps.k8s.io/Deployment record Google Security Operations' Kubernetes
// context documentation shows).
//
// A cluster is read through its own endpoint and client certificate (the
// API's masterAuth), never a kubeconfig of the machine's. Nothing is
// listed per request: the first request that wants a type of a cluster
// starts a watch (a client-go informer) of that type alone, and every
// request after reads the watch's cache. A cluster's watches stop when
// it is deleted, stops running or has not been read for k8sIdle.

// k8sKind is one Kubernetes asset type and the resource it is read from.
type k8sKind struct {
	// Type is the asset type, apps.k8s.io/Deployment.
	Type string
	// Group, Version and Resource are the API resource read.
	Group, Version, Resource, Kind string
	Namespaced                     bool
	// Path is the name's segments after k8s/ (namespaced: after
	// k8s/namespaces/NS/), before the object's name.
	Path string
	// Disc is the resource's discoveryName.
	Disc string
	// Optional is a resource a cluster serves only once its CRDs are
	// installed (the Gateway API's): a cluster that does not serve it
	// has none.
	Optional bool
}

func (k k8sKind) gvr() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: k.Group, Version: k.Version, Resource: k.Resource}
}

// k8sDiscoveryURI is the discoveryDocumentUri of every Kubernetes asset:
// Kubernetes' OpenAPI document.
const k8sDiscoveryURI = "https://raw.githubusercontent.com/kubernetes/kubernetes/master/api/openapi-spec/swagger.json"

func core(kind, resource string, namespaced bool) k8sKind {
	return k8sKind{Type: "k8s.io/" + kind, Version: "v1", Resource: resource, Kind: kind, Namespaced: namespaced, Path: resource,
		Disc: "io.k8s.api.core.v1." + kind}
}

func grouped(typ, group, version, resource, kind, path string, namespaced bool) k8sKind {
	short := strings.TrimSuffix(strings.TrimSuffix(group, ".k8s.io"), ".authorization")
	return k8sKind{Type: typ, Group: group, Version: version, Resource: resource, Kind: kind, Namespaced: namespaced,
		Path: path + "/" + resource, Disc: "io.k8s.api." + short + "." + version + "." + kind}
}

func gateway(kind, resource, version string, namespaced bool) k8sKind {
	return k8sKind{Type: "gateway.networking.k8s.io/" + kind, Group: "gateway.networking.k8s.io", Version: version, Resource: resource,
		Kind: kind, Namespaced: namespaced, Path: "apis/gateway.networking.k8s.io/" + resource,
		// UNVERIFIED (re-read 2026-12-02): Google documents no discoveryName for
		// the Gateway API's types; this is the Gateway API's OpenAPI name.
		Disc: "io.k8s.networking.gateway." + version + "." + kind, Optional: true}
}

// k8sKinds are the Kubernetes asset types the clusters report.
//
// extensions.k8s.io/Ingress is each networking.k8s.io/v1 Ingress again,
// under the name Google gives the type (k8sExtensionsIngress), since the
// extensions API is no longer served (Kubernetes 1.22) and Google's
// relationship types (K8S_NAMESPACE_TO_EXTENSIONS_INGRESS) name it.
// extensions.k8s.io/DaemonSet is not reported: Kubernetes no longer serves
// it, nor apps/v1's DaemonSets under it, and its name format is zonal
// only (UNVERIFIED, re-read 2026-12-02: Google does not say what a current cluster
// reports for these two).
var k8sKinds = []k8sKind{
	grouped("admissionregistration.k8s.io/MutatingWebhookConfiguration", "admissionregistration.k8s.io", "v1",
		"mutatingwebhookconfigurations", "MutatingWebhookConfiguration", "admissionregistration.k8s.io", false),
	grouped("admissionregistration.k8s.io/ValidatingWebhookConfiguration", "admissionregistration.k8s.io", "v1",
		"validatingwebhookconfigurations", "ValidatingWebhookConfiguration", "admissionregistration.k8s.io", false),
	grouped("apps.k8s.io/DaemonSet", "apps", "v1", "daemonsets", "DaemonSet", "apps", true),
	grouped("apps.k8s.io/Deployment", "apps", "v1", "deployments", "Deployment", "apps", true),
	grouped("apps.k8s.io/ReplicaSet", "apps", "v1", "replicasets", "ReplicaSet", "apps", true),
	grouped("apps.k8s.io/StatefulSet", "apps", "v1", "statefulsets", "StatefulSet", "apps", true),
	grouped("autoscaling.k8s.io/HorizontalPodAutoscaler", "autoscaling", "v2", "horizontalpodautoscalers", "HorizontalPodAutoscaler",
		"autoscaling", true),
	grouped("batch.k8s.io/CronJob", "batch", "v1", "cronjobs", "CronJob", "batch", true),
	grouped("batch.k8s.io/Job", "batch", "v1", "jobs", "Job", "batch", true),
	gateway("Gateway", "gateways", "v1", true),
	gateway("GatewayClass", "gatewayclasses", "v1", false),
	gateway("HTTPRoute", "httproutes", "v1", true),
	gateway("ReferenceGrant", "referencegrants", "v1beta1", true),
	core("Endpoints", "endpoints", true),
	core("Namespace", "namespaces", false),
	core("Node", "nodes", false),
	core("PersistentVolume", "persistentvolumes", false),
	core("PersistentVolumeClaim", "persistentvolumeclaims", true),
	core("Pod", "pods", true),
	core("PodTemplate", "podtemplates", true),
	core("ReplicationController", "replicationcontrollers", true),
	core("ResourceQuota", "resourcequotas", true),
	core("Secret", "secrets", true),
	core("Service", "services", true),
	core("ServiceAccount", "serviceaccounts", true),
	grouped("networking.k8s.io/Ingress", "networking.k8s.io", "v1", "ingresses", "Ingress", "networking.k8s.io", true),
	grouped("networking.k8s.io/NetworkPolicy", "networking.k8s.io", "v1", "networkpolicies", "NetworkPolicy", "networking.k8s.io", true),
	grouped("policy.k8s.io/PodDisruptionBudget", "policy", "v1", "poddisruptionbudgets", "PodDisruptionBudget", "policy", true),
	grouped("rbac.authorization.k8s.io/ClusterRole", "rbac.authorization.k8s.io", "v1", "clusterroles", "ClusterRole",
		"rbac.authorization.k8s.io", false),
	grouped("rbac.authorization.k8s.io/ClusterRoleBinding", "rbac.authorization.k8s.io", "v1", "clusterrolebindings", "ClusterRoleBinding",
		"rbac.authorization.k8s.io", false),
	grouped("rbac.authorization.k8s.io/Role", "rbac.authorization.k8s.io", "v1", "roles", "Role", "rbac.authorization.k8s.io", true),
	grouped("rbac.authorization.k8s.io/RoleBinding", "rbac.authorization.k8s.io", "v1", "rolebindings", "RoleBinding",
		"rbac.authorization.k8s.io", true),
	grouped("storage.k8s.io/StorageClass", "storage.k8s.io", "v1", "storageclasses", "StorageClass", "storage.k8s.io", false),
}

// k8sExtensionsIngress is extensions.k8s.io/Ingress: networking.k8s.io's
// Ingresses under extensions/ingresses.
var k8sExtensionsIngress = k8sKind{Type: "extensions.k8s.io/Ingress", Group: "networking.k8s.io", Version: "v1", Resource: "ingresses",
	Kind: "Ingress", Namespaced: true, Path: "extensions/ingresses", Disc: "io.k8s.api.networking.v1.Ingress"}

// k8sKindOf is a Kubernetes asset type's kind.
func k8sKindOf(t string) (k8sKind, bool) {
	if t == k8sExtensionsIngress.Type {
		return k8sExtensionsIngress, true
	}
	for _, k := range k8sKinds {
		if k.Type == t {
			return k, true
		}
	}
	return k8sKind{}, false
}

// k8sAssetTypes are the asset types the Kubernetes source reports.
func k8sAssetTypes() []string {
	out := []string{k8sExtensionsIngress.Type}
	for _, k := range k8sKinds {
		out = append(out, k.Type)
	}
	sort.Strings(out)
	return out
}

// k8sNeeds are, by asset type, the types its relationships are read from:
// a namespace's Services, Roles, RoleBindings and Ingresses.
var k8sNeeds = map[string][]string{
	"k8s.io/Namespace": {"k8s.io/Service", "rbac.authorization.k8s.io/Role", "rbac.authorization.k8s.io/RoleBinding",
		"networking.k8s.io/Ingress"},
}

// k8sClusterChildren are the types of a cluster's objects its
// container.googleapis.com/Cluster asset relates to, by relationship.
var k8sClusterChildren = map[string]string{
	"GKE_CLUSTER_TO_K8S_NAMESPACE":                               "k8s.io/Namespace",
	"GKE_CLUSTER_TO_K8S_NODE":                                    "k8s.io/Node",
	"GKE_CLUSTER_TO_K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE":         "rbac.authorization.k8s.io/ClusterRole",
	"GKE_CLUSTER_TO_K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_BINDING": "rbac.authorization.k8s.io/ClusterRoleBinding",
}

// k8sToCluster and k8sToNamespace are the relationships an object of a
// type has with its cluster, and with its namespace.
var (
	k8sToCluster = map[string]string{
		"k8s.io/Namespace":                             "NAMESPACE_TO_CLUSTER",
		"k8s.io/Node":                                  "NODE_TO_CLUSTER",
		"rbac.authorization.k8s.io/ClusterRole":        "K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_TO_GKE_CLUSTER",
		"rbac.authorization.k8s.io/ClusterRoleBinding": "K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_BINDING_TO_GKE_CLUSTER",
	}
	k8sToNamespace = map[string]string{
		"k8s.io/Service":                        "K8S_SERVICE_TO_NAMESPACE",
		"extensions.k8s.io/Ingress":             "K8S_EXTENSIONS_INGRESS_TO_NAMESPACE",
		"rbac.authorization.k8s.io/Role":        "K8S_AUTHORIZATION_RBAC_ROLE_TO_NAMESPACE",
		"rbac.authorization.k8s.io/RoleBinding": "K8S_AUTHORIZATION_RBAC_ROLE_BINDING_TO_NAMESPACE",
	}
	// k8sFromNamespace are a namespace's relationships with its objects:
	// the type the relationship names, and the type it is read from.
	k8sFromNamespace = map[string][2]string{
		"K8S_NAMESPACE_TO_SERVICE":                         {"k8s.io/Service", "k8s.io/Service"},
		"K8S_NAMESPACE_TO_EXTENSIONS_INGRESS":              {"extensions.k8s.io/Ingress", "networking.k8s.io/Ingress"},
		"K8S_NAMESPACE_TO_AUTHORIZATION_RBAC_ROLE":         {"rbac.authorization.k8s.io/Role", "rbac.authorization.k8s.io/Role"},
		"K8S_NAMESPACE_TO_AUTHORIZATION_RBAC_ROLE_BINDING": {"rbac.authorization.k8s.io/RoleBinding", "rbac.authorization.k8s.io/RoleBinding"},
	}
)

// k8sIdle is how long a cluster's watches run unread.
const k8sIdle = 10 * time.Minute

// k8sSyncTimeout bounds a new watch's first listing.
const k8sSyncTimeout = 20 * time.Second

// k8sOptionalTTL is how long a cluster's answer to whether it serves an
// optional resource is kept: a CRD installed since is seen after it.
const k8sOptionalTTL = time.Minute

// k8sAssetCache is the instance's clusters' watches.
type k8sAssetCache struct {
	mu       sync.Mutex
	clusters map[string]*k8sClusterCache // by projects/P/locations/L/clusters/C
	// connect makes a cluster's clients; tests replace it.
	connect func(gke.Access) (dynamic.Interface, discovery.DiscoveryInterface, error)
}

func newK8sAssetCache() *k8sAssetCache {
	return &k8sAssetCache{clusters: map[string]*k8sClusterCache{}, connect: k8sConnect}
}

// k8sClusterCache is one cluster's watches.
type k8sClusterCache struct {
	access    gke.Access
	disc      discovery.DiscoveryInterface
	factory   dynamicinformer.DynamicSharedInformerFactory
	stop      chan struct{}
	mu        sync.Mutex
	informers map[schema.GroupVersionResource]cache.SharedIndexInformer
	optional  map[schema.GroupVersionResource]bool
	optAt     map[schema.GroupVersionResource]time.Time
	used      time.Time
}

// k8sConnect is a cluster's clients, through its endpoint and its client
// certificate (base64 PEM, as the API's masterAuth carries them).
func k8sConnect(a gke.Access) (dynamic.Interface, discovery.DiscoveryInterface, error) {
	dec := func(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }
	ca, err := dec(a.CACert)
	if err != nil {
		return nil, nil, err
	}
	cert, err := dec(a.ClientCert)
	if err != nil {
		return nil, nil, err
	}
	key, err := dec(a.ClientKey)
	if err != nil {
		return nil, nil, err
	}
	cfg := &rest.Config{Host: "https://" + a.Endpoint, Timeout: 15 * time.Second, UserAgent: "cloudburrow-cloudasset",
		TLSClientConfig: rest.TLSClientConfig{CAData: ca, CertData: cert, KeyData: key}, QPS: 20, Burst: 40}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	return dyn, disc, nil
}

// k8sTransform is what a watch keeps of an object: no managedFields
// (UNVERIFIED, re-read 2026-12-02: Google's example record does not show whether
// its data keeps them), and a Secret without its values: data, stringData
// and the last-applied-configuration annotation, which holds them
// (UNVERIFIED, re-read 2026-12-02: Google does not document a Secret's data).
func k8sTransform(obj any) (any, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return obj, nil
	}
	u.SetManagedFields(nil)
	if u.GetKind() == "Secret" && u.GetAPIVersion() == "v1" {
		delete(u.Object, "data")
		delete(u.Object, "stringData")
		if a := u.GetAnnotations(); a != nil {
			delete(a, "kubectl.kubernetes.io/last-applied-configuration")
			if len(a) == 0 {
				a = nil
			}
			u.SetAnnotations(a)
		}
	}
	return u, nil
}

// cluster is the watches of a running cluster, made for access.
func (c *k8sAssetCache) cluster(rel string, a gke.Access) (*k8sClusterCache, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cc, ok := c.clusters[rel]; ok {
		if cc.access == a {
			return cc, nil
		}
		// The cluster was made again, or its credentials rotated.
		close(cc.stop)
		delete(c.clusters, rel)
	}
	dyn, disc, err := c.connect(a)
	if err != nil {
		return nil, err
	}
	cc := &k8sClusterCache{access: a, disc: disc, stop: make(chan struct{}),
		factory:   dynamicinformer.NewDynamicSharedInformerFactory(dyn, 0),
		informers: map[schema.GroupVersionResource]cache.SharedIndexInformer{},
		optional:  map[schema.GroupVersionResource]bool{}, optAt: map[schema.GroupVersionResource]time.Time{}, used: time.Now()}
	c.clusters[rel] = cc
	return cc, nil
}

// existing is a cluster's watches, if it has them.
func (c *k8sAssetCache) existing(rel string) *k8sClusterCache {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clusters[rel]
}

// drop stops a cluster's watches.
func (c *k8sAssetCache) drop(rel string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cc, ok := c.clusters[rel]; ok {
		close(cc.stop)
		delete(c.clusters, rel)
	}
}

// retain stops the watches of a project's clusters not in live, and of
// any cluster not read for k8sIdle.
func (c *k8sAssetCache) retain(project string, live map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := "projects/" + project + "/"
	for rel, cc := range c.clusters {
		cc.mu.Lock()
		idle := time.Since(cc.used) > k8sIdle
		cc.mu.Unlock()
		if idle || (strings.HasPrefix(rel, prefix) && !live[rel]) {
			close(cc.stop)
			delete(c.clusters, rel)
		}
	}
}

// serves is whether the cluster serves an optional resource.
func (cc *k8sClusterCache) servesLocked(k k8sKind) bool {
	if !k.Optional {
		return true
	}
	gvr := k.gvr()
	if at, ok := cc.optAt[gvr]; ok && time.Since(at) < k8sOptionalTTL {
		return cc.optional[gvr]
	}
	served := false
	if l, err := cc.disc.ServerResourcesForGroupVersion(gvr.GroupVersion().String()); err == nil {
		for _, r := range l.APIResources {
			if r.Name == gvr.Resource {
				served = true
				break
			}
		}
	}
	cc.optional[gvr], cc.optAt[gvr] = served, time.Now()
	return served
}

// objects are the cluster's objects of kinds, from its watches, starting
// those it does not run yet; start is false for a cluster that is not
// running, whose watches only the running ones answer. An object is
// shared with the watch: it is never changed.
func (cc *k8sClusterCache) objects(ctx context.Context, kinds []k8sKind, start bool) (map[schema.GroupVersionResource][]*unstructured.Unstructured, error) {
	cc.mu.Lock()
	cc.used = time.Now()
	var wait []cache.InformerSynced
	infs := map[schema.GroupVersionResource]cache.SharedIndexInformer{}
	started := false
	for _, k := range kinds {
		gvr := k.gvr()
		if _, done := infs[gvr]; done {
			continue
		}
		inf, ok := cc.informers[gvr]
		if !ok {
			if !start {
				cc.mu.Unlock()
				return nil, fmt.Errorf("the cluster is not running: its %s are not watched", gvr.Resource)
			}
			if !cc.servesLocked(k) {
				continue
			}
			inf = cc.factory.ForResource(gvr).Informer()
			_ = inf.SetTransform(k8sTransform)
			// A cluster being deleted refuses its watches until its
			// cluster's watches stop: retried quietly.
			_ = inf.SetWatchErrorHandler(func(*cache.Reflector, error) {})
			cc.informers[gvr] = inf
			started = true
		}
		infs[gvr] = inf
		wait = append(wait, inf.HasSynced)
	}
	if started {
		cc.factory.Start(cc.stop)
	}
	stop := cc.stop
	cc.mu.Unlock()
	sctx, cancel := context.WithTimeout(ctx, k8sSyncTimeout)
	defer cancel()
	done := make(chan struct{})
	go func() {
		select {
		case <-sctx.Done():
		case <-stop:
		}
		close(done)
	}()
	if !cache.WaitForCacheSync(done, wait...) {
		return nil, errors.New("the cluster's Kubernetes API did not list its objects in time")
	}
	out := map[schema.GroupVersionResource][]*unstructured.Unstructured{}
	for gvr, inf := range infs {
		for _, o := range inf.GetStore().List() {
			if u, ok := o.(*unstructured.Unstructured); ok {
				out[gvr] = append(out[gvr], u)
			}
		}
	}
	return out, nil
}

// k8sCluster is a cluster as the Kubernetes source reads it.
type k8sCluster struct {
	rel, full, project, location string
	// running is whether its watches may start; live whether its objects
	// exist (a running or reconciling cluster's).
	running, live bool
}

func k8sClusterOf(project string, c *containerpb.Cluster) k8sCluster {
	rel := "projects/" + project + "/locations/" + c.GetLocation() + "/clusters/" + c.GetName()
	st := c.GetStatus()
	return k8sCluster{rel: rel, full: "//container.googleapis.com/" + rel, project: project, location: c.GetLocation(),
		running: st == containerpb.Cluster_RUNNING,
		live:    st == containerpb.Cluster_RUNNING || st == containerpb.Cluster_RECONCILING || st == containerpb.Cluster_DEGRADED}
}

// read is a cluster's objects of the types: from running watches, or
// started ones for a running cluster. A reconciling cluster (an upgrade, a
// resize) keeps the objects its watches hold.
func (c *k8sAssetCache) read(ctx context.Context, api *gke.Server, cl k8sCluster, types []string) (map[string][]*unstructured.Unstructured, error) {
	var kinds []k8sKind
	for _, t := range types {
		if k, ok := k8sKindOf(t); ok {
			kinds = append(kinds, k)
		}
	}
	var cc *k8sClusterCache
	if cl.running {
		a, ok := api.ClusterAccess(cl.rel)
		if !ok {
			return nil, errors.New("the cluster's Kubernetes API is not reachable yet")
		}
		var err error
		if cc, err = c.cluster(cl.rel, a); err != nil {
			return nil, err
		}
	} else if cc = c.existing(cl.rel); cc == nil {
		return nil, errors.New("the cluster is not running")
	}
	byGVR, err := cc.objects(ctx, kinds, cl.running)
	if err != nil {
		return nil, err
	}
	out := map[string][]*unstructured.Unstructured{}
	for _, k := range kinds {
		out[k.Type] = byGVR[k.gvr()]
	}
	return out, nil
}

// k8sName is an object's full resource name.
func k8sName(clusterFull string, k k8sKind, namespace, name string) string {
	if k.Namespaced {
		return clusterFull + "/k8s/namespaces/" + namespace + "/" + k.Path + "/" + name
	}
	return clusterFull + "/k8s/" + k.Path + "/" + name
}

func k8sNamespaceName(clusterFull, ns string) string { return clusterFull + "/k8s/namespaces/" + ns }

// k8sResource is an object as an asset.
func k8sResource(cl k8sCluster, k k8sKind, u *unstructured.Unstructured) assetinv.Resource {
	data := runtime.DeepCopyJSON(u.Object)
	data["apiVersion"] = schema.GroupVersion{Group: k.Group, Version: k.Version}.String()
	data["kind"] = k.Kind
	r := assetinv.Resource{Name: k8sName(cl.full, k, u.GetNamespace(), u.GetName()), AssetType: k.Type, Project: cl.project,
		// UNVERIFIED (re-read 2026-12-02): Google's example record shows no
		// location; a Kubernetes object's is its cluster's here.
		Location: cl.location, Data: data, Version: k.Version, DiscoveryName: k.Disc, DiscoveryURI: k8sDiscoveryURI,
		Parent: cl.full, ParentType: "container.googleapis.com/Cluster"}
	if k.Namespaced {
		r.Parent, r.ParentType = k8sNamespaceName(cl.full, u.GetNamespace()), "k8s.io/Namespace"
	}
	return r
}

// k8sAssets are the project's clusters' Kubernetes objects of the types
// want keeps, with their relationships.
func (d assetDeps) k8sAssets(ctx context.Context, project string, want func(string) bool) ([]assetinv.Resource, error) {
	api := d.gke.API()
	if api == nil || d.k8s == nil {
		return nil, nil
	}
	var types []string
	need := map[string]bool{}
	for _, t := range k8sAssetTypes() {
		if want != nil && !want(t) {
			continue
		}
		types = append(types, t)
		need[t] = true
		for _, n := range k8sNeeds[t] {
			need[n] = true
		}
		if t == k8sExtensionsIngress.Type {
			need["networking.k8s.io/Ingress"] = true
		}
	}
	if len(types) == 0 {
		return nil, nil
	}
	resp, err := api.ListClusters(ctx, &containerpb.ListClustersRequest{Parent: "projects/" + project + "/locations/-"})
	if err != nil {
		return nil, err
	}
	var needed []string
	for t := range need {
		needed = append(needed, t)
	}
	sort.Strings(needed)
	var out []assetinv.Resource
	var errs []error
	live := map[string]bool{}
	for _, c := range resp.GetClusters() {
		cl := k8sClusterOf(project, c)
		if !cl.live {
			continue
		}
		live[cl.rel] = true
		objs, err := d.k8s.read(ctx, api, cl, needed)
		if err != nil {
			errs = append(errs, fmt.Errorf("cluster %s: %w", cl.rel, err))
			continue
		}
		out = append(out, d.k8sClusterAssets(cl, types, objs)...)
	}
	d.k8s.retain(project, live)
	return out, errors.Join(errs...)
}

// k8sClusterAssets are one cluster's objects of types, with their
// relationships, from objs (by asset type).
func (d assetDeps) k8sClusterAssets(cl k8sCluster, types []string, objs map[string][]*unstructured.Unstructured) []assetinv.Resource {
	// A namespace's objects, by relationship, from the types it needs.
	inNS := map[string]map[string][]assetinv.Related{}
	for rel, tt := range k8sFromNamespace {
		target, _ := k8sKindOf(tt[0])
		for _, u := range objs[tt[1]] {
			ns := u.GetNamespace()
			if inNS[ns] == nil {
				inNS[ns] = map[string][]assetinv.Related{}
			}
			inNS[ns][rel] = append(inNS[ns][rel], assetinv.Related{AssetType: target.Type, Name: k8sName(cl.full, target, ns, u.GetName())})
		}
	}
	var out []assetinv.Resource
	for _, t := range types {
		k, _ := k8sKindOf(t)
		src := t
		if t == k8sExtensionsIngress.Type {
			src = "networking.k8s.io/Ingress"
		}
		for _, u := range objs[src] {
			r := k8sResource(cl, k, u)
			rels := map[string][]assetinv.Related{}
			if rel, ok := k8sToCluster[t]; ok {
				rels[rel] = []assetinv.Related{{AssetType: "container.googleapis.com/Cluster", Name: cl.full}}
			}
			if rel, ok := k8sToNamespace[t]; ok {
				rels[rel] = []assetinv.Related{{AssetType: "k8s.io/Namespace", Name: k8sNamespaceName(cl.full, u.GetNamespace())}}
			}
			switch t {
			case "k8s.io/Namespace":
				for rel, xs := range inNS[u.GetName()] {
					sort.Slice(xs, func(i, j int) bool { return xs[i].Name < xs[j].Name })
					rels[rel] = xs
				}
			case "k8s.io/Node":
				if inst := d.k8sNodeInstance(cl, u); inst != "" {
					rels["NODE_TO_COMPUTE_INSTANCE"] = []assetinv.Related{{AssetType: "compute.googleapis.com/Instance", Name: inst}}
				}
			}
			if len(rels) > 0 {
				r.Related = rels
			}
			out = append(out, r)
		}
	}
	return out
}

// k8sNodeInstance is a node's Compute Engine instance's full name: a node
// pool's node's, named by the node's name in its zone, when the Compute
// Engine API holds it (computegkenodes.go), "" otherwise.
func (d assetDeps) k8sNodeInstance(cl k8sCluster, u *unstructured.Unstructured) string {
	l := u.GetLabels()
	zone := l["topology.kubernetes.io/zone"]
	if l["cloud.google.com/gke-nodepool"] == "" || zone == "" || d.compute == nil {
		return ""
	}
	api := d.compute.API()
	if api == nil {
		return ""
	}
	rel := "projects/" + cl.project + "/zones/" + zone + "/instances/" + u.GetName()
	if !api.GKENodeInstance(rel) {
		return ""
	}
	return "//compute.googleapis.com/" + rel
}

// k8sClusterRelated are a cluster's relationships with its Kubernetes
// objects (GKE_CLUSTER_TO_K8S_NODE, ...), read from its watches.
func (d assetDeps) k8sClusterRelated(ctx context.Context, project string, c *containerpb.Cluster) (map[string][]assetinv.Related, error) {
	api := d.gke.API()
	cl := k8sClusterOf(project, c)
	if api == nil || d.k8s == nil || !cl.live {
		return nil, nil
	}
	var types []string
	for _, t := range k8sClusterChildren {
		types = append(types, t)
	}
	sort.Strings(types)
	objs, err := d.k8s.read(ctx, api, cl, types)
	if err != nil {
		return nil, fmt.Errorf("cluster %s: %w", cl.rel, err)
	}
	out := map[string][]assetinv.Related{}
	for rel, t := range k8sClusterChildren {
		k, _ := k8sKindOf(t)
		for _, u := range objs[t] {
			out[rel] = append(out[rel], assetinv.Related{AssetType: t, Name: k8sName(cl.full, k, "", u.GetName())})
		}
		sort.Slice(out[rel], func(i, j int) bool { return out[rel][i].Name < out[rel][j].Name })
	}
	return out, nil
}
