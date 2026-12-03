//go:build compat

package compat

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/storage"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestCloudAsset2361ComputeRelationships (#2361): Google's Compute Engine
// relationship types read from real state, each made through the official
// Compute client: a VM in an unmanaged instance group and a target pool
// (INSTANCE_TO_INSTANCEGROUP, COMPUTE_INSTANCE_IS_IN_TARGET_POOL and their
// reverses), its boot disk's image (COMPUTE_DISK_BOOTED_FROM_IMAGE), and
// a backend bucket on a Cloud Storage bucket behind a URL map and a
// target HTTP proxy (each way, and STORAGE_BUCKET_TO_COMPUTE_BACKEND_BUCKET
// on the bucket); ListAssets' RELATIONSHIP content gives them, and the
// resource search returns and matches only the search's relationship
// types.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
func TestCloudAsset2361ComputeRelationships(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvMetadata)
	// A VM's boot, as TestCloudAsset2361ComputeEngine's.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	f := newAssetFixture(t, h, rmEndpoint, "arl-")
	c := assetClient(t, h, rmEndpoint)
	opts := computeOpts(t, h)
	p, zone, region := f.project, "us-central1-a", "us-central1"
	nets, _ := compute.NewNetworksRESTClient(ctx, opts...)
	insts, _ := compute.NewInstancesRESTClient(ctx, opts...)
	igs, _ := compute.NewInstanceGroupsRESTClient(ctx, opts...)
	tps, _ := compute.NewTargetPoolsRESTClient(ctx, opts...)
	bbs, _ := compute.NewBackendBucketsRESTClient(ctx, opts...)
	ums, _ := compute.NewUrlMapsRESTClient(ctx, opts...)
	thps, err := compute.NewTargetHttpProxiesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = nets.Close()
		_ = insts.Close()
		_ = igs.Close()
		_ = tps.Close()
		_ = bbs.Close()
		_ = ums.Close()
		_ = thps.Close()
	})
	do := func(what string, op *compute.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	later := func(del func(context.Context) (*compute.Operation, error)) {
		t.Cleanup(func() {
			if op, err := del(context.Background()); err == nil {
				_ = op.Wait(context.Background())
			}
		})
	}
	op, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{Name: proto.String("rl-net"),
		AutoCreateSubnetworks: proto.Bool(true)}})
	do("network", op, err)
	later(func(c context.Context) (*compute.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: "rl-net"})
	})
	op, err = insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name: proto.String("rl-vm"), MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/rl-net")}}}})
	do("VM", op, err)
	later(func(c context.Context) (*compute.Operation, error) {
		return insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: "rl-vm"})
	})
	vmLink := "projects/" + p + "/zones/" + zone + "/instances/rl-vm"
	op, err = igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String("rl-ig"), Network: proto.String("global/networks/rl-net")}})
	do("instance group", op, err)
	later(func(c context.Context) (*compute.Operation, error) {
		return igs.Delete(c, &computepb.DeleteInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: "rl-ig"})
	})
	op, err = igs.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: "rl-ig",
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{
			Instances: []*computepb.InstanceReference{{Instance: proto.String(vmLink)}}}})
	do("addInstances", op, err)
	op, err = tps.Insert(ctx, &computepb.InsertTargetPoolRequest{Project: p, Region: region, TargetPoolResource: &computepb.TargetPool{
		Name: proto.String("rl-tp"), Instances: []string{vmLink}}})
	do("target pool", op, err)
	later(func(c context.Context) (*compute.Operation, error) {
		return tps.Delete(c, &computepb.DeleteTargetPoolRequest{Project: p, Region: region, TargetPool: "rl-tp"})
	})
	sc := instanceStorage(t, h)
	bucket := strings.ToLower(p) + "-rl"
	if err := sc.Bucket(bucket).Create(ctx, p, &storage.BucketAttrs{Location: "US-CENTRAL1"}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	t.Cleanup(func() { _ = sc.Bucket(bucket).Delete(context.Background()) })
	op, err = bbs.Insert(ctx, &computepb.InsertBackendBucketRequest{Project: p, BackendBucketResource: &computepb.BackendBucket{
		Name: proto.String("rl-bb"), BucketName: proto.String(bucket)}})
	do("backend bucket", op, err)
	later(func(c context.Context) (*compute.Operation, error) {
		return bbs.Delete(c, &computepb.DeleteBackendBucketRequest{Project: p, BackendBucket: "rl-bb"})
	})
	op, err = ums.Insert(ctx, &computepb.InsertUrlMapRequest{Project: p, UrlMapResource: &computepb.UrlMap{
		Name: proto.String("rl-um"), DefaultService: proto.String("global/backendBuckets/rl-bb")}})
	do("URL map", op, err)
	later(func(c context.Context) (*compute.Operation, error) {
		return ums.Delete(c, &computepb.DeleteUrlMapRequest{Project: p, UrlMap: "rl-um"})
	})
	op, err = thps.Insert(ctx, &computepb.InsertTargetHttpProxyRequest{Project: p, TargetHttpProxyResource: &computepb.TargetHttpProxy{
		Name: proto.String("rl-hp"), UrlMap: proto.String("global/urlMaps/rl-um")}})
	do("target HTTP proxy", op, err)
	later(func(c context.Context) (*compute.Operation, error) {
		return thps.Delete(c, &computepb.DeleteTargetHttpProxyRequest{Project: p, TargetHttpProxy: "rl-hp"})
	})

	parent := "projects/" + p
	ce := "//compute.googleapis.com/projects/" + p + "/"
	vm, ig, tp := ce+"zones/"+zone+"/instances/rl-vm", ce+"zones/"+zone+"/instanceGroups/rl-ig", ce+"regions/"+region+"/targetPools/rl-tp"
	bb, um, hp := ce+"global/backendBuckets/rl-bb", ce+"global/urlMaps/rl-um", ce+"global/targetHttpProxies/rl-hp"
	edges := func(types, rels []string) []string {
		t.Helper()
		var out []string
		for _, a := range listAssets(t, c, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_RELATIONSHIP,
			AssetTypes: types, RelationshipTypes: rels}) {
			r := a.GetRelatedAsset()
			out = append(out, assetLeaf(a.GetName())+" "+r.GetRelationshipType()+" "+r.GetAsset())
		}
		return out
	}
	has := func(got []string, from, typ, to string) bool {
		return slices.Contains(got, assetLeaf(from)+" "+typ+" "+to)
	}
	vmRels := edges([]string{"compute.googleapis.com/Instance"}, []string{"INSTANCE_TO_INSTANCEGROUP", "COMPUTE_INSTANCE_IS_IN_TARGET_POOL"})
	if !has(vmRels, vm, "INSTANCE_TO_INSTANCEGROUP", ig) || !has(vmRels, vm, "COMPUTE_INSTANCE_IS_IN_TARGET_POOL", tp) || len(vmRels) != 2 {
		t.Errorf("the VM's relationships = %q", vmRels)
	}
	disk := edges([]string{"compute.googleapis.com/Disk"}, []string{"COMPUTE_DISK_BOOTED_FROM_IMAGE"})
	if len(disk) != 1 || !strings.Contains(disk[0], "//compute.googleapis.com/projects/debian-cloud/global/images/") {
		t.Errorf("the boot disk's image = %q", disk)
	}
	lb := edges([]string{"compute.googleapis.com/(InstanceGroup|TargetPool|BackendBucket|UrlMap|TargetHttpProxy)"}, nil)
	for _, w := range [][3]string{
		{ig, "COMPUTE_INSTANCE_GROUP_TO_INSTANCE", vm}, {tp, "COMPUTE_TARGET_POOL_USE_INSTANCE", vm},
		{bb, "COMPUTE_BACKEND_BUCKET_TO_STORAGE_BUCKET", "//storage.googleapis.com/" + bucket}, {bb, "COMPUTE_BACKEND_BUCKET_TO_URLMAP", um},
		{um, "COMPUTE_URLMAP_TO_BACKEND_BUCKET", bb}, {um, "COMPUTE_URLMAP_TO_TARGET_HTTP_PROXY", hp}, {hp, "COMPUTE_TARGET_HTTP_PROXY_TO_URLMAP", um},
	} {
		if !has(lb, w[0], w[1], w[2]) {
			t.Errorf("no %s %s %s in %q", assetLeaf(w[0]), w[1], w[2], lb)
		}
	}
	if got := edges([]string{"storage.googleapis.com/Bucket"}, []string{"STORAGE_BUCKET_TO_COMPUTE_BACKEND_BUCKET"}); !has(got, "//storage.googleapis.com/"+bucket,
		"STORAGE_BUCKET_TO_COMPUTE_BACKEND_BUCKET", bb) {
		t.Errorf("the bucket's relationships = %q", got)
	}
	if _, err := c.ListAssets(ctx, &assetpb.ListAssetsRequest{Parent: parent, ContentType: assetpb.ContentType_RELATIONSHIP,
		AssetTypes: []string{"compute.googleapis.com/Network"}}).Next(); !isCode(err, 400) {
		t.Errorf("RELATIONSHIP of a type with none: %v; want INVALID_ARGUMENT", err)
	}

	// Search: the search's relationship types only, asked for by readMask.
	res := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: parent, AssetTypes: []string{"compute.googleapis.com/Instance"},
		Query: "relationships:INSTANCE_TO_INSTANCEGROUP", ReadMask: &fieldmaskpb.FieldMask{Paths: []string{"name", "relationships"}}})
	if len(res) != 1 || res[0].GetName() != vm {
		t.Fatalf("relationships:INSTANCE_TO_INSTANCEGROUP = %v", res)
	}
	var keys []string
	for k := range res[0].GetRelationships() {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"COMPUTE_INSTANCE_IS_IN_TARGET_POOL", "INSTANCE_TO_INSTANCEGROUP"}) ||
		res[0].GetRelationships()["INSTANCE_TO_INSTANCEGROUP"].GetRelatedResources()[0].GetFullResourceName() != ig {
		t.Errorf("the VM's search relationships = %v", res[0].GetRelationships())
	}
	if got := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: parent, AssetTypes: []string{"compute.googleapis.com/Instance"},
		Query: "relationships.COMPUTE_INSTANCE_IS_IN_TARGET_POOL:rl-tp"}); len(got) != 1 || len(got[0].GetRelationships()) != 0 {
		t.Errorf("relationships.COMPUTE_INSTANCE_IS_IN_TARGET_POOL:rl-tp (default fields) = %v", got)
	}
	if got := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: parent, AssetTypes: []string{"compute.googleapis.com/Instance"},
		Query: "relationships:COMPUTE_INSTANCE_USE_DISK"}); len(got) != 0 {
		t.Errorf("a relationship type the search does not carry matched %v", got)
	}
}
