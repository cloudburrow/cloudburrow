//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/bigquery"
	taskspb "cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/orgpolicy/apiv2/orgpolicypb"
	schedulerpb "cloud.google.com/go/scheduler/apiv1/schedulerpb"
	secretmanagerpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
)

// Cloud Asset Inventory round 2 (#2366): queryAssets over the instance's
// BigQuery, batchGetEffectiveIamPolicies, analyzeMove, the three
// analyzeOrgPolic* methods and the sources of more products, through
// cloud.google.com/go/asset/apiv1 and gcloud asset.

const assetOrg = "organizations/100000000001"

// TestCloudAsset2366QueryAssets (crossservice: Resource Manager with
// BigQuery): queryAssets runs GoogleSQL over STANDARD_METADATA and a
// table per asset type, pages a result by its job reference, writes it
// to a BigQuery table with Google's write dispositions, and refuses what
// is not a SELECT.
// covers: google.cloud.asset.v1.AssetService/QueryAssets
func TestCloudAsset2366QueryAssets(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvBigQuery)
	h.Endpoint(EnvMetadata)
	bq, bqProject := bigqueryClient(t, h)
	ctx := h.ContextWithin(3 * time.Minute)
	c := assetClient(t, h, rmEndpoint)
	ds := fmt.Sprintf("asset_query_%d", time.Now().UnixNano()%1e9)
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = bq.Dataset(ds).DeleteWithContents(cctx)
	})
	for _, tb := range []string{"t1", "t2"} {
		if err := bq.Dataset(ds).Table(tb).Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{{Name: "x", Type: bigquery.StringFieldType}}}); err != nil {
			t.Fatal(err)
		}
	}
	parent := "projects/" + bqProject
	query := func(req *assetpb.QueryAssetsRequest) (*assetpb.QueryAssetsResponse, error) {
		req.Parent = parent
		return c.QueryAssets(ctx, req)
	}
	stmt := func(s string) *assetpb.QueryAssetsRequest_Statement {
		return &assetpb.QueryAssetsRequest_Statement{Statement: s}
	}
	cell := func(row map[string]any, i int) string {
		f, _ := row["f"].([]any)
		if i >= len(f) {
			return ""
		}
		return fmt.Sprint(f[i].(map[string]any)["v"])
	}
	prefix := "//bigquery.googleapis.com/projects/" + bqProject + "/datasets/" + ds
	resp, err := query(&assetpb.QueryAssetsRequest{Query: stmt("SELECT name, assetType FROM STANDARD_METADATA WHERE STARTS_WITH(name, '" + prefix +
		"') ORDER BY name"), PageSize: 2})
	if err != nil {
		t.Fatalf("QueryAssets: %v", err)
	}
	res := resp.GetQueryResult()
	if !resp.GetDone() || len(resp.GetJobReference()) != 64 || res.GetTotalRows() != 3 || len(res.GetRows()) != 2 || res.GetNextPageToken() == "" {
		t.Fatalf("first page = %v", resp)
	}
	if f := res.GetSchema().GetFields(); len(f) != 2 || f[0].GetField() != "name" || f[0].GetType() != "STRING" {
		t.Errorf("schema = %v", res.GetSchema())
	}
	got := []string{cell(res.GetRows()[0].AsMap(), 0), cell(res.GetRows()[1].AsMap(), 0)}
	next, err := query(&assetpb.QueryAssetsRequest{Query: &assetpb.QueryAssetsRequest_JobReference{JobReference: resp.GetJobReference()},
		PageToken: res.GetNextPageToken(), PageSize: 2})
	if err != nil {
		t.Fatalf("the next page: %v", err)
	}
	if rows := next.GetQueryResult().GetRows(); len(rows) != 1 || next.GetQueryResult().GetNextPageToken() != "" {
		t.Fatalf("the last page = %v", next)
	} else {
		got = append(got, cell(rows[0].AsMap(), 0))
	}
	if want := []string{prefix, prefix + "/tables/t1", prefix + "/tables/t2"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("rows = %v, want %v", got, want)
	}

	// The asset type's own table, its resource.data the API's dataset.
	resp, err = query(&assetpb.QueryAssetsRequest{Query: stmt("SELECT resource.data.datasetReference.datasetId AS id, resource.location AS loc " +
		"FROM bigquery_googleapis_com_Dataset WHERE resource.data.datasetReference.datasetId = '" + ds + "'")})
	if err != nil {
		t.Fatalf("the per-type table: %v", err)
	}
	if rows := resp.GetQueryResult().GetRows(); len(rows) != 1 || cell(rows[0].AsMap(), 0) != ds {
		t.Errorf("the per-type rows = %v", resp.GetQueryResult())
	}

	// Into a table: WRITE_EMPTY refuses a filled one, WRITE_APPEND adds.
	out := func(disp string) error {
		_, err := query(&assetpb.QueryAssetsRequest{Query: stmt("SELECT name FROM STANDARD_METADATA WHERE name = '" + prefix + "'"),
			OutputConfig: &assetpb.QueryAssetsOutputConfig{BigqueryDestination: &assetpb.QueryAssetsOutputConfig_BigQueryDestination{
				Dataset: parent + "/datasets/" + ds, Table: "out", WriteDisposition: disp}}})
		return err
	}
	if err := out(""); err != nil {
		t.Fatalf("into a new table: %v", err)
	}
	if err := out("WRITE_EMPTY"); err == nil {
		t.Error("WRITE_EMPTY into a filled table was not refused")
	}
	if err := out("WRITE_APPEND"); err != nil {
		t.Fatalf("WRITE_APPEND: %v", err)
	}
	if r := bqRows(t, bq, "SELECT name FROM `"+bqProject+"."+ds+".out`"); len(r) != 2 {
		t.Errorf("the output table = %v", r)
	}

	if _, err := query(&assetpb.QueryAssetsRequest{Query: stmt("DELETE FROM STANDARD_METADATA WHERE true")}); !isCode(err, 400) {
		t.Errorf("a DELETE: %v; want INVALID_ARGUMENT", err)
	}
	if _, err := query(&assetpb.QueryAssetsRequest{Query: stmt("SELECT nope FROM STANDARD_METADATA")}); !isCode(err, 400) {
		t.Errorf("an unknown column: %v; want INVALID_ARGUMENT", err)
	}
}

// TestCloudAsset2366MoreSources (crossservice): Secret Manager's secrets
// and versions, Cloud Tasks' queues, Cloud Scheduler's jobs and Cloud
// Logging's sinks are assets of Google's types and names, each listed
// through its own official client and found by ListAssets and
// SearchAllResources.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestCloudAsset2366MoreSources(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_SCHEDULER", EnvScheduler)
	ctx := h.Context()
	f := newAssetFixture(t, h, rmEndpoint, "ams-")
	p := f.project
	loc := "projects/" + p + "/locations/us-central1"

	sm := secretsClient(t, h)
	sec, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/" + p, SecretId: "inv-secret",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{
			Automatic: &secretmanagerpb.Replication_Automatic{}}}, Labels: map[string]string{"env": "inv"}}})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: sec.GetName()})
	})
	ver, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.GetName(),
		Payload: &secretmanagerpb.SecretPayload{Data: []byte("x")}})
	if err != nil {
		t.Fatalf("AddSecretVersion: %v", err)
	}
	tc := tasksClient(t, h)
	q, err := tc.CreateQueue(ctx, &taskspb.CreateQueueRequest{Parent: loc, Queue: &taskspb.Queue{Name: loc + "/queues/inv-queue"}})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	t.Cleanup(func() { _ = tc.DeleteQueue(context.Background(), &taskspb.DeleteQueueRequest{Name: q.GetName()}) })
	sc := schedulerClient(t, h)
	job, err := sc.CreateJob(ctx, &schedulerpb.CreateJobRequest{Parent: loc, Job: &schedulerpb.Job{Name: loc + "/jobs/inv-job", Schedule: "0 0 1 1 *",
		Target: &schedulerpb.Job_HttpTarget{HttpTarget: &schedulerpb.HttpTarget{Uri: "http://127.0.0.1:1/none"}}}})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	t.Cleanup(func() { _ = sc.DeleteJob(context.Background(), &schedulerpb.DeleteJobRequest{Name: job.GetName()}) })
	lc := loggingConfigClient(t, h)
	sink, err := lc.CreateSink(ctx, &loggingpb.CreateSinkRequest{Parent: "projects/" + p, Sink: &loggingpb.LogSink{Name: "inv-sink",
		Destination: "logging.googleapis.com/projects/" + p + "/locations/global/buckets/_Default", Filter: "severity>=ERROR"}})
	if err != nil {
		t.Fatalf("CreateSink: %v", err)
	}
	t.Cleanup(func() {
		_ = lc.DeleteSink(context.Background(), &loggingpb.DeleteSinkRequest{SinkName: "projects/" + p + "/sinks/inv-sink"})
	})

	c := assetClient(t, h, rmEndpoint)
	// Google names a queue and a sink by project number.
	num := assetProjectNumber(t, h, rmEndpoint, p)
	queue := "//cloudtasks.googleapis.com/projects/" + num + "/locations/us-central1/queues/" + q.GetName()[strings.LastIndex(q.GetName(), "/")+1:]
	types := []string{"secretmanager.googleapis.com/Secret", "secretmanager.googleapis.com/SecretVersion", "cloudtasks.googleapis.com/Queue",
		"cloudscheduler.googleapis.com/Job", "logging.googleapis.com/LogSink"}
	assets := listAssets(t, c, &assetpb.ListAssetsRequest{Parent: "projects/" + p, AssetTypes: types, ContentType: assetpb.ContentType_RESOURCE})
	want := map[string]string{
		"//secretmanager.googleapis.com/" + sec.GetName(): types[0],
		"//secretmanager.googleapis.com/" + ver.GetName(): types[1],
		queue: types[2],
		"//cloudscheduler.googleapis.com/" + job.GetName():                      types[3],
		"//logging.googleapis.com/projects/" + num + "/sinks/" + sink.GetName(): types[4],
	}
	for name, typ := range want {
		a := assetNamed(assets, name)
		if a == nil {
			t.Errorf("no asset %s among %d", name, len(assets))
			continue
		}
		if a.GetAssetType() != typ || a.GetResource().GetData() == nil || len(a.GetAncestors()) < 2 {
			t.Errorf("%s = %v", name, a)
		}
	}
	if a := assetNamed(assets, "//secretmanager.googleapis.com/"+sec.GetName()); a != nil {
		if a.GetResource().GetData().GetFields()["labels"].GetStructValue().GetFields()["env"].GetStringValue() != "inv" {
			t.Errorf("the secret's data = %v", a.GetResource().GetData())
		}
	}
	if a := assetNamed(assets, "//secretmanager.googleapis.com/"+ver.GetName()); a != nil && a.GetResource().GetParent() != "//secretmanager.googleapis.com/"+sec.GetName() {
		t.Errorf("the version's parent = %q", a.GetResource().GetParent())
	}
	if a := assetNamed(assets, queue); a != nil && a.GetResource().GetLocation() != "us-central1" {
		t.Errorf("the queue's location = %q", a.GetResource().GetLocation())
	}
	found := searchResources(t, c, &assetpb.SearchAllResourcesRequest{Scope: "projects/" + p, AssetTypes: []string{"cloudtasks.googleapis.com/Queue"}})
	if len(found) != 1 || found[0].GetName() != queue {
		t.Errorf("search = %v", found)
	}
}

// TestCloudAsset2366Analysis (storage: Resource Manager alone):
// batchGetEffectiveIamPolicies gives each resource's policies up to the
// scope; analyzeMove of a project out of its folder warns of the folder's
// grants and organization policies it loses, BASIC is the blockers alone
// and a move to its own parent is blocked; analyzeOrgPolicies,
// analyzeOrgPolicyGovernedContainers and analyzeOrgPolicyGovernedAssets
// give the folder's enforced policy, consolidated with the organization's,
// on the folder, its project and the project's service account.
// covers: google.cloud.asset.v1.AssetService/BatchGetEffectiveIamPolicies
// covers: google.cloud.asset.v1.AssetService/AnalyzeMove
// covers: google.cloud.asset.v1.AssetService/AnalyzeOrgPolicies
// covers: google.cloud.asset.v1.AssetService/AnalyzeOrgPolicyGovernedContainers
// covers: google.cloud.asset.v1.AssetService/AnalyzeOrgPolicyGovernedAssets
func TestCloudAsset2366Analysis(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	ctx := h.Context()
	f := newAssetFixture(t, h, rmEndpoint, "aan-")
	num := assetProjectNumber(t, h, rmEndpoint, f.project)
	c := assetClient(t, h, rmEndpoint)
	op := orgPolicyClients(t, h)["rest"]
	enforce := &orgpolicypb.PolicySpec{Rules: []*orgpolicypb.PolicySpec_PolicyRule{{Kind: &orgpolicypb.PolicySpec_PolicyRule_Enforce{Enforce: true}}}}
	setOrgPolicy(t, h, op, f.folder, "iam.disableServiceAccountKeyCreation", enforce)
	folderFull := "//cloudresourcemanager.googleapis.com/" + f.folder
	projFull := "//cloudresourcemanager.googleapis.com/projects/" + num
	saFull := "//iam.googleapis.com/projects/" + f.project + "/serviceAccounts/" + f.sa

	eff, err := c.BatchGetEffectiveIamPolicies(ctx, &assetpb.BatchGetEffectiveIamPoliciesRequest{Scope: f.folder, Names: []string{saFull}})
	if err != nil {
		t.Fatalf("BatchGetEffectiveIamPolicies: %v", err)
	}
	var attached []string
	for _, p := range eff.GetPolicyResults()[0].GetPolicies() {
		attached = append(attached, p.GetAttachedResource())
	}
	if len(attached) < 2 || attached[len(attached)-2] != projFull || attached[len(attached)-1] != folderFull {
		t.Errorf("effective policies attached to %v; want the project's then the folder's", attached)
	}
	names := make([]string, 21)
	for i := range names {
		names[i] = saFull
	}
	if _, err := c.BatchGetEffectiveIamPolicies(ctx, &assetpb.BatchGetEffectiveIamPoliciesRequest{Scope: f.folder, Names: names}); !isCode(err, 400) {
		t.Errorf("21 names: %v; want INVALID_ARGUMENT", err)
	}

	mv, err := c.AnalyzeMove(ctx, &assetpb.AnalyzeMoveRequest{Resource: "projects/" + f.project, DestinationParent: assetOrg})
	if err != nil {
		t.Fatalf("AnalyzeMove: %v", err)
	}
	var warnings []string
	for _, m := range mv.GetMoveAnalysis() {
		if len(m.GetAnalysis().GetBlockers()) > 0 {
			t.Errorf("blockers moving to the organization: %v", m)
		}
		for _, w := range m.GetAnalysis().GetWarnings() {
			warnings = append(warnings, w.GetDetail())
		}
	}
	all := strings.Join(warnings, "\n")
	if !strings.Contains(all, "roles/secretmanager.secretAccessor") || !strings.Contains(all, "constraints/iam.disableServiceAccountKeyCreation") {
		t.Errorf("warnings = %s", all)
	}
	mv, err = c.AnalyzeMove(ctx, &assetpb.AnalyzeMoveRequest{Resource: "projects/" + f.project, DestinationParent: f.folder,
		View: assetpb.AnalyzeMoveRequest_BASIC})
	if err != nil || len(mv.GetMoveAnalysis()) != 1 || len(mv.GetMoveAnalysis()[0].GetAnalysis().GetBlockers()) != 1 {
		t.Errorf("BASIC into its own folder = %v, %v", mv, err)
	}
	if _, err := c.AnalyzeMove(ctx, &assetpb.AnalyzeMoveRequest{Resource: "projects/" + f.project, DestinationParent: "projects/x"}); !isCode(err, 400) {
		t.Errorf("a project destination: %v; want INVALID_ARGUMENT", err)
	}

	constraint := "constraints/iam.disableServiceAccountKeyCreation"
	it := c.AnalyzeOrgPolicies(ctx, &assetpb.AnalyzeOrgPoliciesRequest{Scope: assetOrg, Constraint: constraint,
		Filter: `consolidated_policy.attached_resource="` + folderFull + `"`})
	r, err := it.Next()
	if err != nil {
		t.Fatalf("AnalyzeOrgPolicies: %v", err)
	}
	if !r.GetConsolidatedPolicy().GetRules()[0].GetEnforce() || r.GetPolicyBundle()[0].GetAttachedResource() != folderFull {
		t.Errorf("the folder's result = %v", r)
	}
	if it.Response.(*assetpb.AnalyzeOrgPoliciesResponse).GetConstraint().GetGoogleDefinedConstraint().GetBooleanConstraint() == nil {
		t.Errorf("the constraint = %v", it.Response)
	}

	gc := c.AnalyzeOrgPolicyGovernedContainers(ctx, &assetpb.AnalyzeOrgPolicyGovernedContainersRequest{Scope: assetOrg, Constraint: constraint,
		Filter: `parent="` + folderFull + `"`})
	cont, err := gc.Next()
	if err != nil {
		t.Fatalf("AnalyzeOrgPolicyGovernedContainers: %v", err)
	}
	if cont.GetFullResourceName() != projFull || !cont.GetConsolidatedPolicy().GetRules()[0].GetEnforce() {
		t.Errorf("the folder's project = %v", cont)
	}

	ga := c.AnalyzeOrgPolicyGovernedAssets(ctx, &assetpb.AnalyzeOrgPolicyGovernedAssetsRequest{Scope: assetOrg, Constraint: constraint,
		Filter: `governed_resource.project="projects/` + num + `"`})
	a, err := ga.Next()
	if err != nil {
		t.Fatalf("AnalyzeOrgPolicyGovernedAssets: %v", err)
	}
	if a.GetGovernedResource().GetFullResourceName() != saFull || a.GetGovernedResource().GetAssetType() != "iam.googleapis.com/ServiceAccount" {
		t.Errorf("the governed asset = %v", a)
	}
	if _, err := c.AnalyzeOrgPolicies(ctx, &assetpb.AnalyzeOrgPoliciesRequest{Scope: "projects/" + f.project, Constraint: constraint}).Next(); !isCode(err, 400) {
		t.Errorf("a project scope: %v; want INVALID_ARGUMENT", err)
	}
}

// TestGcloudAsset2366 (storage): gcloud asset analyze-move,
// analyze-org-policies and analyze-org-policy-governed-containers.
func TestGcloudAsset2366(t *testing.T) {
	h := New(t)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	f := newAssetFixture(t, h, rmEndpoint, "agm-")
	setOrgPolicy(t, h, orgPolicyClients(t, h)["rest"], f.folder, "iam.disableServiceAccountKeyCreation",
		&orgpolicypb.PolicySpec{Rules: []*orgpolicypb.PolicySpec_PolicyRule{{Kind: &orgpolicypb.PolicySpec_PolicyRule_Enforce{Enforce: true}}}})
	g := newGcloudSession(t, h)
	orgID := strings.TrimPrefix(assetOrg, "organizations/")
	out := g.must("asset", "analyze-move", "--project="+f.project, "--destination-organization="+orgID, "--format=json")
	if !strings.Contains(out, "roles/secretmanager.secretAccessor") || !strings.Contains(out, "iam.disableServiceAccountKeyCreation") {
		t.Errorf("analyze-move = %s", out)
	}
	folderID := strings.TrimPrefix(f.folder, "folders/")
	out = g.must("asset", "analyze-move", "--project="+f.project, "--destination-folder="+folderID, "--blockers-only=true", "--format=json")
	if !strings.Contains(out, "blockers") {
		t.Errorf("analyze-move --blockers-only = %s", out)
	}
	out = g.must("asset", "analyze-org-policies", "--scope="+assetOrg, "--constraint=constraints/iam.disableServiceAccountKeyCreation", "--format=json")
	if !strings.Contains(out, "//cloudresourcemanager.googleapis.com/"+f.folder) {
		t.Errorf("analyze-org-policies = %s", out)
	}
	out = g.must("asset", "analyze-org-policy-governed-containers", "--scope="+assetOrg,
		"--constraint=constraints/iam.disableServiceAccountKeyCreation", "--format=json")
	if !strings.Contains(out, `"parent": "//cloudresourcemanager.googleapis.com/`+f.folder+`"`) {
		t.Errorf("analyze-org-policy-governed-containers = %s", out)
	}
}

// TestGcloudAsset2366Query (crossservice: Resource Manager with
// BigQuery): gcloud asset query runs a statement and pages it by its
// job reference.
func TestGcloudAsset2366Query(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvBigQuery)
	h.Endpoint(EnvMetadata)
	_, bqProject := bigqueryClient(t, h)
	g := newGcloudSession(t, h)
	out := g.must("asset", "query", "--project="+bqProject,
		"--statement=SELECT name FROM STANDARD_METADATA WHERE assetType = 'cloudresourcemanager.googleapis.com/Project'", "--format=json")
	if !strings.Contains(out, "jobReference") || !strings.Contains(out, "//cloudresourcemanager.googleapis.com/projects/") {
		t.Errorf("asset query = %s", out)
	}
	if _, err := g.run(nil, "asset", "query", "--project="+bqProject, "--statement=DROP TABLE STANDARD_METADATA"); err == nil {
		t.Error("a DROP was not refused")
	}
}
