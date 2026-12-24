//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/apphub/apiv1/apphubpb"
	arpb "cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	taskspb "cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	b1pb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	eventarc "cloud.google.com/go/eventarc/apiv1"
	eventarcpb "cloud.google.com/go/eventarc/apiv1/eventarcpb"
	adminpb "cloud.google.com/go/iam/admin/apiv1/adminpb"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	schedulerpb "cloud.google.com/go/scheduler/apiv1/schedulerpb"
	secretmanagerpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	"cloud.google.com/go/workflows/apiv1/workflowspb"
	crmv3 "google.golang.org/api/cloudresourcemanager/v3"
	dnsv1 "google.golang.org/api/dns/v1"
	iamv1 "google.golang.org/api/iam/v1"
	logging "google.golang.org/api/logging/v2"
	"google.golang.org/api/option"
	runv1 "google.golang.org/api/run/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestCloudAsset2366Sources (crossservice): the sources of round 3 and
// the round 2 sources this shard serves, each created through its own
// official client: IAM's service account keys and workload identity
// pools and providers; Resource Manager's tag keys, values and bindings
// and liens; Logging's buckets, sinks, saved queries and settings; Secret
// Manager, Cloud Tasks and Cloud Scheduler; Cloud DNS's managed zones,
// Service Directory's namespaces, services and endpoints and Compute
// Engine's network and hierarchical firewall policies; Dataform's
// repositories and their workspaces and release configs; Cloud Run's v1
// domain mappings; Workflows; App Hub's applications; Cloud Monitoring's
// alert policies; Artifact Registry's repositories; Eventarc's channels;
// and Vertex AI's datasets. Each is found by ListAssets,
// SearchAllResources and QueryAssets as Google's notes allow, and its
// update and deletion reach BatchGetAssetsHistory and a feed.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
// covers: google.cloud.asset.v1.AssetService/QueryAssets
// covers: google.cloud.asset.v1.AssetService/BatchGetAssetsHistory
// covers: google.cloud.asset.v1.AssetService/CreateFeed
func TestCloudAsset2366Sources(t *testing.T) {
	h := New(t)
	runInventoryCases(t, h, "ar3-", []invCase{
		{"IAM", invIAM}, {"ResourceManager", invResourceManager}, {"Logging", invLogging},
		{"SecretsTasksScheduler", invSecretsTasksScheduler}, {"DNS", invDNS}, {"ServiceDirectory", invServiceDirectory},
		{"FirewallPolicies", invFirewallPolicies}, {"Dataform", invDataform}, {"DomainMapping", invDomainMapping},
		{"Workflows", invWorkflows}, {"AppHub", invAppHub}, {"Monitoring", invMonitoring},
		{"ArtifactRegistry", invArtifactRegistry}, {"Eventarc", invEventarc}, {"VertexAI", invVertexAI},
	})
}

func invIAM(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvResourceManager)
	admin := iamAdmin(e.t, h)
	svc := iamREST(e.t, h)
	sa := newServiceAccount(e.t, h, e.project, "ak")
	key, err := admin.CreateServiceAccountKey(authed(t, h, ctx), &adminpb.CreateServiceAccountKeyRequest{Name: sa.GetName()})
	if err != nil {
		t.Fatalf("CreateServiceAccountKey: %v", err)
	}
	parent := "projects/" + e.project + "/locations/global"
	pool := parent + "/workloadIdentityPools/inv-pool"
	if _, err := svc.Projects.Locations.WorkloadIdentityPools.Create(parent, &iamv1.WorkloadIdentityPool{DisplayName: "before"}).
		WorkloadIdentityPoolId("inv-pool").Context(ctx).Do(); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	prov := pool + "/providers/inv-prov"
	if _, err := svc.Projects.Locations.WorkloadIdentityPools.Providers.Create(pool, &iamv1.WorkloadIdentityPoolProvider{
		Oidc: &iamv1.Oidc{IssuerUri: "https://idp.example.test"}, AttributeMapping: map[string]string{"google.subject": "assertion.sub"},
	}).WorkloadIdentityPoolProviderId("inv-prov").Context(ctx).Do(); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	e.later(func() {
		_, _ = svc.Projects.Locations.WorkloadIdentityPools.Providers.Delete(prov).Do()
		_, _ = svc.Projects.Locations.WorkloadIdentityPools.Delete(pool).Do()
	})
	// Google names a pool and its providers by project number.
	byNum := "//iam.googleapis.com/projects/" + e.number + "/locations/global/workloadIdentityPools/inv-pool"
	k, p, pr := "//iam.googleapis.com/"+key.GetName(), byNum, byNum+"/providers/inv-prov"
	return &invMade{
		assets: []invAsset{{k, "iam.googleapis.com/ServiceAccountKey", false, false}, {p, "iam.googleapis.com/WorkloadIdentityPool", false, false},
			{pr, "iam.googleapis.com/WorkloadIdentityPoolProvider", false, false}},
		update: func(ctx context.Context) error {
			if err := admin.DisableServiceAccountKey(ctx, &adminpb.DisableServiceAccountKeyRequest{Name: key.GetName()}); err != nil {
				return err
			}
			_, err := svc.Projects.Locations.WorkloadIdentityPools.Patch(pool, &iamv1.WorkloadIdentityPool{DisplayName: "after"}).
				UpdateMask("displayName").Context(ctx).Do()
			return err
		},
		updated: []string{k, p},
		remove: func(ctx context.Context) error {
			if err := admin.DeleteServiceAccountKey(ctx, &adminpb.DeleteServiceAccountKeyRequest{Name: key.GetName()}); err != nil {
				return err
			}
			if _, err := svc.Projects.Locations.WorkloadIdentityPools.Providers.Delete(prov).Context(ctx).Do(); err != nil {
				return err
			}
			_, err := svc.Projects.Locations.WorkloadIdentityPools.Delete(pool).Context(ctx).Do()
			return err
		},
		removed: []string{k, p, pr},
	}
}

func invResourceManager(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	rm := h.Endpoint(EnvResourceManager)
	tags := newTagClients(e.t, h)
	kop, err := tags.keys.CreateTagKey(ctx, &rmpb.CreateTagKeyRequest{TagKey: &rmpb.TagKey{Parent: "projects/" + e.project, ShortName: "invenv",
		Description: "before"}})
	if err != nil {
		t.Fatalf("CreateTagKey: %v", err)
	}
	key, err := kop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateTagKey: %v", err)
	}
	vop, err := tags.values.CreateTagValue(ctx, &rmpb.CreateTagValueRequest{TagValue: &rmpb.TagValue{Parent: key.GetName(), ShortName: "prod"}})
	if err != nil {
		t.Fatalf("CreateTagValue: %v", err)
	}
	val, err := vop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateTagValue: %v", err)
	}
	bop, err := tags.bindings.CreateTagBinding(ctx, &rmpb.CreateTagBindingRequest{TagBinding: &rmpb.TagBinding{
		Parent: "//cloudresourcemanager.googleapis.com/projects/" + e.number, TagValue: val.GetName()}})
	if err != nil {
		t.Fatalf("CreateTagBinding: %v", err)
	}
	binding, err := bop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateTagBinding: %v", err)
	}
	v3, err := crmv3.NewService(ctx, option.WithEndpoint("http://"+rm+"/"), option.WithoutAuthentication(), option.WithHTTPClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	lien, err := v3.Liens.Create(&crmv3.Lien{Parent: "projects/" + e.project, Restrictions: []string{"resourcemanager.projects.delete"},
		Reason: "asset inventory", Origin: "compat"}).Context(ctx).Do()
	if err != nil {
		t.Fatalf("Liens.Create: %v", err)
	}
	// A lien blocks the project's deletion: it goes first.
	e.later(func() { _, _ = v3.Liens.Delete(lien.Name).Do() })
	crm := "//cloudresourcemanager.googleapis.com/"
	b, k, l := crm+binding.GetName(), crm+key.GetName(), crm+lien.Name
	return &invMade{
		assets: []invAsset{{b, "cloudresourcemanager.googleapis.com/TagBinding", false, false}, {k, "cloudresourcemanager.googleapis.com/TagKey", false, false},
			{crm + val.GetName(), "cloudresourcemanager.googleapis.com/TagValue", false, false}, {l, "cloudresourcemanager.googleapis.com/Lien", false, false}},
		update: func(ctx context.Context) error {
			op, err := tags.keys.UpdateTagKey(ctx, &rmpb.UpdateTagKeyRequest{TagKey: &rmpb.TagKey{Name: key.GetName(), Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		updated: []string{k},
		remove: func(ctx context.Context) error {
			op, err := tags.bindings.DeleteTagBinding(ctx, &rmpb.DeleteTagBindingRequest{Name: binding.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				return err
			}
			_, err = v3.Liens.Delete(lien.Name).Context(ctx).Do()
			return err
		},
		removed: []string{b, l},
	}
}

func invLogging(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	svc := loggingJSONService(e.t, h)
	p := "projects/" + e.project
	num := "projects/" + e.number
	bucket, err := svc.Projects.Locations.Buckets.Create(p+"/locations/global", &logging.LogBucket{Description: "before", RetentionDays: 30}).
		BucketId("inv-bucket").Context(ctx).Do()
	if err != nil {
		t.Fatalf("Buckets.Create: %v", err)
	}
	sink, err := svc.Projects.Sinks.Create(p, &logging.LogSink{Name: "inv-sink", Filter: "severity>=ERROR",
		Destination: "logging.googleapis.com/" + bucket.Name}).Context(ctx).Do()
	if err != nil {
		t.Fatalf("Sinks.Create: %v", err)
	}
	q, err := svc.Projects.Locations.SavedQueries.Create(p+"/locations/global", &logging.SavedQuery{DisplayName: "Errors", Visibility: "PRIVATE",
		LoggingQuery: &logging.LoggingQuery{Filter: "severity>=ERROR"}}).SavedQueryId("inv-errors").Context(ctx).Do()
	if err != nil {
		t.Fatalf("SavedQueries.Create: %v", err)
	}
	e.later(func() {
		_, _ = svc.Projects.Sinks.Delete(p + "/sinks/inv-sink").Do()
		_, _ = svc.Projects.Locations.SavedQueries.Delete(q.Name).Do()
		_, _ = svc.Projects.Locations.Buckets.Delete(bucket.Name).Do()
	})
	lg := "//logging.googleapis.com/" + num
	bk, sk, sq, st := lg+"/locations/global/buckets/inv-bucket", lg+"/sinks/"+sink.Name, lg+"/locations/global/savedQueries/inv-errors", lg+"/settings"
	return &invMade{
		assets: []invAsset{{bk, "logging.googleapis.com/LogBucket", false, false}, {sk, "logging.googleapis.com/LogSink", false, false},
			{sq, "logging.googleapis.com/SavedQuery", false, false}, {st, "logging.googleapis.com/Settings", false, false}},
		update: func(ctx context.Context) error {
			if _, err := svc.Projects.Locations.Buckets.Patch(bucket.Name, &logging.LogBucket{Description: "after"}).UpdateMask("description").Context(ctx).Do(); err != nil {
				return err
			}
			if _, err := svc.Projects.Sinks.Patch(p+"/sinks/inv-sink", &logging.LogSink{Filter: "severity>=WARNING"}).UpdateMask("filter").Context(ctx).Do(); err != nil {
				return err
			}
			_, err := svc.Projects.Locations.SavedQueries.Patch(q.Name, &logging.SavedQuery{Description: "all errors"}).UpdateMask("description").Context(ctx).Do()
			return err
		},
		updated: []string{bk, sk, sq},
		remove: func(ctx context.Context) error {
			if _, err := svc.Projects.Sinks.Delete(p + "/sinks/inv-sink").Context(ctx).Do(); err != nil {
				return err
			}
			_, err := svc.Projects.Locations.SavedQueries.Delete(q.Name).Context(ctx).Do()
			return err
		},
		removed: []string{sk, sq},
	}
}

func invSecretsTasksScheduler(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvSecrets)
	h.Endpoint(EnvTasks)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_SCHEDULER", EnvScheduler)
	sm, tc, sc := secretsClient(e.t, h), tasksClient(e.t, h), schedulerClient(e.t, h)
	loc := "projects/" + e.project + "/locations/us-central1"
	sec, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/" + e.project, SecretId: "inv-secret",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{
			Automatic: &secretmanagerpb.Replication_Automatic{}}}}})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	q, err := tc.CreateQueue(ctx, &taskspb.CreateQueueRequest{Parent: loc, Queue: &taskspb.Queue{Name: loc + "/queues/inv-queue"}})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	job, err := sc.CreateJob(ctx, &schedulerpb.CreateJobRequest{Parent: loc, Job: &schedulerpb.Job{Name: loc + "/jobs/inv-job", Schedule: "0 0 1 1 *",
		Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{Uri: "http://127.0.0.1:1/none"}}}})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	e.later(func() {
		bg := context.Background()
		_ = sm.DeleteSecret(bg, &secretmanagerpb.DeleteSecretRequest{Name: sec.GetName()})
		_ = tc.DeleteQueue(bg, &taskspb.DeleteQueueRequest{Name: q.GetName()})
		_ = sc.DeleteJob(bg, &schedulerpb.DeleteJobRequest{Name: job.GetName()})
	})
	s := "//secretmanager.googleapis.com/" + sec.GetName()
	qn := "//cloudtasks.googleapis.com/projects/" + e.number + "/locations/us-central1/queues/inv-queue"
	j := "//cloudscheduler.googleapis.com/" + job.GetName()
	return &invMade{
		assets: []invAsset{{s, "secretmanager.googleapis.com/Secret", false, false}, {qn, "cloudtasks.googleapis.com/Queue", false, false},
			{j, "cloudscheduler.googleapis.com/Job", false, false}},
		update: func(ctx context.Context) error {
			if _, err := sm.UpdateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{Secret: &secretmanagerpb.Secret{Name: sec.GetName(),
				Labels: map[string]string{"stage": "after"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}}); err != nil {
				return err
			}
			if _, err := tc.UpdateQueue(ctx, &taskspb.UpdateQueueRequest{Queue: &taskspb.Queue{Name: q.GetName(),
				RateLimits: &taskspb.RateLimits{MaxDispatchesPerSecond: 7}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"rate_limits.max_dispatches_per_second"}}}); err != nil {
				return err
			}
			_, err := sc.UpdateJob(ctx, &schedulerpb.UpdateJobRequest{Job: &schedulerpb.Job{Name: job.GetName(), Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			return err
		},
		updated: []string{s, qn, j},
		remove: func(ctx context.Context) error {
			if err := sm.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: sec.GetName()}); err != nil {
				return err
			}
			if err := tc.DeleteQueue(ctx, &taskspb.DeleteQueueRequest{Name: q.GetName()}); err != nil {
				return err
			}
			return sc.DeleteJob(ctx, &schedulerpb.DeleteJobRequest{Name: job.GetName()})
		},
		removed: []string{s, qn, j},
	}
}

func invDNS(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	svc := dnsClient(e.t, h)
	dn := "inv-" + e.project + ".example.com."
	z, err := svc.ManagedZones.Create(e.project, &dnsv1.ManagedZone{Name: "inv-zone", DnsName: dn,
		Description: "before"}).Context(ctx).Do()
	if err != nil {
		t.Fatalf("ManagedZones.Create: %v", err)
	}
	e.later(func() { dnsDeleteZone(svc, e.project, "inv-zone") })
	// A record set, a response policy and its rule (#2350, round 5).
	www := "www." + dn
	if _, err := svc.ResourceRecordSets.Create(e.project, "inv-zone", &dnsv1.ResourceRecordSet{Name: www, Type: "A", Ttl: 300,
		Rrdatas: []string{"192.0.2.10"}}).Context(ctx).Do(); err != nil {
		t.Fatalf("ResourceRecordSets.Create: %v", err)
	}
	if _, err := svc.ResponsePolicies.Create(e.project, &dnsv1.ResponsePolicy{ResponsePolicyName: "inv-rp", Description: "before"}).Context(ctx).Do(); err != nil {
		t.Fatalf("ResponsePolicies.Create: %v", err)
	}
	e.later(func() {
		_ = svc.ResponsePolicyRules.Delete(e.project, "inv-rp", "blocked").Do()
		_ = svc.ResponsePolicies.Delete(e.project, "inv-rp").Do()
	})
	if _, err := svc.ResponsePolicyRules.Create(e.project, "inv-rp", &dnsv1.ResponsePolicyRule{RuleName: "blocked", DnsName: "blocked.example.com.",
		LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: "blocked.example.com.", Type: "A", Ttl: 60,
			Rrdatas: []string{"192.0.2.99"}}}}}).Context(ctx).Do(); err != nil {
		t.Fatalf("ResponsePolicyRules.Create: %v", err)
	}
	n := "//dns.googleapis.com/projects/" + e.project + "/managedZones/" + strconv.FormatUint(z.Id, 10)
	g := "//dns.googleapis.com/projects/" + e.number + "/locations/global/"
	rr := g + "managedZones/" + strconv.FormatUint(z.Id, 10) + "/rrsets/" + www + "/A"
	rp := g + "responsePolicies/inv-rp"
	rule := rp + "/rules/blocked"
	return &invMade{
		assets: []invAsset{{n, "dns.googleapis.com/ManagedZone", false, false}, {rr, "dns.googleapis.com/ResourceRecordSet", false, false},
			{rp, "dns.googleapis.com/ResponsePolicy", false, false}, {rule, "dns.googleapis.com/ResponsePolicyRule", false, false}},
		update: func(ctx context.Context) error {
			if _, err := svc.ManagedZones.Patch(e.project, "inv-zone", &dnsv1.ManagedZone{Description: "after"}).Context(ctx).Do(); err != nil {
				return err
			}
			if _, err := svc.ResourceRecordSets.Patch(e.project, "inv-zone", www, "A", &dnsv1.ResourceRecordSet{Name: www, Type: "A", Ttl: 600,
				Rrdatas: []string{"192.0.2.11"}}).Context(ctx).Do(); err != nil {
				return err
			}
			if _, err := svc.ResponsePolicies.Patch(e.project, "inv-rp", &dnsv1.ResponsePolicy{Description: "after"}).Context(ctx).Do(); err != nil {
				return err
			}
			_, err := svc.ResponsePolicyRules.Patch(e.project, "inv-rp", "blocked", &dnsv1.ResponsePolicyRule{DnsName: "blocked.example.com.",
				LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: "blocked.example.com.", Type: "A", Ttl: 60,
					Rrdatas: []string{"192.0.2.98"}}}}}).Context(ctx).Do()
			return err
		},
		updated: []string{n, rr, rp, rule},
		remove: func(ctx context.Context) error {
			if _, err := svc.ResourceRecordSets.Delete(e.project, "inv-zone", www, "A").Context(ctx).Do(); err != nil {
				return err
			}
			if err := svc.ResponsePolicyRules.Delete(e.project, "inv-rp", "blocked").Context(ctx).Do(); err != nil {
				return err
			}
			if err := svc.ResponsePolicies.Delete(e.project, "inv-rp").Context(ctx).Do(); err != nil {
				return err
			}
			return svc.ManagedZones.Delete(e.project, "inv-zone").Context(ctx).Do()
		},
		removed: []string{n, rr, rp, rule},
	}
}

func invServiceDirectory(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	reg := sdClients(e.t, h)["grpc"].reg
	loc := "projects/" + e.project + "/locations/us-central1"
	ns := loc + "/namespaces/inv-ns"
	if _, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: loc, NamespaceId: "inv-ns", Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	e.later(func() { _ = reg.DeleteNamespace(context.Background(), &sdpb.DeleteNamespaceRequest{Name: ns}) })
	if _, err := reg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web", Service: &sdpb.Service{}}); err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	ep := ns + "/services/web/endpoints/a"
	if _, err := reg.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: ns + "/services/web", EndpointId: "a",
		Endpoint: &sdpb.Endpoint{Address: "10.70.0.9", Port: 8080}}); err != nil {
		t.Fatalf("CreateEndpoint: %v", err)
	}
	sd := "//servicedirectory.googleapis.com/"
	nsName := sd + "projects/" + e.number + "/locations/us-central1/namespaces/inv-ns"
	svcName, epName := sd+ns+"/services/web", sd+ep
	return &invMade{
		assets: []invAsset{{nsName, "servicedirectory.googleapis.com/Namespace", false, false}, {svcName, "servicedirectory.googleapis.com/Service", false, false},
			{epName, "servicedirectory.googleapis.com/Endpoint", false, false}},
		update: func(ctx context.Context) error {
			_, err := reg.UpdateEndpoint(ctx, &sdpb.UpdateEndpointRequest{Endpoint: &sdpb.Endpoint{Name: ep, Port: 9090},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"port"}}})
			return err
		},
		updated: []string{epName},
		remove: func(ctx context.Context) error {
			return reg.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: ns})
		},
		removed: []string{nsName, svcName, epName},
	}
}

func invFirewallPolicies(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	opts := computeOpts(e.t, h)
	gfp, err := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	ofp, err := computeapi.NewFirewallPoliciesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, gfp.Close)
	keepClient(e, ofp.Close)
	wait := func(op *computeapi.Operation, err error) error {
		if err != nil {
			return err
		}
		return op.Wait(ctx)
	}
	if err := wait(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: e.project, FirewallPolicyResource: &computepb.FirewallPolicy{
		Name: proto.String("inv-net"), Description: proto.String("before")}})); err != nil {
		t.Fatalf("insert the network policy: %v", err)
	}
	e.later(func() {
		_, _ = gfp.Delete(context.Background(), &computepb.DeleteNetworkFirewallPolicyRequest{Project: e.project, FirewallPolicy: "inv-net"})
	})
	if err := wait(ofp.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(e.folder), FirewallPolicyResource: &computepb.FirewallPolicy{
		ShortName: proto.String("inv-folder"), Description: proto.String("folder")}})); err != nil {
		t.Fatalf("insert the folder's policy: %v", err)
	}
	it := ofp.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String(e.folder)})
	org, err := it.Next()
	if err != nil {
		t.Fatalf("list the folder's policies: %v", err)
	}
	orgID := org.GetName()
	e.later(func() {
		_, _ = ofp.Delete(context.Background(), &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: orgID})
	})
	net := "//compute.googleapis.com/projects/" + e.project + "/global/firewallPolicies/inv-net"
	hier := "//compute.googleapis.com/locations/global/firewallPolicies/" + orgID
	return &invMade{
		assets: []invAsset{{net, "compute.googleapis.com/FirewallPolicy", false, false}, {hier, "compute.googleapis.com/FirewallPolicy", true, false}},
		update: func(ctx context.Context) error {
			if err := wait(gfp.Patch(ctx, &computepb.PatchNetworkFirewallPolicyRequest{Project: e.project, FirewallPolicy: "inv-net",
				FirewallPolicyResource: &computepb.FirewallPolicy{Description: proto.String("after")}})); err != nil {
				return err
			}
			return wait(ofp.Patch(ctx, &computepb.PatchFirewallPolicyRequest{FirewallPolicy: orgID,
				FirewallPolicyResource: &computepb.FirewallPolicy{Description: proto.String("after")}}))
		},
		updated: []string{net, hier},
		remove: func(ctx context.Context) error {
			if err := wait(gfp.Delete(ctx, &computepb.DeleteNetworkFirewallPolicyRequest{Project: e.project, FirewallPolicy: "inv-net"})); err != nil {
				return err
			}
			return wait(ofp.Delete(ctx, &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: orgID}))
		},
		removed: []string{net, hier},
	}
}

func invDataform(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := dataformBetaClients(e.t, h)["grpc"]
	parent := "projects/" + e.project + "/locations/us-central1"
	repo, err := c.CreateRepository(ctx, &b1pb.CreateRepositoryRequest{Parent: parent, RepositoryId: "inv-repo",
		Repository: &b1pb.Repository{Labels: map[string]string{"stage": "before"}}})
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	ws, err := c.CreateWorkspace(ctx, &b1pb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "inv-ws", Workspace: &b1pb.Workspace{}})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	rc, err := c.CreateReleaseConfig(ctx, &b1pb.CreateReleaseConfigRequest{Parent: repo.GetName(), ReleaseConfigId: "inv-rc",
		ReleaseConfig: &b1pb.ReleaseConfig{GitCommitish: "main"}})
	if err != nil {
		t.Fatalf("CreateReleaseConfig: %v", err)
	}
	e.later(func() {
		_ = c.DeleteRepository(context.Background(), &b1pb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
	})
	df := "//dataform.googleapis.com/"
	r, w, rcn := df+repo.GetName(), df+ws.GetName(), df+rc.GetName()
	return &invMade{
		assets: []invAsset{{r, "dataform.googleapis.com/Repository", false, false}, {w, "dataform.googleapis.com/Workspace", false, false},
			{rcn, "dataform.googleapis.com/ReleaseConfig", false, false}},
		update: func(ctx context.Context) error {
			_, err := c.UpdateRepository(ctx, &b1pb.UpdateRepositoryRequest{Repository: &b1pb.Repository{Name: repo.GetName(),
				Labels: map[string]string{"stage": "after"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			return err
		},
		updated: []string{r},
		remove: func(ctx context.Context) error {
			return c.DeleteRepository(ctx, &b1pb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
		},
		removed: []string{r, w, rcn},
	}
}

func invDomainMapping(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := runV1Client(e.t, h)
	runV1Service(e.t, c, e.project, "inv-dm")
	ns := "namespaces/" + e.project
	domain := "inv.cloudburrow-test.example.com"
	loc := map[string]string{"cloud.googleapis.com/location": "us-central1"}
	if _, err := c.Namespaces.Domainmappings.Create(ns, &runv1.DomainMapping{ApiVersion: "domains.cloudrun.com/v1", Kind: "DomainMapping",
		Metadata: &runv1.ObjectMeta{Name: domain, Labels: loc},
		Spec:     &runv1.DomainMappingSpec{RouteName: "inv-dm", CertificateMode: "NONE"}}).Context(ctx).Do(); err != nil {
		t.Fatalf("Domainmappings.Create: %v", err)
	}
	e.later(func() { _, _ = c.Namespaces.Domainmappings.Delete(ns + "/domainmappings/" + domain).Do() })
	n := "//run.googleapis.com/projects/" + e.project + "/locations/us-central1/domainmappings/" + domain
	return &invMade{
		assets: []invAsset{{n, "run.googleapis.com/DomainMapping", false, false}},
		remove: func(ctx context.Context) error {
			_, err := c.Namespaces.Domainmappings.Delete(ns + "/domainmappings/" + domain).Context(ctx).Do()
			return err
		},
		removed: []string{n},
	}
}

func invWorkflows(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	w := workflowsClients(e.t, h)
	parent := "projects/" + e.project + "/locations/us-central1"
	src := "main:\n  steps:\n    - done:\n        return: 1\n"
	op, err := w.wf.CreateWorkflow(ctx, &workflowspb.CreateWorkflowRequest{Parent: parent, WorkflowId: "inv-wf",
		Workflow: &workflowspb.Workflow{Description: "before", SourceCode: &workflowspb.Workflow_SourceContents{SourceContents: src}}})
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	wf, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	e.later(func() {
		_, _ = w.wf.DeleteWorkflow(context.Background(), &workflowspb.DeleteWorkflowRequest{Name: wf.GetName()})
	})
	n := "//workflows.googleapis.com/" + wf.GetName()
	return &invMade{
		assets: []invAsset{{n, "workflows.googleapis.com/Workflow", false, false}},
		update: func(ctx context.Context) error {
			op, err := w.wf.UpdateWorkflow(ctx, &workflowspb.UpdateWorkflowRequest{Workflow: &workflowspb.Workflow{Name: wf.GetName(), Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := w.wf.DeleteWorkflow(ctx, &workflowspb.DeleteWorkflowRequest{Name: wf.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}

func invAppHub(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := appHubClients(e.t, h)["grpc"]
	parent := "projects/" + e.project + "/locations/global"
	op, err := c.CreateApplication(ctx, &apphubpb.CreateApplicationRequest{Parent: parent, ApplicationId: "inv-app",
		Application: &apphubpb.Application{DisplayName: "before", Scope: &apphubpb.Scope{Type: apphubpb.Scope_GLOBAL}}})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	app, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	e.later(func() {
		_, _ = c.DeleteApplication(context.Background(), &apphubpb.DeleteApplicationRequest{Name: app.GetName()})
	})
	n := "//apphub.googleapis.com/" + app.GetName()
	return &invMade{
		assets: []invAsset{{n, "apphub.googleapis.com/Application", false, false}},
		update: func(ctx context.Context) error {
			op, err := c.UpdateApplication(ctx, &apphubpb.UpdateApplicationRequest{Application: &apphubpb.Application{Name: app.GetName(),
				DisplayName: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := c.DeleteApplication(ctx, &apphubpb.DeleteApplicationRequest{Name: app.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}

func invMonitoring(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := h.Endpoint(EnvMonitoring)
	ac, err := monitoring.NewAlertPolicyClient(ctx, vertexOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ac.Close)
	p, err := ac.CreateAlertPolicy(ctx, &monitoringpb.CreateAlertPolicyRequest{Name: "projects/" + e.project, AlertPolicy: &monitoringpb.AlertPolicy{
		DisplayName: "before", Combiner: monitoringpb.AlertPolicy_OR,
		Conditions: []*monitoringpb.AlertPolicy_Condition{{DisplayName: "c", Condition: &monitoringpb.AlertPolicy_Condition_ConditionThreshold{
			ConditionThreshold: &monitoringpb.AlertPolicy_Condition_MetricThreshold{
				Filter:     `metric.type="custom.googleapis.com/inv" AND resource.type="global"`,
				Comparison: monitoringpb.ComparisonType_COMPARISON_GT, ThresholdValue: 1, Duration: durationpb.New(0)}}}}}})
	if err != nil {
		t.Fatalf("CreateAlertPolicy: %v", err)
	}
	e.later(func() {
		_ = ac.DeleteAlertPolicy(context.Background(), &monitoringpb.DeleteAlertPolicyRequest{Name: p.GetName()})
	})
	n := "//monitoring.googleapis.com/" + p.GetName()
	return &invMade{
		assets: []invAsset{{n, "monitoring.googleapis.com/AlertPolicy", false, false}},
		update: func(ctx context.Context) error {
			_, err := ac.UpdateAlertPolicy(ctx, &monitoringpb.UpdateAlertPolicyRequest{AlertPolicy: &monitoringpb.AlertPolicy{Name: p.GetName(),
				DisplayName: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			return ac.DeleteAlertPolicy(ctx, &monitoringpb.DeleteAlertPolicyRequest{Name: p.GetName()})
		},
		removed: []string{n},
	}
}

func invArtifactRegistry(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	ar, _ := arClient(e.t, h)
	parent := "projects/" + e.project + "/locations/us-central1"
	op, err := ar.CreateRepository(ctx, &arpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "inv-repo",
		Repository: &arpb.Repository{Format: arpb.Repository_DOCKER, Description: "before"}})
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	repo, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	e.later(func() {
		if op, err := ar.DeleteRepository(context.Background(), &arpb.DeleteRepositoryRequest{Name: repo.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	n := "//artifactregistry.googleapis.com/" + repo.GetName()
	return &invMade{
		assets: []invAsset{{n, "artifactregistry.googleapis.com/Repository", false, false}},
		update: func(ctx context.Context) error {
			_, err := ar.UpdateRepository(ctx, &arpb.UpdateRepositoryRequest{Repository: &arpb.Repository{Name: repo.GetName(), Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := ar.DeleteRepository(ctx, &arpb.DeleteRepositoryRequest{Name: repo.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}

func invEventarc(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	ec, err := eventarc.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ec.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	op, err := ec.CreateChannel(ctx, &eventarcpb.CreateChannelRequest{Parent: parent, ChannelId: "inv-channel", Channel: &eventarcpb.Channel{}})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	ch, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	e.later(func() {
		if op, err := ec.DeleteChannel(context.Background(), &eventarcpb.DeleteChannelRequest{Name: ch.GetName()}); err == nil {
			_, _ = op.Wait(context.Background())
		}
	})
	n := "//eventarc.googleapis.com/" + ch.GetName()
	return &invMade{
		assets: []invAsset{{n, "eventarc.googleapis.com/Channel", false, false}},
		remove: func(ctx context.Context) error {
			op, err := ec.DeleteChannel(ctx, &eventarcpb.DeleteChannelRequest{Name: ch.GetName()})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}

func invVertexAI(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	dc, err := aiplatform.NewDatasetClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, dc.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	op, err := dc.CreateDataset(ctx, &aiplatformpb.CreateDatasetRequest{Parent: parent, Dataset: &aiplatformpb.Dataset{
		DisplayName: "before", MetadataSchemaUri: dsSchema + "metadata/image_1.0.0.yaml"}})
	if err != nil {
		t.Fatalf("CreateDataset: %v", err)
	}
	ds, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateDataset: %v", err)
	}
	e.later(func() {
		if op, err := dc.DeleteDataset(context.Background(), &aiplatformpb.DeleteDatasetRequest{Name: ds.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	n := "//aiplatform.googleapis.com/" + projectByNumberName(ds.GetName(), e)
	return &invMade{
		assets: []invAsset{{n, "aiplatform.googleapis.com/Dataset", false, false}},
		update: func(ctx context.Context) error {
			_, err := dc.UpdateDataset(ctx, &aiplatformpb.UpdateDatasetRequest{Dataset: &aiplatformpb.Dataset{Name: ds.GetName(), DisplayName: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := dc.DeleteDataset(ctx, &aiplatformpb.DeleteDatasetRequest{Name: ds.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}

// projectByNumberName is a resource name with its project by number, as
// Google's resource name format names Vertex AI's.
func projectByNumberName(name string, e invEnv) string {
	if rest, ok := cutPrefix(name, "projects/"+e.project+"/"); ok {
		return "projects/" + e.number + "/" + rest
	}
	return name
}

func cutPrefix(s, p string) (string, bool) {
	if len(s) >= len(p) && s[:len(p)] == p {
		return s[len(p):], true
	}
	return s, false
}

var _ = fmt.Sprint
