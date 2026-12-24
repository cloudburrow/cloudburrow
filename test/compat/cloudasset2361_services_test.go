//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	pubsub "cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	run "cloud.google.com/go/run/apiv2"
	"cloud.google.com/go/run/apiv2/runpb"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/proto"
)

// Cloud Asset Inventory (#2361) of Compute Engine, Cloud SQL, Cloud Run
// and Kubernetes Engine, each through its own official client and Cloud
// Asset's; and gcloud asset's and hashicorp/google's Cloud Asset commands
// and resources.

// TestCloudAsset2361ComputeEngine: a project's network, firewall, VM and
// the VM's boot disk are assets of Compute Engine's types, their data the
// API's representation with Google's own links, and the VM and its disk
// are related both ways (COMPUTE_INSTANCE_USE_DISK,
// COMPUTE_DISK_USED_BY_INSTANCE); search finds the VM by its zone and
// gives its machine type and IPs as additionalAttributes.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
func TestCloudAsset2361ComputeEngine(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	h.Endpoint(EnvMetadata)
	// The VM's insert completes once it runs, and a part's first VM also
	// loads the guest image into the cluster: in main CI 46831933133 its
	// SSH tunnel was up 50 s into the test, and with the network and
	// firewall before it h.Context()'s 60 s ran out. As every compat test
	// that boots a VM, a context that a boot fits in.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	f := newAssetFixture(t, h, rmEndpoint, "acp-")
	num := assetProjectNumber(t, h, rmEndpoint, f.project)
	c := assetClient(t, h, rmEndpoint)
	opts := computeOpts(t, h)
	nets, err := compute.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	fws, err := compute.NewFirewallsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	insts, err := compute.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close(); _ = fws.Close(); _ = insts.Close() })
	p, zone, vm := f.project, "us-central1-a", "inv-vm"
	wait := func(op *compute.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{Name: proto.String("inv-net"),
		AutoCreateSubnetworks: proto.Bool(true)}}))
	wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{Name: proto.String("inv-fw"),
		Network: proto.String("global/networks/inv-net"), TargetTags: []string{"web"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
	wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name: proto.String(vm), MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"), Tags: &computepb.Tags{Items: []string{"web"}},
		Labels: map[string]string{"tier": "front"},
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/inv-net")}},
	}}))
	t.Cleanup(func() {
		bg := context.Background()
		if op, err := insts.Delete(bg, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := fws.Delete(bg, &computepb.DeleteFirewallRequest{Project: p, Firewall: "inv-fw"}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := nets.Delete(bg, &computepb.DeleteNetworkRequest{Project: p, Network: "inv-net"}); err == nil {
			_ = op.Wait(bg)
		}
	})
	got, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: vm})
	if err != nil {
		t.Fatal(err)
	}
	bootDisk := got.GetDisks()[0].GetSource()
	bootDisk = bootDisk[strings.Index(bootDisk, "projects/"):]

	parent := "projects/" + p
	all := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_RESOURCE,
		AssetTypes: []string{"compute.googleapis.com.*"}})
	vmName := "//compute.googleapis.com/projects/" + p + "/zones/" + zone + "/instances/" + vm
	for name, typ := range map[string]string{
		"//compute.googleapis.com/projects/" + p + "/global/networks/inv-net": "compute.googleapis.com/Network",
		"//compute.googleapis.com/projects/" + p + "/global/firewalls/inv-fw": "compute.googleapis.com/Firewall",
		vmName:                                 "compute.googleapis.com/Instance",
		"//compute.googleapis.com/" + bootDisk: "compute.googleapis.com/Disk",
	} {
		a := assetNamed(all, name)
		if a == nil || a.GetAssetType() != typ {
			t.Errorf("%s = %v; want a %s", name, a, typ)
			continue
		}
		if a.GetResource().GetDiscoveryName() == "" || a.GetResource().GetParent() != "//cloudresourcemanager.googleapis.com/projects/"+num {
			t.Errorf("%s resource = %v", name, a.GetResource())
		}
	}
	if a := assetNamed(all, vmName); a != nil {
		d := a.GetResource().GetData().GetFields()
		if a.GetResource().GetLocation() != zone || !strings.HasPrefix(d["selfLink"].GetStringValue(), "https://www.googleapis.com/compute/v1/projects/"+p) ||
			d["status"].GetStringValue() == "" {
			t.Errorf("the VM's resource = %v", a.GetResource())
		}
	}
	rels := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_RELATIONSHIP,
		AssetTypes: []string{"compute.googleapis.com/Instance", "compute.googleapis.com/Disk"}})
	var use, usedBy bool
	for _, a := range rels {
		r := a.GetRelatedAsset()
		use = use || (a.GetName() == vmName && r.GetRelationshipType() == "COMPUTE_INSTANCE_USE_DISK" && r.GetAsset() == "//compute.googleapis.com/"+bootDisk)
		usedBy = usedBy || (r.GetRelationshipType() == "COMPUTE_DISK_USED_BY_INSTANCE" && r.GetAsset() == vmName)
	}
	if !use || !usedBy {
		t.Errorf("relationships: instance uses disk %v, disk used by instance %v: %v", use, usedBy, rels)
	}
	res := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: parent, Query: "location:" + zone + " AND labels.tier:front"})
	if len(res) != 1 || res[0].GetName() != vmName || res[0].GetState() == "" ||
		res[0].GetAdditionalAttributes().GetFields()["machineType"].GetStringValue() != "e2-small" || len(res[0].GetNetworkTags()) != 1 {
		t.Errorf("the VM's search result = %v", res)
	}
}

// TestCloudAsset2361CloudSQLAndRun: a Cloud SQL instance made through the
// Admin API is a sqladmin.googleapis.com/Instance asset named
// //cloudsql.googleapis.com/projects/P/instances/I, its data the
// DatabaseInstance, found by its user labels; a Cloud Run service and its revision are
// run.googleapis.com/Service and Revision assets with the service's
// run.invoker binding in IAM_POLICY.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
func TestCloudAsset2361CloudSQLAndRun(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_SQLADMIN", EnvSQLAdmin)
	h.Endpoint(EnvRun)
	h.Endpoint(EnvMetadata)
	// A Cloud SQL instance and a Cloud Run service together: 37-63 s on
	// CI (main run 47623891617, crossservice 23, ran out of Context's
	// minute at CreateService), so give it room like its siblings.
	ctx := h.ContextWithin(3 * time.Minute)
	c := assetClient(t, h, rmEndpoint)

	f := newAssetFixture(t, h, rmEndpoint, "arn-")
	svc := sqlAdminService(t, h)
	sqlName := fmt.Sprintf("inv-pg-%d", time.Now().UnixNano()%1e6)
	sop, err := svc.Instances.Insert(f.project, &sqladmin.DatabaseInstance{Name: sqlName, DatabaseVersion: "POSTGRES_17", Region: "us-central1",
		RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", UserLabels: map[string]string{"db": "inv"}}}).Do()
	if err != nil {
		t.Fatalf("Instances.Insert: %v", err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(f.project, sqlName).Do(); err == nil {
			waitSQLOp(t, svc, f.project, d)
		}
	})
	waitSQLOp(t, svc, f.project, sop)
	inst, err := svc.Instances.Get(f.project, sqlName).Do()
	if err != nil {
		t.Fatal(err)
	}
	sqlAssets := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: "projects/" + f.project, ContentType: assetpb.ContentType_RESOURCE,
		AssetTypes: []string{"sqladmin.googleapis.com/Instance"}})
	if a := assetNamed(sqlAssets, "//cloudsql.googleapis.com/projects/"+f.project+"/instances/"+sqlName); a == nil {
		t.Errorf("no asset for Cloud SQL instance %s in %v", sqlName, sqlAssets)
	} else {
		d := a.GetResource().GetData().GetFields()
		if d["databaseVersion"].GetStringValue() != inst.DatabaseVersion || a.GetResource().GetVersion() != "v1beta4" ||
			a.GetResource().GetDiscoveryName() != "DatabaseInstance" || a.GetResource().GetLocation() != inst.Region {
			t.Errorf("%s resource = %v", sqlName, a.GetResource())
		}
	}
	if r := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: f.folder, Query: "labels.db:inv"}); len(r) != 1 ||
		r[0].GetAssetType() != "sqladmin.googleapis.com/Instance" {
		t.Errorf("labels.db:inv = %v", r)
	}

	rc, err := run.NewServicesClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	loc := "projects/" + f.project + "/locations/us-central1"
	svcName := loc + "/services/inv-svc"
	op, err := rc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: loc, ServiceId: "inv-svc",
		Service: &runpb.Service{Labels: map[string]string{"app": "inv"}, Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{Image: helloDigest}}}}})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = rc.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: svcName}) })
	s, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(bindOn(t, rc.GetIamPolicy, rc.SetIamPolicy, svcName, &iampb.Binding{Role: "roles/run.invoker", Members: []string{"user:" + f.member}}))
	parent := "projects/" + f.project
	all := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_RESOURCE, AssetTypes: []string{"run.googleapis.com.*"}})
	sa := assetNamed(all, "//run.googleapis.com/"+svcName)
	if sa == nil || sa.GetAssetType() != "run.googleapis.com/Service" || sa.GetResource().GetLocation() != "us-central1" ||
		sa.GetResource().GetData().GetFields()["kind"].GetStringValue() != "Service" {
		t.Errorf("the service's asset = %v", sa)
	}
	revName := s.GetLatestCreatedRevision()
	revName = revName[strings.LastIndex(revName, "/")+1:]
	rev := assetNamed(all, "//run.googleapis.com/"+svcName+"/revisions/"+revName)
	if rev == nil || rev.GetAssetType() != "run.googleapis.com/Revision" {
		t.Errorf("the revision %s's asset = %v in %v", s.GetLatestCreatedRevision(), rev, all)
	}
	pols := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_IAM_POLICY, AssetTypes: []string{"run.googleapis.com/Service"}})
	if p := assetNamed(pols, "//run.googleapis.com/"+svcName); p == nil || len(p.GetIamPolicy().GetBindings()) == 0 {
		t.Errorf("the service's policy = %v", p)
	}
	if r := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: parent, Query: "labels.app=inv"}); len(r) != 1 || r[0].GetAssetType() != "run.googleapis.com/Service" {
		t.Errorf("labels.app=inv = %v", r)
	}
}

// TestCloudAsset2361KubernetesEngine: a standard cluster and its default
// node pool are container.googleapis.com/Cluster and NodePool assets with
// the cluster's resource labels, related both ways (GKE_CLUSTER_TO_NODE_POOL,
// GKE_NODE_POOL_TO_CLUSTER).
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
func TestCloudAsset2361KubernetesEngine(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_GKE", EnvGKE)
	h.Endpoint(EnvMetadata)
	// The cluster's creation alone may take gkeWait's 6 minutes, as a
	// zonal cluster's does at Google; the calls after it need the rest.
	// h.Context's minute ran out at the first call after a 1m0s creation
	// (main run 47239808392, crossservice 21/22).
	ctx := h.ContextWithin(8 * time.Minute)
	f := newAssetFixture(t, h, rmEndpoint, "agk-")
	c := assetClient(t, h, rmEndpoint)
	g, _ := gkeClients(t, h)
	zone := "us-central1-a"
	parent := "projects/" + f.project + "/locations/" + zone
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: "inv-gke", InitialNodeCount: 1, ResourceLabels: map[string]string{"team": "inv"}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	clusterName := parent + "/clusters/inv-gke"
	t.Cleanup(func() {
		dctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if dop, err := g.DeleteCluster(dctx, &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
			gkeWait(t, g, f.project, zone, dop)
		}
	})
	gkeWait(t, g, f.project, zone, op)
	cl, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil || len(cl.GetNodePools()) == 0 {
		t.Fatalf("GetCluster: %v %v", cl, err)
	}
	full := "//container.googleapis.com/" + clusterName
	poolFull := full + "/nodePools/" + cl.GetNodePools()[0].GetName()
	all := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: "projects/" + f.project, ContentType: assetpb.ContentType_RESOURCE,
		AssetTypes: []string{"container.googleapis.com.*"}})
	if a := assetNamed(all, full); a == nil || a.GetAssetType() != "container.googleapis.com/Cluster" || a.GetResource().GetLocation() != zone ||
		a.GetResource().GetData().GetFields()["resourceLabels"].GetStructValue().GetFields()["team"].GetStringValue() != "inv" {
		t.Errorf("the cluster's asset = %v", a)
	}
	if a := assetNamed(all, poolFull); a == nil || a.GetAssetType() != "container.googleapis.com/NodePool" || a.GetResource().GetParent() != full {
		t.Errorf("the node pool's asset = %v", a)
	}
	rels := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: "projects/" + f.project, ContentType: assetpb.ContentType_RELATIONSHIP,
		RelationshipTypes: []string{"GKE_CLUSTER_TO_NODE_POOL", "GKE_NODE_POOL_TO_CLUSTER"}})
	var down, up bool
	for _, a := range rels {
		down = down || (a.GetName() == full && a.GetRelatedAsset().GetAsset() == poolFull)
		up = up || (a.GetName() == poolFull && a.GetRelatedAsset().GetAsset() == full)
	}
	if !down || !up {
		t.Errorf("relationships = %v", rels)
	}
	if r := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: f.folder, Query: "labels.team:inv"}); len(r) != 1 || r[0].GetName() != full {
		t.Errorf("labels.team:inv = %v", r)
	}
}

// TestGcloudAsset2361: gcloud asset list, search-all-resources,
// search-all-iam-policies, get-history and feeds create, list, describe,
// update and delete, through gcloud-setup's cloudasset override.
func TestGcloudAsset2361(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	psEndpoint := h.Endpoint(EnvPubSub)
	h.Endpoint(EnvMetadata)
	f := newAssetFixture(t, h, rmEndpoint, "agi-")
	g := newGcloudSession(t, h)
	saFull := "//iam.googleapis.com/projects/" + f.project + "/serviceAccounts/" + f.sa

	out := g.must("asset", "list", "--project="+f.project, "--content-type=resource", "--asset-types=iam.googleapis.com/ServiceAccount", "--format=json")
	if !strings.Contains(out, `"name": "`+saFull+`"`) || !strings.Contains(out, `"discoveryName": "ServiceAccount"`) {
		t.Errorf("asset list = %s", out)
	}
	out = g.must("asset", "search-all-resources", "--scope=projects/"+f.project, "--query=name:asa*", "--format=json")
	if !strings.Contains(out, saFull) {
		t.Errorf("search-all-resources = %s", out)
	}
	out = g.must("asset", "search-all-iam-policies", "--scope=projects/"+f.project, "--query=policy:carol", "--format=json")
	if !strings.Contains(out, "roles/secretmanager.admin") || strings.Contains(out, "roles/viewer") {
		t.Errorf("search-all-iam-policies = %s", out)
	}
	out = g.must("asset", "get-history", "--project="+f.project, "--asset-names="+saFull, "--content-type=resource",
		"--start-time="+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "--format=json")
	if !strings.Contains(out, saFull) || !strings.Contains(out, `"window"`) {
		t.Errorf("get-history = %s", out)
	}

	t.Setenv("PUBSUB_EMULATOR_HOST", psEndpoint)
	ps, err := pubsub.NewClient(h.Context(), f.project, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	topic := "projects/" + f.project + "/topics/gcloud-feed"
	if _, err := ps.TopicAdminClient.CreateTopic(h.Context(), &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ps.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: topic})
	})
	g.must("asset", "feeds", "create", "gfeed", "--project="+f.project, "--asset-types=iam.googleapis.com/ServiceAccount",
		"--content-type=resource", "--pubsub-topic="+topic, "--condition-expression=!temporal_asset.deleted", "--condition-title=live")
	t.Cleanup(func() { _, _ = g.run(nil, "asset", "feeds", "delete", "gfeed", "--project="+f.project) })
	if out := g.must("asset", "feeds", "list", "--project="+f.project, "--format=json"); !strings.Contains(out, "/feeds/gfeed") {
		t.Errorf("feeds list = %s", out)
	}
	g.must("asset", "feeds", "update", "gfeed", "--project="+f.project, "--add-asset-types=iam.googleapis.com/Role")
	out = g.must("asset", "feeds", "describe", "gfeed", "--project="+f.project, "--format=json")
	var fd struct {
		AssetTypes []string
		Condition  struct{ Expression, Title string }
	}
	if err := json.Unmarshal([]byte(out), &fd); err != nil || len(fd.AssetTypes) != 2 || fd.Condition.Title != "live" {
		t.Errorf("feeds describe = %s (%v)", out, err)
	}
	g.must("asset", "feeds", "delete", "gfeed", "--project="+f.project)
	if _, err := g.run(nil, "asset", "feeds", "describe", "gfeed", "--project="+f.project); err == nil {
		t.Errorf("feeds describe after delete succeeded")
	}
}

// TestTerraformCloudAsset2361: hashicorp/google's
// google_cloud_asset_project_feed, _folder_feed and _organization_feed
// apply, plan clean, update in place, import and destroy; and the data
// source google_cloud_asset_search_all_resources, whose URL the provider
// hard-codes, reads the project's resources through
// cloudburrow terraform --intercept-hardcoded.
func TestTerraformCloudAsset2361(t *testing.T) {
	h := New(t)
	rmEndpoint := shardEndpoint(h, "CLOUDBURROW_TEST_RUN_RESOURCEMANAGER", EnvResourceManager)
	h.Endpoint(EnvPubSub)
	h.Endpoint(EnvMetadata)
	f := newAssetFixture(t, h, rmEndpoint, "atf-")
	c := assetClient(t, h, rmEndpoint)
	folderID := strings.TrimPrefix(f.folder, "folders/")
	feedID := "tf-" + strings.ToLower(f.project)
	if len(feedID) > 60 {
		feedID = feedID[:60]
	}
	m := newTFModule(t)
	m.flags = append(m.flags, "--intercept-hardcoded")
	module := func(types string) string {
		return fmt.Sprintf(`
resource "google_pubsub_topic" "out" {
  project = %[1]q
  name    = "tf-feed-out"
}

resource "google_cloud_asset_project_feed" "p" {
  project         = %[1]q
  billing_project = %[1]q
  feed_id         = %[3]q
  content_type    = "RESOURCE"
  asset_types     = [%[4]s]
  feed_output_config {
    pubsub_destination {
      topic = google_pubsub_topic.out.id
    }
  }
  condition {
    expression  = "!temporal_asset.deleted"
    title       = "created"
    description = "only live assets"
  }
}

resource "google_cloud_asset_folder_feed" "f" {
  folder          = %[2]q
  billing_project = %[1]q
  feed_id         = %[3]q
  content_type    = "IAM_POLICY"
  asset_types     = ["cloudresourcemanager.googleapis.com/Project"]
  feed_output_config {
    pubsub_destination {
      topic = google_pubsub_topic.out.id
    }
  }
}

resource "google_cloud_asset_organization_feed" "o" {
  org_id          = "100000000001"
  billing_project = %[1]q
  feed_id         = %[3]q
  asset_names     = ["//cloudresourcemanager.googleapis.com/projects/%[1]s"]
  content_type    = "RESOURCE"
  feed_output_config {
    pubsub_destination {
      topic = google_pubsub_topic.out.id
    }
  }
}

data "google_cloud_asset_search_all_resources" "sas" {
  scope       = "projects/%[1]s"
  query       = "name:asa*"
  asset_types = ["iam.googleapis.com/ServiceAccount"]
}

output "found" {
  value = [for r in data.google_cloud_asset_search_all_resources.sas.results : r.name]
}
`, f.project, folderID, feedID, types)
	}
	m.write(module(`"pubsub.googleapis.com/Topic"`))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	num := assetProjectNumber(t, h, rmEndpoint, f.project)
	pf, err := c.GetFeed(h.Context(), &assetpb.GetFeedRequest{Name: "projects/" + num + "/feeds/" + feedID})
	if err != nil || pf.GetCondition().GetTitle() != "created" || pf.GetFeedOutputConfig().GetPubsubDestination().GetTopic() != "projects/"+f.project+"/topics/tf-feed-out" {
		t.Fatalf("the project feed = %v, %v", pf, err)
	}
	if ff, err := c.GetFeed(h.Context(), &assetpb.GetFeedRequest{Name: f.folder + "/feeds/" + feedID}); err != nil || ff.GetContentType() != assetpb.ContentType_IAM_POLICY {
		t.Errorf("the folder feed = %v, %v", ff, err)
	}
	if _, err := c.GetFeed(h.Context(), &assetpb.GetFeedRequest{Name: "organizations/100000000001/feeds/" + feedID}); err != nil {
		t.Errorf("the organization feed: %v", err)
	}
	var found []string
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "found")), &found); err != nil || len(found) != 1 ||
		found[0] != "//iam.googleapis.com/projects/"+f.project+"/serviceAccounts/"+f.sa {
		t.Errorf("the data source found %v (%v)", found, err)
	}
	m.planClean()
	m.write(module(`"pubsub.googleapis.com/Topic", "pubsub.googleapis.com/Subscription"`))
	m.apply()
	if pf, err := c.GetFeed(h.Context(), &assetpb.GetFeedRequest{Name: "projects/" + num + "/feeds/" + feedID}); err != nil || len(pf.GetAssetTypes()) != 2 {
		t.Errorf("after the update: %v, %v", pf, err)
	}
	m.planClean()
	// billing_project and feed_id are what the provider's acceptance test
	// ignores (8.12.0); project too here: the name has the project's
	// number, so an import takes the provider's default project, which the
	// acceptance test's resource uses and this module's does not.
	m.importVerify("google_cloud_asset_project_feed.p", "projects/"+num+"/feeds/"+feedID, "billing_project", "feed_id", "project")
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	for _, n := range []string{"projects/" + num, f.folder, "organizations/100000000001"} {
		if _, err := c.GetFeed(h.Context(), &assetpb.GetFeedRequest{Name: n + "/feeds/" + feedID}); !isCode(err, 404) {
			t.Errorf("%s's feed after destroy: %v", n, err)
		}
	}
}
