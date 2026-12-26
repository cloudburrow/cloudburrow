//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	artifactregistry "cloud.google.com/go/artifactregistry/apiv1"
	arpb "cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	cbpb "cloud.google.com/go/cloudbuild/apiv1/v2/cloudbuildpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	documentai "cloud.google.com/go/documentai/apiv1"
	"cloud.google.com/go/documentai/apiv1/documentaipb"
	eventarc "cloud.google.com/go/eventarc/apiv1"
	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	networksecurity "cloud.google.com/go/networksecurity/apiv1"
	"cloud.google.com/go/networksecurity/apiv1/networksecuritypb"
	notebooks "cloud.google.com/go/notebooks/apiv2"
	nbpb "cloud.google.com/go/notebooks/apiv2/notebookspb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	instancepb "cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	sts "cloud.google.com/go/storagetransfer/apiv1"
	"cloud.google.com/go/storagetransfer/apiv1/storagetransferpb"
	gkehub "google.golang.org/api/gkehub/v1"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// Round 6 of the inventory's sources (#2366), each made through its own
// official client and found by ListAssets, SearchAllResources (Cloud
// Build's builds, which Google keeps out of the search API, excepted) and
// QueryAssets, with their updates and deletions in the history and a feed
// (runInventoryCases).

// TestCloudAsset2366Round6 (crossservice): Document AI's processors and
// processor versions, Workbench's instances, Cloud Build's builds, Storage
// Transfer's jobs, Eventarc's Google channel configuration, an
// organization's address groups, an authorization policy on a load
// balancer's forwarding rule, and GKE Hub's memberships (a cluster
// registered to the fleet) and features.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
// covers: google.cloud.asset.v1.AssetService/QueryAssets
// covers: google.cloud.asset.v1.AssetService/CreateFeed
func TestCloudAsset2366Round6(t *testing.T) {
	h := New(t)
	runInventoryCases(t, h, "ar6-", []invCase{
		{"DocumentAI", invDocumentAI}, {"Workbench", invWorkbench}, {"CloudBuild", invCloudBuildBuild},
		{"StorageTransfer", invStorageTransfer}, {"EventarcChannelConfig", invGoogleChannelConfig},
		{"OrganizationAddressGroup", invOrgAddressGroup}, {"AuthzPolicy", invAuthzPolicy},
		{"GKEHub", invGKEHub},
	})
}

func invDocumentAI(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := runShardEndpoint(h, envRunLocalAI, EnvLocalAI)
	dc, err := documentai.NewDocumentProcessorClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, dc.Close)
	p, err := dc.CreateProcessor(ctx, &documentaipb.CreateProcessorRequest{Parent: "projects/" + e.project + "/locations/us",
		Processor: &documentaipb.Processor{Type: "OCR_PROCESSOR", DisplayName: "inv-ocr"}})
	if err != nil {
		t.Fatalf("CreateProcessor: %v", err)
	}
	e.later(func() {
		if op, err := dc.DeleteProcessor(context.Background(), &documentaipb.DeleteProcessorRequest{Name: p.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	v, err := dc.ListProcessorVersions(ctx, &documentaipb.ListProcessorVersionsRequest{Parent: p.GetName()}).Next()
	if err != nil {
		t.Fatalf("ListProcessorVersions: %v", err)
	}
	d := "//documentai.googleapis.com/"
	// Google names processors and their versions by project number.
	pn, vn := d+invByNumber(p.GetName(), e), d+invByNumber(v.GetName(), e)
	return &invMade{
		assets: []invAsset{
			{pn, "documentai.googleapis.com/Processor", false, false},
			{vn, "documentai.googleapis.com/ProcessorVersion", false, false},
		},
		updated: []string{pn},
		update: func(ctx context.Context) error {
			op, err := dc.DisableProcessor(ctx, &documentaipb.DisableProcessorRequest{Name: p.GetName()})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{pn},
		remove: func(ctx context.Context) error {
			op, err := dc.DeleteProcessor(ctx, &documentaipb.DeleteProcessorRequest{Name: p.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

func invWorkbench(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	nc, err := notebooks.NewNotebookClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, nc.Close)
	op, err := nc.CreateInstance(ctx, &nbpb.CreateInstanceRequest{Parent: "projects/" + e.project + "/locations/us-central1-a",
		InstanceId: "inv-wb", Instance: &nbpb.Instance{Labels: map[string]string{"stage": "before"}}})
	in := invWait[*nbpb.Instance](t, "CreateInstance", op, err, ctx)
	e.later(func() {
		if op, err := nc.DeleteInstance(context.Background(), &nbpb.DeleteInstanceRequest{Name: in.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	n := "//notebooks.googleapis.com/" + in.GetName()
	return &invMade{
		assets:  []invAsset{{n, "notebooks.googleapis.com/Instance", false, false}},
		updated: []string{n},
		update: func(ctx context.Context) error {
			op, err := nc.UpdateInstance(ctx, &nbpb.UpdateInstanceRequest{Instance: &nbpb.Instance{Name: in.GetName(),
				Labels: map[string]string{"stage": "after"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
		remove: func(ctx context.Context) error {
			op, err := nc.DeleteInstance(ctx, &nbpb.DeleteInstanceRequest{Name: in.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

// invCloudBuildBuild: a build, which Google neither updates nor deletes.
func invCloudBuildBuild(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	cb := cloudBuildClient(ctx, e.t, h)
	op, err := cb.CreateBuild(ctx, &cbpb.CreateBuildRequest{Parent: "projects/" + e.project + "/locations/us-central1", ProjectId: e.project,
		Build: &cbpb.Build{Steps: []*cbpb.BuildStep{{Name: stepImage(), Entrypoint: "sh", Args: []string{"-c", "echo inventory"}}}}})
	b := invWait[*cbpb.Build](t, "CreateBuild", op, err, ctx)
	if b.GetStatus() != cbpb.Build_SUCCESS {
		t.Fatalf("the build = %v", b.GetStatus())
	}
	// Google names builds by project number.
	return &invMade{assets: []invAsset{{"//cloudbuild.googleapis.com/" + invByNumber(b.GetName(), e), "cloudbuild.googleapis.com/Build", false, false}}}
}

func invStorageTransfer(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c, err := sts.NewRESTClient(ctx, option.WithEndpoint("http://"+stripScheme(h.Endpoint(EnvStorageTransfer))), instanceREST())
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, c.Close)
	gcs := instanceStorage(t, h)
	sfx := invSuffix()
	src, dst := "inv-sts-src-"+sfx, "inv-sts-dst-"+sfx
	for _, b := range []string{src, dst} {
		if err := gcs.Bucket(b).Create(ctx, e.project, nil); err != nil {
			t.Fatalf("create bucket %s: %v", b, err)
		}
		e.later(func() { _ = gcs.Bucket(b).Delete(context.Background()) })
	}
	job, err := c.CreateTransferJob(ctx, &storagetransferpb.CreateTransferJobRequest{TransferJob: &storagetransferpb.TransferJob{
		ProjectId: e.project, Description: "before", Status: storagetransferpb.TransferJob_ENABLED,
		TransferSpec: &storagetransferpb.TransferSpec{
			DataSource: &storagetransferpb.TransferSpec_GcsDataSource{GcsDataSource: &storagetransferpb.GcsData{BucketName: src}},
			DataSink:   &storagetransferpb.TransferSpec_GcsDataSink{GcsDataSink: &storagetransferpb.GcsData{BucketName: dst}}}}})
	if err != nil {
		t.Fatalf("CreateTransferJob: %v", err)
	}
	e.later(func() {
		_ = c.DeleteTransferJob(context.Background(), &storagetransferpb.DeleteTransferJobRequest{JobName: job.GetName(), ProjectId: e.project})
	})
	// Google names transfer jobs (transferJobs/J) under the project's number.
	n := "//storagetransfer.googleapis.com/projects/" + e.number + "/" + job.GetName()
	return &invMade{
		assets:  []invAsset{{n, "storagetransfer.googleapis.com/TransferJob", false, false}},
		updated: []string{n},
		update: func(ctx context.Context) error {
			_, err := c.UpdateTransferJob(ctx, &storagetransferpb.UpdateTransferJobRequest{JobName: job.GetName(), ProjectId: e.project,
				TransferJob:                &storagetransferpb.TransferJob{Description: "after"},
				UpdateTransferJobFieldMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			return err
		},
		removed: []string{n},
		remove: func(ctx context.Context) error {
			return c.DeleteTransferJob(ctx, &storagetransferpb.DeleteTransferJobRequest{JobName: job.GetName(), ProjectId: e.project})
		},
	}
}

// invGoogleChannelConfig: a location's Google channel configuration, once
// set; Google has no method that deletes one.
func invGoogleChannelConfig(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	ec, err := eventarc.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ec.Close)
	name := "projects/" + e.project + "/locations/us-central1/googleChannelConfig"
	set := func(ctx context.Context, stage string) error {
		_, err := ec.UpdateGoogleChannelConfig(ctx, &eventarcpb.UpdateGoogleChannelConfigRequest{
			GoogleChannelConfig: &eventarcpb.GoogleChannelConfig{Name: name, Labels: map[string]string{"stage": stage}},
			UpdateMask:          &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
		return err
	}
	if err := set(ctx, "before"); err != nil {
		t.Fatalf("UpdateGoogleChannelConfig: %v", err)
	}
	n := "//eventarc.googleapis.com/" + name
	return &invMade{
		assets:  []invAsset{{n, "eventarc.googleapis.com/GoogleChannelConfig", false, false}},
		updated: []string{n},
		update:  func(ctx context.Context) error { return set(ctx, "after") },
	}
}

// invOrgAddressGroup: an address group of the organization, listed under
// it alone.
func invOrgAddressGroup(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	oc, err := networksecurity.NewOrganizationAddressGroupRESTClient(ctx, computeAt(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, oc.Close)
	op, err := oc.CreateAddressGroup(ctx, &networksecuritypb.CreateAddressGroupRequest{Parent: assetOrg + "/locations/global",
		AddressGroupId: "inv-org-ag-" + invSuffix(), AddressGroup: &networksecuritypb.AddressGroup{Type: networksecuritypb.AddressGroup_IPV4,
			Capacity: 10, Description: "before", Items: []string{"203.0.113.0/24"},
			Purpose: []networksecuritypb.AddressGroup_Purpose{networksecuritypb.AddressGroup_CLOUD_ARMOR}}})
	ag := invWait[*networksecuritypb.AddressGroup](t, "CreateAddressGroup", op, err, ctx)
	e.later(func() {
		if op, err := oc.DeleteAddressGroup(context.Background(), &networksecuritypb.DeleteAddressGroupRequest{Name: ag.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	n := "//networksecurity.googleapis.com/" + ag.GetName()
	return &invMade{
		assets:  []invAsset{{n, "networksecurity.googleapis.com/AddressGroup", false, true}},
		updated: []string{n},
		update: func(ctx context.Context) error {
			op, err := oc.UpdateAddressGroup(ctx, &networksecuritypb.UpdateAddressGroupRequest{AddressGroup: &networksecuritypb.AddressGroup{
				Name: ag.GetName(), Description: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
		remove: func(ctx context.Context) error {
			op, err := oc.DeleteAddressGroup(ctx, &networksecuritypb.DeleteAddressGroupRequest{Name: ag.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

// invAuthzPolicy: an authorization policy targeting a global external
// Application Load Balancer's forwarding rule, made in the project.
func invAuthzPolicy(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	opts := computeAt(t, h)
	project := e.project
	bss, err := computeapi.NewBackendServicesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, bss.Close)
	ums, err := computeapi.NewUrlMapsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ums.Close)
	thps, err := computeapi.NewTargetHttpProxiesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, thps.Close)
	gfrs, err := computeapi.NewGlobalForwardingRulesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, gfrs.Close)
	cwait := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	op, err := bss.Insert(ctx, &computepb.InsertBackendServiceRequest{Project: project, BackendServiceResource: &computepb.BackendService{
		Name: proto.String("inv-az-app"), Protocol: proto.String("HTTP"), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED")}})
	cwait("the backend service", op, err)
	op, err = ums.Insert(ctx, &computepb.InsertUrlMapRequest{Project: project, UrlMapResource: &computepb.UrlMap{
		Name: proto.String("inv-az-map"), DefaultService: proto.String("global/backendServices/inv-az-app")}})
	cwait("the URL map", op, err)
	op, err = thps.Insert(ctx, &computepb.InsertTargetHttpProxyRequest{Project: project, TargetHttpProxyResource: &computepb.TargetHttpProxy{
		Name: proto.String("inv-az-proxy"), UrlMap: proto.String("global/urlMaps/inv-az-map")}})
	cwait("the target HTTP proxy", op, err)
	op, err = gfrs.Insert(ctx, &computepb.InsertGlobalForwardingRuleRequest{Project: project, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String("inv-az-rule"), Target: proto.String("global/targetHttpProxies/inv-az-proxy"), PortRange: proto.String("80"),
		LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), IPProtocol: proto.String("TCP")}})
	cwait("the forwarding rule", op, err)
	ns, err := networksecurity.NewRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ns.Close)
	ruleURL := "https://www.googleapis.com/compute/v1/projects/" + project + "/global/forwardingRules/inv-az-rule"
	aop, err := ns.CreateAuthzPolicy(ctx, &networksecuritypb.CreateAuthzPolicyRequest{Parent: "projects/" + project + "/locations/global",
		AuthzPolicyId: "inv-authz", AuthzPolicy: &networksecuritypb.AuthzPolicy{Action: networksecuritypb.AuthzPolicy_DENY, Description: "before",
			Target: &networksecuritypb.AuthzPolicy_Target{LoadBalancingScheme: networksecuritypb.AuthzPolicy_EXTERNAL_MANAGED, Resources: []string{ruleURL}},
			HttpRules: []*networksecuritypb.AuthzPolicy_AuthzRule{{To: &networksecuritypb.AuthzPolicy_AuthzRule_To{
				Operations: []*networksecuritypb.AuthzPolicy_AuthzRule_To_RequestOperation{{
					Paths: []*networksecuritypb.AuthzPolicy_AuthzRule_StringMatch{{
						MatchPattern: &networksecuritypb.AuthzPolicy_AuthzRule_StringMatch_Prefix{Prefix: "/admin"}}}}}}}}}})
	pol := invWait[*networksecuritypb.AuthzPolicy](t, "CreateAuthzPolicy", aop, err, ctx)
	e.later(func() {
		bg := context.Background()
		if op, err := ns.DeleteAuthzPolicy(bg, &networksecuritypb.DeleteAuthzPolicyRequest{Name: pol.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := gfrs.Delete(bg, &computepb.DeleteGlobalForwardingRuleRequest{Project: project, ForwardingRule: "inv-az-rule"}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := thps.Delete(bg, &computepb.DeleteTargetHttpProxyRequest{Project: project, TargetHttpProxy: "inv-az-proxy"}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ums.Delete(bg, &computepb.DeleteUrlMapRequest{Project: project, UrlMap: "inv-az-map"}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := bss.Delete(bg, &computepb.DeleteBackendServiceRequest{Project: project, BackendService: "inv-az-app"}); err == nil {
			_ = op.Wait(bg)
		}
	})
	n := "//networksecurity.googleapis.com/" + pol.GetName()
	return &invMade{
		assets:  []invAsset{{n, "networksecurity.googleapis.com/AuthzPolicy", false, false}},
		updated: []string{n},
		update: func(ctx context.Context) error {
			op, err := ns.UpdateAuthzPolicy(ctx, &networksecuritypb.UpdateAuthzPolicyRequest{AuthzPolicy: &networksecuritypb.AuthzPolicy{
				Name: pol.GetName(), Description: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
		remove: func(ctx context.Context) error {
			op, err := ns.DeleteAuthzPolicy(ctx, &networksecuritypb.DeleteAuthzPolicyRequest{Name: pol.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

// invGKEHub: a cluster registered to the project's fleet (its membership,
// which only such a cluster makes) and the Service Directory feature.
func invGKEHub(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_GKE", EnvGKE)
	g, _ := gkeClients(t, h)
	hub := fleetClient(t, h)
	const zone, region, cluster = "us-central1-a", "us-central1", "inv-fleet"
	parent := "projects/" + e.project + "/locations/" + zone
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cluster, InitialNodeCount: 1, MaintenancePolicy: gkeNoAutoUpgrade(), Fleet: &containerpb.Fleet{Project: e.project}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, g, e.project, zone, op)
	e.later(func() {
		dctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if dop, err := g.DeleteCluster(dctx, &containerpb.DeleteClusterRequest{Name: parent + "/clusters/" + cluster}); err == nil {
			gkeWait(e.t, g, e.project, zone, dop)
		}
	})
	feature := "projects/" + e.project + "/locations/global/features/servicedirectory"
	if _, err := hub.Projects.Locations.Features.Create("projects/"+e.project+"/locations/global", &gkehub.Feature{
		Labels: map[string]string{"stage": "before"}}).FeatureId("servicedirectory").Context(ctx).Do(); err != nil {
		t.Fatalf("features.create: %v", err)
	}
	e.later(func() { _, _ = hub.Projects.Locations.Features.Delete(feature).Force(true).Do() })
	b := "//gkehub.googleapis.com/"
	mn, fn := b+"projects/"+e.project+"/locations/"+region+"/memberships/"+cluster, b+feature
	return &invMade{
		assets: []invAsset{
			{mn, "gkehub.googleapis.com/Membership", false, false},
			{fn, "gkehub.googleapis.com/Feature", false, false},
		},
		updated: []string{fn},
		update: func(ctx context.Context) error {
			_, err := hub.Projects.Locations.Features.Patch(feature, &gkehub.Feature{Labels: map[string]string{"stage": "after"}}).
				UpdateMask("labels").Context(ctx).Do()
			return err
		},
		removed: []string{fn},
		remove: func(ctx context.Context) error {
			_, err := hub.Projects.Locations.Features.Delete(feature).Force(true).Context(ctx).Do()
			return err
		},
	}
}

// invSpannerConfigs (emulators): the project's own instance configuration
// and an instance partition.
func invSpannerConfigs(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	ia, err := instance.NewInstanceAdminClient(ctx, spannerOpts(h.Endpoint(EnvSpanner))...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ia.Close)
	project := "projects/" + e.project
	base, err := ia.GetInstanceConfig(ctx, &instancepb.GetInstanceConfigRequest{Name: project + "/instanceConfigs/regional-us-central1"})
	if err != nil {
		t.Fatalf("GetInstanceConfig: %v", err)
	}
	cfg := project + "/instanceConfigs/custom-inv"
	cop, err := ia.CreateInstanceConfig(ctx, &instancepb.CreateInstanceConfigRequest{Parent: project, InstanceConfigId: "custom-inv",
		InstanceConfig: &instancepb.InstanceConfig{Name: cfg, DisplayName: "before", BaseConfig: base.GetName(),
			Replicas: append(append([]*instancepb.ReplicaInfo{}, base.GetReplicas()...),
				&instancepb.ReplicaInfo{Location: "us-east1", Type: instancepb.ReplicaInfo_READ_ONLY})}})
	invWait[*instancepb.InstanceConfig](t, "CreateInstanceConfig", cop, err, ctx)
	e.later(func() {
		_ = ia.DeleteInstanceConfig(context.Background(), &instancepb.DeleteInstanceConfigRequest{Name: cfg})
	})
	inst := project + "/instances/inv-part-inst"
	iop, err := ia.CreateInstance(ctx, &instancepb.CreateInstanceRequest{Parent: project, InstanceId: "inv-part-inst",
		Instance: &instancepb.Instance{Config: project + "/instanceConfigs/emulator-config", DisplayName: "partitions", NodeCount: 1}})
	invWait[*instancepb.Instance](t, "CreateInstance", iop, err, ctx)
	e.later(func() { _ = ia.DeleteInstance(context.Background(), &instancepb.DeleteInstanceRequest{Name: inst}) })
	spannerEnterprisePlus(t, ctx, ia, inst)
	pop, err := ia.CreateInstancePartition(ctx, &instancepb.CreateInstancePartitionRequest{Parent: inst, InstancePartitionId: "inv-part",
		InstancePartition: &instancepb.InstancePartition{Config: project + "/instanceConfigs/emulator-config", DisplayName: "before",
			ComputeCapacity: &instancepb.InstancePartition_NodeCount{NodeCount: 1}}})
	part := invWait[*instancepb.InstancePartition](t, "CreateInstancePartition", pop, err, ctx)
	s := "//spanner.googleapis.com/"
	cn, pn := s+cfg, s+part.GetName()
	return &invMade{
		assets: []invAsset{
			{cn, "spanner.googleapis.com/InstanceConfig", false, false},
			{pn, "spanner.googleapis.com/InstancePartition", false, false},
		},
		updated: []string{cn, pn},
		update: func(ctx context.Context) error {
			op, err := ia.UpdateInstanceConfig(ctx, &instancepb.UpdateInstanceConfigRequest{InstanceConfig: &instancepb.InstanceConfig{
				Name: cfg, DisplayName: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			if err != nil {
				return err
			}
			pop, err := ia.UpdateInstancePartition(ctx, &instancepb.UpdateInstancePartitionRequest{InstancePartition: &instancepb.InstancePartition{
				Name: part.GetName(), DisplayName: "after"}, FieldMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = pop.Wait(ctx)
			}
			return err
		},
		removed: []string{pn},
		remove: func(ctx context.Context) error {
			return ia.DeleteInstancePartition(ctx, &instancepb.DeleteInstancePartitionRequest{Name: part.GetName()})
		},
	}
}

// TestCloudAsset2366Packages (crossservice): a Maven artifact deployed by
// `mvn deploy:deploy-file`, an npm package published by `npm publish` and
// a Python package uploaded by `twine upload`, each the format's own
// client in the package tools' container (pkgtools_test.go, sealed as the
// tools container is), are found as Artifact Registry's MavenArtifact,
// NpmPackage and PythonPackage assets.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestCloudAsset2366Packages(t *testing.T) {
	h := New(t)
	runInventoryCases(t, h, "ar6p-", []invCase{{"Packages", invPackages}})
}

func invPackages(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	ar, err := artifactregistry.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ar.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	repo := func(id string, f arpb.Repository_Format) *arpb.Repository {
		op, err := ar.CreateRepository(ctx, &arpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id, Repository: &arpb.Repository{Format: f}})
		r := invWait[*arpb.Repository](t, "CreateRepository "+id, op, err, ctx)
		e.later(func() {
			if op, err := ar.DeleteRepository(context.Background(), &arpb.DeleteRepositoryRequest{Name: r.GetName()}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return r
	}
	mvnRepo, npmRepo, pyRepo := repo("inv-mvn", arpb.Repository_MAVEN), repo("inv-npm", arpb.Repository_NPM), repo("inv-py", arpb.Repository_PYTHON)
	run := func(dir string, env []string, args ...string) {
		t.Helper()
		if out, err := pkgTool(t, dir, env, args...); err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, lastLines(out, 40))
		}
	}

	// Maven: deploy-file, its deploy plugin resolved into the image at
	// build time; every repository mirrored to the instance's own.
	mvnURL := pkgBase(h, "maven", e.project, "inv-mvn")
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tok := instanceToken(t, h)
	settings := write("settings.xml", `<settings><servers><server><id>ar</id><username>oauth2accesstoken</username><password>`+tok+`</password></server></servers>`+
		`<mirrors><mirror><id>ar</id><mirrorOf>*</mirrorOf><url>`+mvnURL+`</url></mirror></mirrors></settings>`)
	jar := write("inv-lib-1.0.0.jar", "PK-inventory")
	run(dir, nil, "mvn", "-B", "-s", settings, "-Dmaven.repo.local=/opt/m2",
		"org.apache.maven.plugins:maven-deploy-plugin:3.1.4:deploy-file", "-Durl="+mvnURL, "-DrepositoryId=ar", "-Dfile="+jar,
		"-DgroupId=com.example", "-DartifactId=inv-lib", "-Dversion=1.0.0", "-Dpackaging=jar", "-DgeneratePom=true")

	// npm: publish, with a token for the repository's URL.
	npmURL := pkgBase(h, "npm", e.project, "inv-npm") + "/"
	ndir := t.TempDir()
	_ = os.WriteFile(filepath.Join(ndir, "package.json"), []byte(`{"name":"inv-pkg","version":"1.0.0","main":"index.js"}`), 0o644)
	_ = os.WriteFile(filepath.Join(ndir, "index.js"), []byte("module.exports = 1;\n"), 0o644)
	rc := filepath.Join(ndir, ".npmrc")
	_ = os.WriteFile(rc, []byte("registry="+npmURL+"\n"+strings.TrimPrefix(npmURL, "http:")+":_authToken="+tok+"\n"), 0o600)
	run(ndir, []string{"NPM_CONFIG_USERCONFIG=" + rc, "NPM_CONFIG_CACHE=" + filepath.Join(ndir, ".cache")}, "npm", "publish", "--registry", npmURL)

	// Python: twine's upload of a wheel.
	pdir := t.TempDir()
	whl, body := pyWheel(t, "1.0.0")
	if err := os.WriteFile(filepath.Join(pdir, whl), body, 0o644); err != nil {
		t.Fatal(err)
	}
	pypirc := filepath.Join(pdir, ".pypirc")
	if err := os.WriteFile(pypirc, []byte("[distutils]\nindex-servers = ar\n\n[ar]\nrepository = "+pkgBase(h, "python", e.project, "inv-py")+
		"/\nusername = oauth2accesstoken\npassword = "+tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(pdir, nil, "twine", "upload", "--non-interactive", "--config-file", pypirc, "--repository", "ar", filepath.Join(pdir, whl))

	first := func(what string, it interface{ Next() (string, error) }) string {
		n, err := it.Next()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return n
	}
	ma := first("ListMavenArtifacts", nameIter[*arpb.MavenArtifact]{ar.ListMavenArtifacts(ctx, &arpb.ListMavenArtifactsRequest{Parent: mvnRepo.GetName()})})
	np := first("ListNpmPackages", nameIter[*arpb.NpmPackage]{ar.ListNpmPackages(ctx, &arpb.ListNpmPackagesRequest{Parent: npmRepo.GetName()})})
	pp := first("ListPythonPackages", nameIter[*arpb.PythonPackage]{ar.ListPythonPackages(ctx, &arpb.ListPythonPackagesRequest{Parent: pyRepo.GetName()})})
	a := "//artifactregistry.googleapis.com/"
	return &invMade{
		assets: []invAsset{
			{a + ma, "artifactregistry.googleapis.com/MavenArtifact", false, false},
			{a + np, "artifactregistry.googleapis.com/NpmPackage", false, false},
			{a + pp, "artifactregistry.googleapis.com/PythonPackage", false, false},
		},
		removed: []string{a + np},
		remove: func(ctx context.Context) error {
			op, err := ar.DeletePackage(ctx, &arpb.DeletePackageRequest{Name: npmRepo.GetName() + "/packages/inv-pkg"})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

// nameIter is a list iterator's first item's name.
type nameIter[T interface{ GetName() string }] struct {
	it interface{ Next() (T, error) }
}

func (n nameIter[T]) Next() (string, error) {
	v, err := n.it.Next()
	if err == iterator.Done {
		return "", fmt.Errorf("none listed")
	}
	if err != nil {
		return "", err
	}
	return v.GetName(), nil
}

// TestGcloudAsset2366Round6 (crossservice): gcloud asset list and
// search-all-resources over round 6's types: a Storage Transfer job and
// Eventarc's Google channel configuration made through their official
// clients, and a Cloud Build build, which list finds and search does not,
// as Google keeps builds out of the search API.
func TestGcloudAsset2366Round6(t *testing.T) {
	h := New(t)
	rm := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	e := invProject(t, h, rm, "agr6-")
	e.later, e.t = t.Cleanup, t
	var want []invAsset
	for _, mk := range []func(*testing.T, *Harness, context.Context, invEnv) *invMade{invStorageTransfer, invGoogleChannelConfig, invCloudBuildBuild} {
		want = append(want, mk(t, h, ctx, e).assets...)
	}
	types := "--asset-types=storagetransfer.googleapis.com/TransferJob,eventarc.googleapis.com/GoogleChannelConfig,cloudbuild.googleapis.com/Build"
	g := newGcloudSession(t, h)
	var listed []struct {
		Name, AssetType string
		Resource        struct{ Data map[string]any }
	}
	out := g.must("asset", "list", "--project="+e.project, types, "--content-type=resource", "--format=json")
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("asset list: %v: %s", err, out)
	}
	got := map[string]string{}
	for _, a := range listed {
		if len(a.Resource.Data) > 0 {
			got[a.Name] = a.AssetType
		}
	}
	for _, w := range want {
		if got[w.name] != w.typ {
			t.Errorf("asset list: %s is %q, want %s with data (%s)", w.name, got[w.name], w.typ, out)
		}
	}
	out = g.must("asset", "search-all-resources", "--scope=projects/"+e.project, types, "--format=json")
	var found []struct{ Name, AssetType string }
	if err := json.Unmarshal([]byte(out), &found); err != nil {
		t.Fatalf("search-all-resources: %v: %s", err, out)
	}
	got = map[string]string{}
	for _, r := range found {
		got[r.Name] = r.AssetType
	}
	for _, w := range want {
		if invUnsearched[w.typ] != (got[w.name] == "") {
			t.Errorf("search-all-resources: %s is %q (%s)", w.name, got[w.name], out)
		}
	}
}

// TestTerraformCloudAsset2366Round6 (crossservice): Eventarc's Google
// channel configuration and a Storage Transfer job applied by Terraform
// are found by the google_cloud_asset_search_all_resources data source.
func TestTerraformCloudAsset2366Round6(t *testing.T) {
	h := New(t)
	rm := shardEndpoint(h, "CLOUDBURROW_TEST_RUN_RESOURCEMANAGER", EnvResourceManager)
	h.Endpoint(EnvMetadata)
	h.Endpoint(EnvStorageTransfer)
	// Eventarc is served on Cloud Run's port, as invGoogleChannelConfig
	// asks: without it the storage shard's instance, which serves Storage
	// Transfer but not Eventarc, ran the module and refused the channel
	// configuration (PR #2456's run 47148810910, storage 1/13).
	h.Endpoint(EnvRun)
	e := invProject(t, h, rm, "atr6-")
	gcs := instanceStorage(t, h)
	sfx := invSuffix()
	src, dst := "tf-sts-src-"+sfx, "tf-sts-dst-"+sfx
	for _, b := range []string{src, dst} {
		if err := gcs.Bucket(b).Create(h.Context(), e.project, nil); err != nil {
			t.Fatalf("create bucket %s: %v", b, err)
		}
		t.Cleanup(func() { _ = gcs.Bucket(b).Delete(context.Background()) })
	}
	m := newTFModule(t)
	m.flags = append(m.flags, "--intercept-hardcoded")
	m.write(fmt.Sprintf(`
resource "google_eventarc_google_channel_config" "c" {
  project  = %[1]q
  location = "us-central1"
  name     = "projects/%[1]s/locations/us-central1/googleChannelConfig"
}

resource "google_storage_transfer_job" "j" {
  project     = %[1]q
  description = "tf-inventory"
  transfer_spec {
    gcs_data_source { bucket_name = %[2]q }
    gcs_data_sink { bucket_name = %[3]q }
  }
}

data "google_cloud_asset_search_all_resources" "r6" {
  scope       = "projects/%[1]s"
  asset_types = ["eventarc.googleapis.com/GoogleChannelConfig", "storagetransfer.googleapis.com/TransferJob"]
  depends_on  = [google_eventarc_google_channel_config.c, google_storage_transfer_job.j]
}

output "found" {
  value = sort([for r in data.google_cloud_asset_search_all_resources.r6.results : "${r.asset_type} ${r.name}"])
}
`, e.project, src, dst))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	var found []string
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "found")), &found); err != nil {
		t.Fatalf("output: %v", err)
	}
	joined := strings.Join(found, "\n")
	for _, w := range []string{
		"eventarc.googleapis.com/GoogleChannelConfig //eventarc.googleapis.com/projects/" + e.project + "/locations/us-central1/googleChannelConfig",
		"storagetransfer.googleapis.com/TransferJob //storagetransfer.googleapis.com/projects/" + e.number + "/transferJobs/",
	} {
		if !strings.Contains(joined, w) {
			t.Errorf("the data source found %v, want %s", found, w)
		}
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}
