//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// gkeAsset2395Objects are the Kubernetes objects the #2395 tests make in a
// cluster: a namespace with a Service, a Role and RoleBinding, an Ingress,
// a Secret and a Deployment of no replicas, and a ClusterRole and
// ClusterRoleBinding.
const gkeAsset2395Objects = `apiVersion: v1
kind: Namespace
metadata: {name: inv, labels: {team: inv}}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: inv}
spec: {selector: {app: web}, ports: [{port: 80}]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: reader, namespace: inv}
rules: [{apiGroups: [""], resources: [pods], verbs: [get]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: readers, namespace: inv}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: reader}
subjects: [{kind: ServiceAccount, name: default, namespace: inv}]
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: front, namespace: inv}
spec: {defaultBackend: {service: {name: web, port: {number: 80}}}}
---
apiVersion: v1
kind: Secret
metadata: {name: pw, namespace: inv}
stringData: {password: not-in-the-inventory}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: api, namespace: inv}
spec:
  replicas: 0
  selector: {matchLabels: {app: api}}
  template:
    metadata: {labels: {app: api}}
    spec: {containers: [{name: c, image: "busybox:1.36"}]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: inv-viewer}
rules: [{apiGroups: [""], resources: [namespaces], verbs: [get]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: inv-viewers}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: inv-viewer}
subjects: [{kind: ServiceAccount, name: default, namespace: inv}]
`

// relatedTo are an asset's related assets of a relationship type, from
// ListAssets' RELATIONSHIP records.
func relatedTo(rels []*assetpb.Asset, name, rel string) []string {
	var out []string
	for _, a := range rels {
		if a.GetName() == name && a.GetRelatedAsset().GetRelationshipType() == rel {
			out = append(out, a.GetRelatedAsset().GetAsset())
		}
	}
	slices.Sort(out)
	return out
}

// TestGKEAsset2395KubernetesObjects (#2395): a Standard cluster's
// Kubernetes objects, made with kubectl through the cluster's own
// endpoint and certificates, are Cloud Asset Inventory assets through the
// official Go client: ListAssets lists them under Google's asset types and
// names, their data the object (a Secret without its values), each in its
// namespace or cluster; the RELATIONSHIP content gives Google's Kubernetes
// relationship types read from the cluster (a namespace's Service, Roles,
// RoleBindings and Ingress, each way; the cluster's namespaces, nodes,
// cluster roles and bindings, each way; a node's Compute Engine instance,
// each way); searchAllResources finds them and carries NODE_TO_CLUSTER,
// NAMESPACE_TO_CLUSTER and NODE_TO_COMPUTE_INSTANCE but never a Secret;
// and batchGetAssetsHistory ends a deleted object's window.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
// covers: google.cloud.asset.v1.AssetService/BatchGetAssetsHistory
func TestGKEAsset2395KubernetesObjects(t *testing.T) {
	h := New(t)
	// The served instance's Resource Manager, which the gke shard exports
	// as LOGGING_RESOURCEMANAGER, so the Resource Manager suite stays in
	// storage (CI run 47374693358: this test skipped in every shard).
	rmEndpoint := shardEndpoint(h, envLoggingResourceManager, EnvResourceManager)
	h.Endpoint(EnvMetadata)
	cg, _ := gkeClients(t, h)
	opts := computeOpts(t, h) // skips without Compute Engine
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	f := newAssetFixture(t, h, rmEndpoint, "a8s-")
	c := assetClient(t, h, rmEndpoint)
	p := f.project
	const zone, region = "us-central1-a", "us-central1"

	// The cluster's network, so its node is a Compute Engine instance.
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close(); _ = subs.Close(); _ = insts.Close() })
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String("a8s-net"), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: "a8s-net"})
	})
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String("a8s-sub"), IpCidrRange: proto.String("10.67.0.0/24"), Network: proto.String("projects/" + p + "/global/networks/a8s-net")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: "a8s-sub"})
	})

	parent := "projects/" + p + "/locations/" + zone
	clusterRel := parent + "/clusters/a8s"
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{Name: "a8s", InitialNodeCount: 1,
		Network: "a8s-net", Subnetwork: "a8s-sub",
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer dcancel()
		if op, err := cg.DeleteCluster(dctx, &containerpb.DeleteClusterRequest{Name: clusterRel}); err == nil {
			gkeWait(t, cg, p, zone, op)
		}
	})
	gkeWait(t, cg, p, zone, op)
	cl, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterRel})
	if err != nil {
		t.Fatalf("GetCluster: %v", err)
	}
	kc := gkeKubeconfig(t, cl)
	if out, err := kubectlRun(kc, gkeAsset2395Objects, 2*time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	nodes := gkeNodes(t, kc, "default-pool")
	if len(nodes) != 1 {
		t.Fatalf("default-pool's nodes = %v", nodes)
	}
	node := nodes[0]

	full := "//container.googleapis.com/" + clusterRel
	ns := full + "/k8s/namespaces/inv"
	nodeName := full + "/k8s/nodes/" + node
	instance := "//compute.googleapis.com/projects/" + p + "/zones/" + zone + "/instances/" + node
	scope := "projects/" + p

	// ListAssets, RESOURCE: Google's types and names.
	k8sTypes := []string{"k8s.io/Namespace", "k8s.io/Node", "k8s.io/Service", "k8s.io/Secret", "k8s.io/Pod",
		"extensions.k8s.io/Ingress", "networking.k8s.io/Ingress", "apps.k8s.io/Deployment",
		"rbac.authorization.k8s.io/Role", "rbac.authorization.k8s.io/RoleBinding",
		"rbac.authorization.k8s.io/ClusterRole", "rbac.authorization.k8s.io/ClusterRoleBinding"}
	res := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: scope, ContentType: assetpb.ContentType_RESOURCE, AssetTypes: k8sTypes})
	for name, typ := range map[string]string{
		ns:                                 "k8s.io/Namespace",
		nodeName:                           "k8s.io/Node",
		ns + "/services/web":               "k8s.io/Service",
		ns + "/secrets/pw":                 "k8s.io/Secret",
		ns + "/extensions/ingresses/front": "extensions.k8s.io/Ingress",
		ns + "/networking.k8s.io/ingresses/front":                               "networking.k8s.io/Ingress",
		ns + "/apps/deployments/api":                                            "apps.k8s.io/Deployment",
		ns + "/rbac.authorization.k8s.io/roles/reader":                          "rbac.authorization.k8s.io/Role",
		ns + "/rbac.authorization.k8s.io/rolebindings/readers":                  "rbac.authorization.k8s.io/RoleBinding",
		full + "/k8s/rbac.authorization.k8s.io/clusterroles/inv-viewer":         "rbac.authorization.k8s.io/ClusterRole",
		full + "/k8s/rbac.authorization.k8s.io/clusterrolebindings/inv-viewers": "rbac.authorization.k8s.io/ClusterRoleBinding",
	} {
		if a := assetNamed(res, name); a == nil || a.GetAssetType() != typ {
			t.Errorf("%s: %v, want a %s", name, a, typ)
		}
	}
	pods := 0
	for _, a := range res {
		if a.GetAssetType() == "k8s.io/Pod" && strings.HasPrefix(a.GetName(), full+"/k8s/namespaces/kube-system/pods/") {
			pods++
		}
	}
	if pods == 0 {
		t.Errorf("no kube-system pod is listed")
	}
	if a := assetNamed(res, ns); a != nil {
		r := a.GetResource()
		md := r.GetData().GetFields()["metadata"].GetStructValue().GetFields()
		if r.GetParent() != full || r.GetVersion() != "v1" || r.GetDiscoveryName() != "io.k8s.api.core.v1.Namespace" ||
			!strings.HasSuffix(r.GetDiscoveryDocumentUri(), "/api/openapi-spec/swagger.json") || r.GetLocation() != zone ||
			md["name"].GetStringValue() != "inv" || md["labels"].GetStructValue().GetFields()["team"].GetStringValue() != "inv" ||
			md["uid"].GetStringValue() == "" || r.GetData().GetFields()["kind"].GetStringValue() != "Namespace" {
			t.Errorf("the namespace's resource = %v", r)
		}
		if !slices.Contains(a.GetAncestors(), f.folder) {
			t.Errorf("the namespace's ancestors = %v, want %s among them", a.GetAncestors(), f.folder)
		}
	}
	if a := assetNamed(res, ns+"/secrets/pw"); a != nil {
		if _, has := a.GetResource().GetData().GetFields()["data"]; has || strings.Contains(a.GetResource().GetData().String(), "not-in-the-inventory") {
			t.Errorf("the Secret's asset holds its value: %v", a.GetResource().GetData())
		}
		if a.GetResource().GetParent() != ns {
			t.Errorf("the Secret's parent = %s", a.GetResource().GetParent())
		}
	}
	if a := assetNamed(res, ns+"/apps/deployments/api"); a != nil &&
		(a.GetResource().GetDiscoveryName() != "io.k8s.api.apps.v1.Deployment" || a.GetResource().GetData().GetFields()["apiVersion"].GetStringValue() != "apps/v1") {
		t.Errorf("the Deployment's resource = %v", a.GetResource())
	}

	// RELATIONSHIP: every Kubernetes relationship type the objects have,
	// each way. A node's instance takes a few seconds to join its network,
	// and one listing reads Compute Engine's instances before the
	// cluster's nodes: the listing that first has the node's
	// NODE_TO_COMPUTE_INSTANCE can lack the instance's
	// COMPUTE_INSTANCE_TO_K8S_NODE (main run 49184785455), as Cloud Asset
	// Inventory's own relationships are eventually consistent. Wait for
	// both ways.
	var rels []*assetpb.Asset
	deadline := time.Now().Add(90 * time.Second)
	for {
		rels = listAssets(t, c, &assetpb.ListAssetsRequest{Parent: scope, ContentType: assetpb.ContentType_RELATIONSHIP,
			AssetTypes: []string{"k8s.io/Namespace", "k8s.io/Node", "k8s.io/Service", "extensions.k8s.io/Ingress",
				"rbac.authorization.k8s.io/.*", "container.googleapis.com/Cluster", "compute.googleapis.com/Instance"}})
		if (len(relatedTo(rels, nodeName, "NODE_TO_COMPUTE_INSTANCE")) > 0 && len(relatedTo(rels, instance, "COMPUTE_INSTANCE_TO_K8S_NODE")) > 0) ||
			time.Now().After(deadline) {
			break
		}
		time.Sleep(3 * time.Second)
	}
	for _, w := range []struct{ name, rel, want string }{
		{ns, "NAMESPACE_TO_CLUSTER", full},
		{ns, "K8S_NAMESPACE_TO_SERVICE", ns + "/services/web"},
		{ns, "K8S_NAMESPACE_TO_EXTENSIONS_INGRESS", ns + "/extensions/ingresses/front"},
		{ns, "K8S_NAMESPACE_TO_AUTHORIZATION_RBAC_ROLE", ns + "/rbac.authorization.k8s.io/roles/reader"},
		{ns, "K8S_NAMESPACE_TO_AUTHORIZATION_RBAC_ROLE_BINDING", ns + "/rbac.authorization.k8s.io/rolebindings/readers"},
		{ns + "/services/web", "K8S_SERVICE_TO_NAMESPACE", ns},
		{ns + "/extensions/ingresses/front", "K8S_EXTENSIONS_INGRESS_TO_NAMESPACE", ns},
		{ns + "/rbac.authorization.k8s.io/roles/reader", "K8S_AUTHORIZATION_RBAC_ROLE_TO_NAMESPACE", ns},
		{ns + "/rbac.authorization.k8s.io/rolebindings/readers", "K8S_AUTHORIZATION_RBAC_ROLE_BINDING_TO_NAMESPACE", ns},
		{full + "/k8s/rbac.authorization.k8s.io/clusterroles/inv-viewer", "K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_TO_GKE_CLUSTER", full},
		{full + "/k8s/rbac.authorization.k8s.io/clusterrolebindings/inv-viewers", "K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_BINDING_TO_GKE_CLUSTER", full},
		{nodeName, "NODE_TO_CLUSTER", full},
		{nodeName, "NODE_TO_COMPUTE_INSTANCE", instance},
		{instance, "COMPUTE_INSTANCE_TO_K8S_NODE", nodeName},
		{full, "GKE_CLUSTER_TO_K8S_NAMESPACE", ns},
		{full, "GKE_CLUSTER_TO_K8S_NODE", nodeName},
		{full, "GKE_CLUSTER_TO_K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE", full + "/k8s/rbac.authorization.k8s.io/clusterroles/inv-viewer"},
		{full, "GKE_CLUSTER_TO_K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE_BINDING", full + "/k8s/rbac.authorization.k8s.io/clusterrolebindings/inv-viewers"},
	} {
		if got := relatedTo(rels, w.name, w.rel); !slices.Contains(got, w.want) {
			t.Errorf("%s %s = %v, want %s among them", w.name, w.rel, got, w.want)
		}
	}
	// One relationship type, as the request names it.
	only := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: scope, ContentType: assetpb.ContentType_RELATIONSHIP,
		AssetTypes: []string{"k8s.io/Namespace"}, RelationshipTypes: []string{"K8S_NAMESPACE_TO_SERVICE"}})
	for _, a := range only {
		if a.GetRelatedAsset().GetRelationshipType() != "K8S_NAMESPACE_TO_SERVICE" {
			t.Errorf("relationshipTypes K8S_NAMESPACE_TO_SERVICE listed %v", a)
		}
	}
	if got := relatedTo(only, ns, "K8S_NAMESPACE_TO_SERVICE"); !slices.Equal(got, []string{ns + "/services/web"}) {
		t.Errorf("K8S_NAMESPACE_TO_SERVICE alone = %v", got)
	}
	// A relationship type the asset types do not start is refused.
	if _, err := c.ListAssets(ctx, &assetpb.ListAssetsRequest{Parent: scope, ContentType: assetpb.ContentType_RELATIONSHIP,
		AssetTypes: []string{"k8s.io/Pod"}, RelationshipTypes: []string{"NODE_TO_CLUSTER"}}).Next(); !isCode(err, 400) {
		t.Errorf("k8s.io/Pod with NODE_TO_CLUSTER: %v; want INVALID_ARGUMENT", err)
	}

	// searchAllResources: the search's three relationship types.
	mask := &fieldmaskpb.FieldMask{Paths: []string{"name", "asset_type", "parent_full_resource_name", "relationships"}}
	found := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: scope, AssetTypes: []string{"k8s.io/Node"},
		Query: "relationships:NODE_TO_COMPUTE_INSTANCE", ReadMask: mask})
	if len(found) != 1 || found[0].GetName() != nodeName || found[0].GetParentFullResourceName() != full {
		t.Fatalf("relationships:NODE_TO_COMPUTE_INSTANCE = %v", found)
	}
	r := found[0].GetRelationships()
	if got := r["NODE_TO_CLUSTER"].GetRelatedResources(); len(got) != 1 || got[0].GetFullResourceName() != full {
		t.Errorf("the node's NODE_TO_CLUSTER = %v", got)
	}
	if got := r["NODE_TO_COMPUTE_INSTANCE"].GetRelatedResources(); len(got) != 1 || got[0].GetFullResourceName() != instance ||
		got[0].GetAssetType() != "compute.googleapis.com/Instance" {
		t.Errorf("the node's NODE_TO_COMPUTE_INSTANCE = %v", got)
	}
	found = searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: scope, AssetTypes: []string{"k8s.io/Namespace"},
		Query: "name:inv AND labels.team:inv", ReadMask: mask})
	if len(found) != 1 || found[0].GetName() != ns {
		t.Fatalf("namespace search = %v", found)
	}
	if got := found[0].GetRelationships(); len(got) != 1 || len(got["NAMESPACE_TO_CLUSTER"].GetRelatedResources()) != 1 {
		t.Errorf("the namespace's search relationships = %v, want NAMESPACE_TO_CLUSTER alone", got)
	}
	if found := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: scope, Query: "relationships.NAMESPACE_TO_CLUSTER:a8s"}); len(found) == 0 {
		t.Errorf("relationships.NAMESPACE_TO_CLUSTER:a8s found nothing")
	}
	for _, x := range searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: scope, Query: "name:pw"}) {
		if x.GetAssetType() == "k8s.io/Secret" {
			t.Errorf("the search found a Secret: %v", x)
		}
	}

	// The history: a deleted namespace's window ends.
	start := time.Now().Add(-time.Minute)
	if out, err := kubectlRun(kc, "apiVersion: v1\nkind: Namespace\nmetadata: {name: inv-gone}\n", time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	gone := full + "/k8s/namespaces/inv-gone"
	waitListed := func(want bool) {
		t.Helper()
		end := time.Now().Add(time.Minute)
		for {
			got := assetNamed(listAssets(t, c, &assetpb.ListAssetsRequest{Parent: scope, AssetTypes: []string{"k8s.io/Namespace"}}), gone) != nil
			if got == want {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("%s listed = %v, want %v", gone, got, want)
			}
			time.Sleep(2 * time.Second)
		}
	}
	waitListed(true)
	if out, err := kubectlRun(kc, "", 2*time.Minute, "delete", "namespace", "inv-gone", "--wait=true"); err != nil {
		t.Fatalf("kubectl delete: %v\n%s", err, out)
	}
	waitListed(false)
	hist, err := c.BatchGetAssetsHistory(ctx, &assetpb.BatchGetAssetsHistoryRequest{Parent: scope, AssetNames: []string{gone},
		ContentType: assetpb.ContentType_RESOURCE, ReadTimeWindow: &assetpb.TimeWindow{StartTime: timestamppb.New(start)}})
	if err != nil {
		t.Fatalf("BatchGetAssetsHistory: %v", err)
	}
	as := hist.GetAssets()
	if len(as) < 2 || as[0].GetDeleted() || !as[len(as)-1].GetDeleted() || as[0].GetAsset().GetResource().GetData() == nil {
		t.Errorf("the deleted namespace's history = %v", as)
	}
	t.Logf("%d Kubernetes assets, %d relationship records", len(res), len(rels))
}

// TestGcloudContainerAsset2395 (#2395): gcloud asset list, list
// --content-type=relationship, search-all-resources with the
// relationships read mask, and get-history, on an Autopilot cluster's
// Kubernetes objects.
func TestGcloudContainerAsset2395(t *testing.T) {
	h := New(t)
	// The served instance's Resource Manager, which the gke shard exports
	// as LOGGING_RESOURCEMANAGER, so the Resource Manager suite stays in
	// storage (CI run 47374693358: this test skipped in every shard).
	shardEndpoint(h, envLoggingResourceManager, EnvResourceManager)
	cm, _ := gkeClients(t, h)
	g := newGcloudSession(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	p, region := g.project, "us-central1"
	parent := "projects/" + p + "/locations/" + region
	name := fmt.Sprintf("g8s-%d", time.Now().UnixNano()%1e6)
	clusterRel := parent + "/clusters/" + name
	op, err := cm.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{Name: name,
		Autopilot:  &containerpb.Autopilot{Enabled: true},
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer dcancel()
		if dop, err := cm.DeleteCluster(dctx, &containerpb.DeleteClusterRequest{Name: clusterRel}); err == nil {
			gkeWait(t, cm, p, region, dop)
		}
	})
	gkeWait(t, cm, p, region, op)
	cl, err := cm.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterRel})
	if err != nil {
		t.Fatalf("GetCluster: %v", err)
	}
	kc := gkeKubeconfig(t, cl)
	start := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	if out, err := kubectlRun(kc, "apiVersion: v1\nkind: Namespace\nmetadata: {name: gx}\n---\napiVersion: v1\nkind: Service\n"+
		"metadata: {name: svc, namespace: gx}\nspec: {ports: [{port: 80}]}\n", time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	full := "//container.googleapis.com/" + clusterRel
	ns := full + "/k8s/namespaces/gx"

	out := g.must("asset", "list", "--project="+p, "--asset-types=k8s.io/Namespace,k8s.io/Service", "--content-type=resource", "--format=json")
	var listed []struct {
		Name, AssetType string
		Resource        struct {
			Parent, DiscoveryName string
			Data                  struct{ Kind string }
		}
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("asset list: %v\n%s", err, out)
	}
	var nsOK, svcOK bool
	for _, a := range listed {
		switch a.Name {
		case ns:
			nsOK = a.AssetType == "k8s.io/Namespace" && a.Resource.Parent == full && a.Resource.Data.Kind == "Namespace"
		case ns + "/services/svc":
			svcOK = a.AssetType == "k8s.io/Service" && a.Resource.Parent == ns && a.Resource.DiscoveryName == "io.k8s.api.core.v1.Service"
		}
	}
	if !nsOK || !svcOK {
		t.Errorf("asset list: namespace %v, service %v\n%s", nsOK, svcOK, out)
	}
	out = g.must("asset", "list", "--project="+p, "--asset-types=k8s.io/Namespace", "--content-type=relationship",
		"--relationship-types=K8S_NAMESPACE_TO_SERVICE,NAMESPACE_TO_CLUSTER", "--format=json")
	if !strings.Contains(out, `"`+ns+`/services/svc"`) || !strings.Contains(out, `"NAMESPACE_TO_CLUSTER"`) {
		t.Errorf("asset list --content-type=relationship:\n%s", out)
	}
	out = g.must("asset", "search-all-resources", "--scope=projects/"+p, "--asset-types=k8s.io/Namespace",
		"--query=name:gx AND relationships:NAMESPACE_TO_CLUSTER", "--read-mask=name,relationships", "--format=json")
	if !strings.Contains(out, `"`+ns+`"`) || !strings.Contains(out, `"`+full+`"`) {
		t.Errorf("search-all-resources:\n%s", out)
	}
	out = g.must("asset", "get-history", "--project="+p, "--asset-names="+ns, "--content-type=resource", "--start-time="+start, "--format=json")
	if !strings.Contains(out, `"`+ns+`"`) || !strings.Contains(out, `"startTime"`) {
		t.Errorf("get-history:\n%s", out)
	}
}

// TestTerraformContainerAsset2395 (#2395): Terraform's
// google_cloud_asset_search_all_resources finds a google_container_cluster's
// Kubernetes namespaces and nodes, as Google names them.
func TestTerraformContainerAsset2395(t *testing.T) {
	h := New(t)
	// The served instance's Resource Manager, which the gke shard exports
	// as LOGGING_RESOURCEMANAGER, so the Resource Manager suite stays in
	// storage (CI run 47374693358: this test skipped in every shard).
	shardEndpoint(h, envLoggingResourceManager, EnvResourceManager)
	c, _ := gkeClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	// The data source searches at cloudasset.googleapis.com whatever
	// its custom endpoint, as TestTerraformCloudAsset2361SearchNext's.
	m.flags = append(m.flags, "--intercept-hardcoded")
	name := fmt.Sprintf("tf8s-%d", time.Now().UnixNano()%1e6)
	const zone = "us-central1-a"
	clusterRel := "projects/" + m.project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterRel}); err == nil {
			if op, err := c.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: clusterRel}); err == nil {
				gkeWait(t, c, m.project, zone, op)
			}
		}
	})
	m.write(fmt.Sprintf(`
resource "google_container_cluster" "c" {
  project             = %[1]q
  name                = %[2]q
  location            = %[3]q
  initial_node_count  = 1
  deletion_protection = false
}

data "google_cloud_asset_search_all_resources" "ns" {
  scope       = "projects/%[1]s"
  asset_types = ["k8s.io/Namespace"]
  query       = "name:kube-system AND parentFullResourceName:%[2]s"
  depends_on  = [google_container_cluster.c]
}

data "google_cloud_asset_search_all_resources" "nodes" {
  scope       = "projects/%[1]s"
  asset_types = ["k8s.io/Node"]
  query       = "relationships.NODE_TO_CLUSTER:%[2]s"
  depends_on  = [google_container_cluster.c]
}

output "ns" {
  value = [for r in data.google_cloud_asset_search_all_resources.ns.results : r.name]
}

output "nodes" {
  value = [for r in data.google_cloud_asset_search_all_resources.nodes.results : r.name]
}
`, m.project, name, zone))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	full := "//container.googleapis.com/" + clusterRel
	var ns, nodes []string
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "ns")), &ns); err != nil || len(ns) != 1 || ns[0] != full+"/k8s/namespaces/kube-system" {
		t.Errorf("the namespaces found = %v (%v)", ns, err)
	}
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "nodes")), &nodes); err != nil || len(nodes) == 0 {
		t.Errorf("the nodes found = %v (%v)", nodes, err)
	}
	for _, n := range nodes {
		if !strings.HasPrefix(n, full+"/k8s/nodes/") {
			t.Errorf("node %s is not the cluster's", n)
		}
	}
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}
