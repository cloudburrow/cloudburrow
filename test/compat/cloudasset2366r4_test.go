//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/cloudbuild/apiv1/v2/cloudbuildpb"
	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	dataflow "cloud.google.com/go/dataflow/apiv1beta3"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	b1pb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	developerconnect "cloud.google.com/go/developerconnect/apiv1"
	dcpb "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	"cloud.google.com/go/filestore/apiv1/filestorepb"
	adminpb "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	functionspb "cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	vlogging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	redis "cloud.google.com/go/redis/apiv1"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	securesourcemanager "cloud.google.com/go/securesourcemanager/apiv1"
	ssmpb "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	gax "github.com/googleapis/gax-go/v2"
	dnsv1 "google.golang.org/api/dns/v1"
	iamv1 "google.golang.org/api/iam/v1"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// Cloud Asset Inventory round 4 (#2366): the sources rounds 2 and 3
// tested by unit tests alone, and round 4's new ones (Cloud DNS's
// response policies, their rules and record sets, IAM's workforce pools
// and their providers, Dataform's folders and team folders), each created
// through its product's official Go client and found by ListAssets,
// SearchAllResources and QueryAssets, its update and deletion read in
// BatchGetAssetsHistory and a feed: runInventoryCases batches them, so
// a shard pays for one project, one listing and one feed.

// TestCloudAsset2366MoreVerified (crossservice): Developer Connect's
// connections and repository links, with Secure Source Manager's
// instances and repositories; Dataform's workflow configs, compilation
// results, workflow invocations, folders and team folders; Vertex AI's
// endpoints, models, indexes, index endpoints, metadata stores, notebook
// runtime templates and custom jobs; Logging's views, metrics and recent
// queries; Cloud Build's triggers; Cloud Functions; Cloud Run's
// executions; Cloud KMS's key handles; Firestore's databases;
// Memorystore for Redis' instances; Cloud DNS's server policies, response
// policies and their rules, and record sets; and IAM's workforce pools and
// providers.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
// covers: google.cloud.asset.v1.AssetService/QueryAssets
func TestCloudAsset2366MoreVerified(t *testing.T) {
	h := New(t)
	runInventoryCases(t, h, "ar4-", []invCase{
		{"DeveloperConnect", invDeveloperConnect}, {"DataformMore", invDataformMore}, {"VertexAIMore", invVertexAIMore},
		{"VertexAIJobs", invVertexAIJobs}, {"LoggingMore", invLoggingMore}, {"CloudBuild", invCloudBuild},
		{"Functions", invFunctions}, {"RunExecution", invRunExecution}, {"KeyHandle", invKeyHandle},
		{"Firestore", invFirestore}, {"Redis", invRedis}, {"DNSPolicies", invDNSPolicies}, {"WorkforcePool", invWorkforcePool},
	})
}

// TestCloudAsset2366BigQuerySources (crossservice): BigQuery's models and
// row access policies and Logging's links, in the one project the
// BigQuery engine serves (a link's bucket is in its BigQuery project);
// since round 5, BigQuery sharing's data exchanges and listings and the
// Data Transfer Service's transfer configs, whose datasets are there too.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestCloudAsset2366BigQuerySources(t *testing.T) {
	h := New(t)
	rm := h.Endpoint(EnvResourceManager)
	_, project := bigqueryClient(t, h)
	e := invEnv{project: project, number: assetProjectNumber(t, h, rm, project)}
	runInventoryCasesIn(t, h, rm, e, []invCase{{"BigQuery", invBigQuery}, {"LoggingLink", invLoggingLink},
		{"AnalyticsHub", invAnalyticsHub}, {"DataTransfer", invDataTransfer}})
}

// invSuffix is a short suffix unique to this run, for the resources whose
// IDs outlive their project (a workforce pool's is global).
func invSuffix() string { return fmt.Sprintf("%06d", time.Now().UnixNano()%1e6) }

func invDeveloperConnect(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	ssm, err := securesourcemanager.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ssm.Close)
	dc, err := developerconnect.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, dc.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	iop, err := ssm.CreateInstance(ctx, &ssmpb.CreateInstanceRequest{Parent: parent, InstanceId: "inv-ssm"})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	inst, err := iop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	rop, err := ssm.CreateRepository(ctx, &ssmpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "inv-src",
		Repository: &ssmpb.Repository{Instance: inst.GetName(), Description: "before"}})
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	repo, err := rop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	cop, err := dc.CreateConnection(ctx, &dcpb.CreateConnectionRequest{Parent: parent, ConnectionId: "inv-conn",
		Connection: &dcpb.Connection{ConnectionConfig: &dcpb.Connection_SecureSourceManagerInstanceConfig{
			SecureSourceManagerInstanceConfig: &dcpb.SecureSourceManagerInstanceConfig{Instance: inst.GetName()}}}})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	conn, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	lop, err := dc.CreateGitRepositoryLink(ctx, &dcpb.CreateGitRepositoryLinkRequest{Parent: conn.GetName(), GitRepositoryLinkId: "inv-link",
		GitRepositoryLink: &dcpb.GitRepositoryLink{CloneUri: repo.GetUris().GetGitHttps()}})
	if err != nil {
		t.Fatalf("CreateGitRepositoryLink: %v", err)
	}
	link, err := lop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateGitRepositoryLink: %v", err)
	}
	e.later(func() {
		bg := context.Background()
		if op, err := dc.DeleteGitRepositoryLink(bg, &dcpb.DeleteGitRepositoryLinkRequest{Name: link.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := dc.DeleteConnection(bg, &dcpb.DeleteConnectionRequest{Name: conn.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ssm.DeleteRepository(bg, &ssmpb.DeleteRepositoryRequest{Name: repo.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ssm.DeleteInstance(bg, &ssmpb.DeleteInstanceRequest{Name: inst.GetName(), Force: true}); err == nil {
			_ = op.Wait(bg)
		}
	})
	d, s := "//developerconnect.googleapis.com/", "//securesourcemanager.googleapis.com/"
	cn, ln, in, rn := d+conn.GetName(), d+link.GetName(), s+inst.GetName(), s+repo.GetName()
	return &invMade{
		assets: []invAsset{{cn, "developerconnect.googleapis.com/Connection", false, false},
			{ln, "developerconnect.googleapis.com/GitRepositoryLink", false, false},
			{in, "securesourcemanager.googleapis.com/Instance", false, false}, {rn, "securesourcemanager.googleapis.com/Repository", false, false}},
		update: func(ctx context.Context) error {
			op, err := dc.UpdateConnection(ctx, &dcpb.UpdateConnectionRequest{Connection: &dcpb.Connection{Name: conn.GetName(),
				Labels: map[string]string{"stage": "after"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			if err != nil {
				return err
			}
			rop, err := ssm.UpdateRepository(ctx, &ssmpb.UpdateRepositoryRequest{Repository: &ssmpb.Repository{Name: repo.GetName(),
				Description: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = rop.Wait(ctx)
			}
			return err
		},
		updated: []string{cn, rn},
		remove: func(ctx context.Context) error {
			op, err := dc.DeleteGitRepositoryLink(ctx, &dcpb.DeleteGitRepositoryLinkRequest{Name: link.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				return err
			}
			cop, err := dc.DeleteConnection(ctx, &dcpb.DeleteConnectionRequest{Name: conn.GetName()})
			if err == nil {
				err = cop.Wait(ctx)
			}
			if err != nil {
				return err
			}
			rop, err := ssm.DeleteRepository(ctx, &ssmpb.DeleteRepositoryRequest{Name: repo.GetName()})
			if err == nil {
				err = rop.Wait(ctx)
			}
			if err != nil {
				return err
			}
			iop, err := ssm.DeleteInstance(ctx, &ssmpb.DeleteInstanceRequest{Name: inst.GetName()})
			if err == nil {
				err = iop.Wait(ctx)
			}
			return err
		},
		removed: []string{ln, cn, rn, in},
	}
}

func invDataformMore(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := dataformClients(e.t, h)["grpc"]
	loc := "projects/" + e.project + "/locations/us-central1"
	repo, err := c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: loc, RepositoryId: "inv-more", Repository: &dfpb.Repository{}})
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	e.later(func() {
		_ = c.DeleteRepository(context.Background(), &dfpb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
	})
	ws, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "dev"})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	dataformWrite(ctx, t, c, ws.GetName(), "content.sql", "SELECT 1 AS one")
	rc, err := c.CreateReleaseConfig(ctx, &dfpb.CreateReleaseConfigRequest{Parent: repo.GetName(), ReleaseConfigId: "rc",
		ReleaseConfig: &dfpb.ReleaseConfig{GitCommitish: "main"}})
	if err != nil {
		t.Fatalf("CreateReleaseConfig: %v", err)
	}
	wc, err := c.CreateWorkflowConfig(ctx, &dfpb.CreateWorkflowConfigRequest{Parent: repo.GetName(), WorkflowConfigId: "nightly",
		WorkflowConfig: &dfpb.WorkflowConfig{ReleaseConfig: rc.GetName(), CronSchedule: "0 4 * * *"}})
	if err != nil {
		t.Fatalf("CreateWorkflowConfig: %v", err)
	}
	// A single-file SQL pipeline compiles without Dataform core.
	comp, err := c.CreateCompilationResult(ctx, &dfpb.CreateCompilationResultRequest{Parent: repo.GetName(), CompilationResult: &dfpb.CompilationResult{
		Source: &dfpb.CompilationResult_Workspace{Workspace: ws.GetName()}, CodeCompilationConfig: &dfpb.CodeCompilationConfig{DefaultSchema: "inv",
			PipelineConfig: &dfpb.PipelineConfig{PipelineType: dfpb.PipelineConfig_SQL, Path: "content.sql"}}}})
	if err != nil {
		t.Fatalf("CreateCompilationResult: %v", err)
	}
	inv, err := c.CreateWorkflowInvocation(ctx, &dfpb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: &dfpb.WorkflowInvocation{
		CompilationSource: &dfpb.WorkflowInvocation_CompilationResult{CompilationResult: comp.GetName()}}})
	if err != nil {
		t.Fatalf("CreateWorkflowInvocation: %v", err)
	}
	// The v1 client 1.9.0 has no folder IDs: folders are made with
	// v1beta1's, as Dataform's own tests make them.
	bc := dataformBetaClients(e.t, h)["grpc"]
	team, err := bc.CreateTeamFolder(ctx, &b1pb.CreateTeamFolderRequest{Parent: loc, TeamFolderId: "inv-team", TeamFolder: &b1pb.TeamFolder{DisplayName: "before"}})
	if err != nil {
		t.Fatalf("CreateTeamFolder: %v", err)
	}
	folder, err := bc.CreateFolder(ctx, &b1pb.CreateFolderRequest{Parent: loc, FolderId: "inv-folder", Folder: &b1pb.Folder{DisplayName: "reports",
		ContainingFolder: team.GetName()}})
	if err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	sub, err := bc.CreateFolder(ctx, &b1pb.CreateFolderRequest{Parent: loc, FolderId: "inv-sub", Folder: &b1pb.Folder{DisplayName: "daily",
		ContainingFolder: folder.GetName()}})
	if err != nil {
		t.Fatalf("CreateFolder in a folder: %v", err)
	}
	e.later(func() {
		bg := context.Background()
		_ = bc.DeleteFolder(bg, &b1pb.DeleteFolderRequest{Name: sub.GetName()})
		_ = bc.DeleteFolder(bg, &b1pb.DeleteFolderRequest{Name: folder.GetName()})
		_ = bc.DeleteTeamFolder(bg, &b1pb.DeleteTeamFolderRequest{Name: team.GetName()})
	})
	df := "//dataform.googleapis.com/"
	wcn, cn, ivn, tn, fn, sn := df+wc.GetName(), df+comp.GetName(), df+inv.GetName(), df+team.GetName(), df+folder.GetName(), df+sub.GetName()
	return &invMade{
		assets: []invAsset{{wcn, "dataform.googleapis.com/WorkflowConfig", false, false}, {cn, "dataform.googleapis.com/CompilationResult", false, false},
			{ivn, "dataform.googleapis.com/WorkflowInvocation", false, false}, {tn, "dataform.googleapis.com/TeamFolder", false, false},
			{fn, "dataform.googleapis.com/Folder", false, false}, {sn, "dataform.googleapis.com/Folder", false, false}},
		update: func(ctx context.Context) error {
			if _, err := c.UpdateWorkflowConfig(ctx, &dfpb.UpdateWorkflowConfigRequest{WorkflowConfig: &dfpb.WorkflowConfig{Name: wc.GetName(),
				ReleaseConfig: rc.GetName(), CronSchedule: "0 5 * * *"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cron_schedule"}}}); err != nil {
				return err
			}
			if _, err := bc.UpdateTeamFolder(ctx, &b1pb.UpdateTeamFolderRequest{TeamFolder: &b1pb.TeamFolder{Name: team.GetName(), DisplayName: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}); err != nil {
				return err
			}
			_, err := bc.UpdateFolder(ctx, &b1pb.UpdateFolderRequest{Folder: &b1pb.Folder{Name: folder.GetName(), DisplayName: "dashboards"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			return err
		},
		updated: []string{wcn, tn, fn},
		remove: func(ctx context.Context) error {
			if err := c.DeleteWorkflowInvocation(ctx, &dfpb.DeleteWorkflowInvocationRequest{Name: inv.GetName()}); err != nil {
				return err
			}
			if err := c.DeleteWorkflowConfig(ctx, &dfpb.DeleteWorkflowConfigRequest{Name: wc.GetName()}); err != nil {
				return err
			}
			if err := bc.DeleteFolder(ctx, &b1pb.DeleteFolderRequest{Name: sub.GetName()}); err != nil {
				return err
			}
			return bc.DeleteFolder(ctx, &b1pb.DeleteFolderRequest{Name: folder.GetName()})
		},
		removed: []string{ivn, wcn, sn, fn},
	}
}

// vertexClient is one of Vertex AI's clients on the run shard's endpoint,
// closed when the test ends.
func vertexClient[C interface{ Close() error }](t *testing.T, h *Harness, e invEnv, ctx context.Context,
	mk func(context.Context, ...option.ClientOption) (C, error)) C {
	t.Helper()
	c, err := mk(ctx, vertexOpts(runShardEndpoint(h, envRunLocalAI, EnvPrediction))...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, c.Close)
	return c
}

func invVertexAIMore(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun) // the Model Registry is Cloud Run's
	ec := vertexClient(t, h, e, ctx, aiplatform.NewEndpointClient)
	mc := vertexClient(t, h, e, ctx, aiplatform.NewModelClient)
	ic := vertexClient(t, h, e, ctx, aiplatform.NewIndexClient)
	iec := vertexClient(t, h, e, ctx, aiplatform.NewIndexEndpointClient)
	mdc := vertexClient(t, h, e, ctx, aiplatform.NewMetadataClient)
	nc := vertexClient(t, h, e, ctx, aiplatform.NewNotebookClient)
	parent := "projects/" + e.project + "/locations/us-central1"

	eop, err := ec.CreateEndpoint(ctx, &aiplatformpb.CreateEndpointRequest{Parent: parent, EndpointId: "4242", Endpoint: &aiplatformpb.Endpoint{DisplayName: "before"}})
	if err != nil {
		t.Fatalf("CreateEndpoint: %v", err)
	}
	ep, err := eop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateEndpoint: %v", err)
	}
	mop, err := mc.UploadModel(ctx, &aiplatformpb.UploadModelRequest{Parent: parent, ModelId: "inv-model", Model: &aiplatformpb.Model{DisplayName: "inv",
		Description: "before", ContainerSpec: &aiplatformpb.ModelContainerSpec{ImageUri: "us-docker.pkg.dev/vertex-ai/prediction/sklearn-cpu.1-6:latest"}}})
	if err != nil {
		t.Fatalf("UploadModel: %v", err)
	}
	up, err := mop.Wait(ctx)
	if err != nil {
		t.Fatalf("UploadModel: %v", err)
	}
	model := up.GetModel()
	if i := strings.Index(model, "@"); i >= 0 {
		model = model[:i]
	}
	iop, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: &aiplatformpb.Index{DisplayName: "before",
		IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE, Metadata: vsMetadata(t, map[string]any{"config": map[string]any{"dimensions": 2,
			"distanceMeasureType": "SQUARED_L2_DISTANCE", "algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}})}})
	if err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	idx, err := iop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	ieop, err := iec.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: parent, IndexEndpoint: &aiplatformpb.IndexEndpoint{
		DisplayName: "before", PublicEndpointEnabled: true}})
	if err != nil {
		t.Fatalf("CreateIndexEndpoint: %v", err)
	}
	ie, err := ieop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateIndexEndpoint: %v", err)
	}
	msop, err := mdc.CreateMetadataStore(ctx, &aiplatformpb.CreateMetadataStoreRequest{Parent: parent, MetadataStoreId: "inv-store",
		MetadataStore: &aiplatformpb.MetadataStore{}})
	if err != nil {
		t.Fatalf("CreateMetadataStore: %v", err)
	}
	ms, err := msop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateMetadataStore: %v", err)
	}
	top, err := nc.CreateNotebookRuntimeTemplate(ctx, &aiplatformpb.CreateNotebookRuntimeTemplateRequest{Parent: parent, NotebookRuntimeTemplateId: "inv-tpl",
		NotebookRuntimeTemplate: &aiplatformpb.NotebookRuntimeTemplate{DisplayName: "before"}})
	if err != nil {
		t.Fatalf("CreateNotebookRuntimeTemplate: %v", err)
	}
	tpl, err := top.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateNotebookRuntimeTemplate: %v", err)
	}
	e.later(func() {
		bg := context.Background()
		if op, err := ec.DeleteEndpoint(bg, &aiplatformpb.DeleteEndpointRequest{Name: ep.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := mc.DeleteModel(bg, &aiplatformpb.DeleteModelRequest{Name: model}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ic.DeleteIndex(bg, &aiplatformpb.DeleteIndexRequest{Name: idx.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := iec.DeleteIndexEndpoint(bg, &aiplatformpb.DeleteIndexEndpointRequest{Name: ie.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := mdc.DeleteMetadataStore(bg, &aiplatformpb.DeleteMetadataStoreRequest{Name: ms.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := nc.DeleteNotebookRuntimeTemplate(bg, &aiplatformpb.DeleteNotebookRuntimeTemplateRequest{Name: tpl.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
	})
	ai := func(n string) string { return "//aiplatform.googleapis.com/" + projectByNumberName(n, e) }
	epn, mn, xn, ien, msn, tn := ai(ep.GetName()), ai(model), ai(idx.GetName()), ai(ie.GetName()), ai(ms.GetName()), ai(tpl.GetName())
	return &invMade{
		assets: []invAsset{{epn, "aiplatform.googleapis.com/Endpoint", false, false}, {mn, "aiplatform.googleapis.com/Model", false, false},
			{xn, "aiplatform.googleapis.com/Index", false, false}, {ien, "aiplatform.googleapis.com/IndexEndpoint", false, false},
			{msn, "aiplatform.googleapis.com/MetadataStore", false, false}, {tn, "aiplatform.googleapis.com/NotebookRuntimeTemplate", false, false}},
		update: func(ctx context.Context) error {
			mask := &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}
			if _, err := ec.UpdateEndpoint(ctx, &aiplatformpb.UpdateEndpointRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep.GetName(), DisplayName: "after"},
				UpdateMask: mask}); err != nil {
				return err
			}
			if _, err := mc.UpdateModel(ctx, &aiplatformpb.UpdateModelRequest{Model: &aiplatformpb.Model{Name: model, Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}); err != nil {
				return err
			}
			op, err := ic.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: idx.GetName(), DisplayName: "after"}, UpdateMask: mask})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			if err != nil {
				return err
			}
			if _, err := iec.UpdateIndexEndpoint(ctx, &aiplatformpb.UpdateIndexEndpointRequest{IndexEndpoint: &aiplatformpb.IndexEndpoint{
				Name: ie.GetName(), DisplayName: "after"}, UpdateMask: mask}); err != nil {
				return err
			}
			_, err = nc.UpdateNotebookRuntimeTemplate(ctx, &aiplatformpb.UpdateNotebookRuntimeTemplateRequest{NotebookRuntimeTemplate: &aiplatformpb.NotebookRuntimeTemplate{
				Name: tpl.GetName(), DisplayName: "after"}, UpdateMask: mask})
			return err
		},
		updated: []string{epn, mn, xn, ien, tn},
		remove: func(ctx context.Context) error {
			for _, del := range []func() error{
				func() error {
					op, err := ec.DeleteEndpoint(ctx, &aiplatformpb.DeleteEndpointRequest{Name: ep.GetName()})
					return waitOr(ctx, op, err)
				},
				func() error {
					op, err := mc.DeleteModel(ctx, &aiplatformpb.DeleteModelRequest{Name: model})
					return waitOr(ctx, op, err)
				},
				func() error {
					op, err := ic.DeleteIndex(ctx, &aiplatformpb.DeleteIndexRequest{Name: idx.GetName()})
					return waitOr(ctx, op, err)
				},
				func() error {
					op, err := iec.DeleteIndexEndpoint(ctx, &aiplatformpb.DeleteIndexEndpointRequest{Name: ie.GetName()})
					return waitOr(ctx, op, err)
				},
				func() error {
					op, err := mdc.DeleteMetadataStore(ctx, &aiplatformpb.DeleteMetadataStoreRequest{Name: ms.GetName()})
					return waitOr(ctx, op, err)
				},
				func() error {
					op, err := nc.DeleteNotebookRuntimeTemplate(ctx, &aiplatformpb.DeleteNotebookRuntimeTemplateRequest{Name: tpl.GetName()})
					return waitOr(ctx, op, err)
				},
			} {
				if err := del(); err != nil {
					return err
				}
			}
			return nil
		},
		removed: []string{epn, mn, xn, ien, msn, tn},
	}
}

// waitOr waits for a delete's operation, or returns the call's error.
func waitOr[O interface {
	Wait(context.Context, ...gax.CallOption) error
}](ctx context.Context, op O, err error) error {
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}

func invVertexAIJobs(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage) // a custom job's staging
	jc := vertexClient(t, h, e, ctx, aiplatform.NewJobClient)
	parent := "projects/" + e.project + "/locations/us-central1"
	// An image in Google's registry is never pulled: the job fails at
	// once, and is then a job to list, read and delete.
	job, err := jc.CreateCustomJob(ctx, &aiplatformpb.CreateCustomJobRequest{Parent: parent, CustomJob: &aiplatformpb.CustomJob{DisplayName: "inv-job",
		JobSpec: &aiplatformpb.CustomJobSpec{WorkerPoolSpecs: []*aiplatformpb.WorkerPoolSpec{trainerPool("gcr.io/cloudburrow-none/never:1", "true")}}}})
	if err != nil {
		t.Fatalf("CreateCustomJob: %v", err)
	}
	waitTrainJob(t, ctx, func() (aiplatformpb.JobState, error) {
		got, err := jc.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: job.GetName()})
		return got.GetState(), err
	})
	e.later(func() {
		if op, err := jc.DeleteCustomJob(context.Background(), &aiplatformpb.DeleteCustomJobRequest{Name: job.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	n := "//aiplatform.googleapis.com/" + projectByNumberName(job.GetName(), e)
	return &invMade{
		assets: []invAsset{{n, "aiplatform.googleapis.com/CustomJob", false, false}},
		remove: func(ctx context.Context) error {
			op, err := jc.DeleteCustomJob(ctx, &aiplatformpb.DeleteCustomJobRequest{Name: job.GetName()})
			return waitOr(ctx, op, err)
		},
		removed: []string{n},
	}
}

func invLoggingMore(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := h.Endpoint(EnvLogging)
	console := consoleAddr(t, h)
	opts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	cfg, err := vlogging.NewConfigClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, cfg.Close)
	mc, err := vlogging.NewMetricsClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, mc.Close)
	p := "projects/" + e.project
	bucket := p + "/locations/global/buckets/_Default"
	view, err := cfg.CreateView(ctx, &loggingpb.CreateViewRequest{Parent: bucket, ViewId: "inv-view",
		View: &loggingpb.LogView{Description: "before", Filter: `LOG_ID("stdout")`}})
	if err != nil {
		t.Fatalf("CreateView: %v", err)
	}
	metric, err := mc.CreateLogMetric(ctx, &loggingpb.CreateLogMetricRequest{Parent: p, Metric: &loggingpb.LogMetric{Name: "inv_errors",
		Description: "before", Filter: "severity>=ERROR"}})
	if err != nil {
		t.Fatalf("CreateLogMetric: %v", err)
	}
	e.later(func() {
		bg := context.Background()
		_ = cfg.DeleteView(bg, &loggingpb.DeleteViewRequest{Name: bucket + "/views/inv-view"})
		_ = mc.DeleteLogMetric(bg, &loggingpb.DeleteLogMetricRequest{MetricName: p + "/metrics/inv_errors"})
	})
	// A recent query is recorded by running one: Logging's API only
	// lists them, and Google's console records them, as CloudBurrow's.
	q := fmt.Sprintf(`severity>=ERROR AND textPayload:"inv-%s"`, invSuffix())
	b, _ := json.Marshal(map[string]any{"query": q, "sql": false})
	if code, out := consoleDo(t, console, http.MethodPost, "/api/logs/recent-queries?project="+url.QueryEscape(e.project), string(b)); code != http.StatusOK {
		t.Fatalf("the console's run of %q = %d %s", q, code, out)
	}
	svc := loggingJSONService(e.t, h)
	rq, err := svc.Projects.Locations.RecentQueries.List(p + "/locations/global").Context(ctx).Do()
	if err != nil || len(rq.RecentQueries) == 0 {
		t.Fatalf("RecentQueries.List = %v, %v", rq, err)
	}
	recent := ""
	for _, r := range rq.RecentQueries {
		if r.LoggingQuery != nil && r.LoggingQuery.Filter == q {
			recent = r.Name
		}
	}
	if recent == "" {
		t.Fatalf("no recent query of %q among %d", q, len(rq.RecentQueries))
	}
	lg := "//logging.googleapis.com/projects/" + e.number
	vn, mn := lg+"/locations/global/buckets/_Default/views/inv-view", lg+"/metrics/"+metric.GetName()
	rn := "//logging.googleapis.com/" + projectByNumberName(recent, e)
	return &invMade{
		assets: []invAsset{{vn, "logging.googleapis.com/LogView", false, false}, {mn, "logging.googleapis.com/LogMetric", false, false},
			{rn, "logging.googleapis.com/RecentQuery", false, false}},
		update: func(ctx context.Context) error {
			if _, err := cfg.UpdateView(ctx, &loggingpb.UpdateViewRequest{Name: view.GetName(), View: &loggingpb.LogView{Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}); err != nil {
				return err
			}
			_, err := mc.UpdateLogMetric(ctx, &loggingpb.UpdateLogMetricRequest{MetricName: p + "/metrics/inv_errors",
				Metric: &loggingpb.LogMetric{Name: "inv_errors", Description: "after", Filter: "severity>=WARNING"}})
			return err
		},
		updated: []string{vn, mn},
		remove: func(ctx context.Context) error {
			if err := cfg.DeleteView(ctx, &loggingpb.DeleteViewRequest{Name: view.GetName()}); err != nil {
				return err
			}
			return mc.DeleteLogMetric(ctx, &loggingpb.DeleteLogMetricRequest{MetricName: p + "/metrics/inv_errors"})
		},
		removed: []string{vn, mn},
	}
}

func invCloudBuild(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	cb := cloudBuildClient(ctx, e.t, h)
	parent := "projects/" + e.project + "/locations/us-central1"
	tr, err := cb.CreateBuildTrigger(ctx, &cloudbuildpb.CreateBuildTriggerRequest{Parent: parent, ProjectId: e.project, Trigger: &cloudbuildpb.BuildTrigger{
		Name: "inv-trigger", Description: "before", BuildTemplate: &cloudbuildpb.BuildTrigger_Build{Build: &cloudbuildpb.Build{
			Steps: []*cloudbuildpb.BuildStep{{Name: "busybox", Args: []string{"true"}}}}}}})
	if err != nil {
		t.Fatalf("CreateBuildTrigger: %v", err)
	}
	e.later(func() {
		_ = cb.DeleteBuildTrigger(context.Background(), &cloudbuildpb.DeleteBuildTriggerRequest{Name: tr.GetResourceName(), ProjectId: e.project,
			TriggerId: tr.GetId()})
	})
	n := "//cloudbuild.googleapis.com/" + tr.GetResourceName()
	return &invMade{
		assets: []invAsset{{n, "cloudbuild.googleapis.com/BuildTrigger", false, false}},
		update: func(ctx context.Context) error {
			_, err := cb.UpdateBuildTrigger(ctx, &cloudbuildpb.UpdateBuildTriggerRequest{ProjectId: e.project, TriggerId: tr.GetId(),
				Trigger:    &cloudbuildpb.BuildTrigger{ResourceName: tr.GetResourceName(), Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			return cb.DeleteBuildTrigger(ctx, &cloudbuildpb.DeleteBuildTriggerRequest{Name: tr.GetResourceName(), ProjectId: e.project, TriggerId: tr.GetId()})
		},
		removed: []string{n},
	}
}

func invFunctions(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	fc := functionsClient(e.t, h)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage) // the upload URL is a bucket's
	parent := "projects/" + e.project + "/locations/us-central1"
	up, err := fc.GenerateUploadUrl(ctx, &functionspb.GenerateUploadUrlRequest{Parent: parent})
	if err != nil {
		t.Fatalf("GenerateUploadUrl: %v", err)
	}
	putSource(ctx, t, up.GetUploadUrl(), []byte("not a zip"))
	name := parent + "/functions/inv-fn"
	// A source that is not a zip fails its build: the function is FAILED,
	// and is still a function to list, update and delete.
	op, err := fc.CreateFunction(ctx, &functionspb.CreateFunctionRequest{Parent: parent, FunctionId: "inv-fn", Function: &functionspb.Function{
		Description: "before", BuildConfig: &functionspb.BuildConfig{Runtime: "go123", EntryPoint: "Hello",
			Source: &functionspb.Source{Source: &functionspb.Source_StorageSource{StorageSource: up.GetStorageSource()}}}}})
	if err != nil {
		t.Fatalf("CreateFunction: %v", err)
	}
	_, _ = op.Wait(ctx)
	e.later(func() {
		if op, err := fc.DeleteFunction(context.Background(), &functionspb.DeleteFunctionRequest{Name: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	n := "//cloudfunctions.googleapis.com/" + name
	return &invMade{
		assets: []invAsset{{n, "cloudfunctions.googleapis.com/Function", false, false}},
		update: func(ctx context.Context) error {
			op, err := fc.UpdateFunction(ctx, &functionspb.UpdateFunctionRequest{Function: &functionspb.Function{Name: name, Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := fc.DeleteFunction(ctx, &functionspb.DeleteFunctionRequest{Name: name})
			return waitOr(ctx, op, err)
		},
		removed: []string{n},
	}
}

func invRunExecution(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	jc, xc := runJobClients(e.t, h)
	parent := "projects/" + e.project + "/locations/us-central1"
	op, err := jc.CreateJob(ctx, &runpb.CreateJobRequest{Parent: parent, JobId: "inv-job", Job: shellJob("true", 1, nil)})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	e.later(func() {
		if op, err := jc.DeleteJob(context.Background(), &runpb.DeleteJobRequest{Name: job.GetName()}); err == nil {
			_, _ = op.Wait(context.Background())
		}
	})
	rop, err := jc.RunJob(ctx, &runpb.RunJobRequest{Name: job.GetName()})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	x, err := waitLRO(ctx, rop)
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	n := "//run.googleapis.com/" + x.GetName()
	return &invMade{
		assets: []invAsset{{n, "run.googleapis.com/Execution", false, false}},
		remove: func(ctx context.Context) error {
			op, err := xc.DeleteExecution(ctx, &runpb.DeleteExecutionRequest{Name: x.GetName()})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}

func invKeyHandle(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	admin := kmsAdminClient(e.t, h)
	ak, err := newAutokeyClient(h)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ak.Close)
	cfg := "projects/" + e.project + "/autokeyConfig"
	if _, err := admin.UpdateAutokeyConfig(ctx, &kmspb.UpdateAutokeyConfigRequest{AutokeyConfig: &kmspb.AutokeyConfig{Name: cfg,
		KeyProjectResolutionMode: kmspb.AutokeyConfig_RESOURCE_PROJECT}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"key_project_resolution_mode"}}}); err != nil {
		t.Fatalf("UpdateAutokeyConfig: %v", err)
	}
	e.later(func() {
		_, _ = admin.UpdateAutokeyConfig(context.Background(), &kmspb.UpdateAutokeyConfigRequest{AutokeyConfig: &kmspb.AutokeyConfig{Name: cfg},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"key_project", "key_project_resolution_mode"}}})
	})
	op, err := ak.CreateKeyHandle(ctx, &kmspb.CreateKeyHandleRequest{Parent: "projects/" + e.project + "/locations/us-central1", KeyHandleId: "inv-handle",
		KeyHandle: &kmspb.KeyHandle{ResourceTypeSelector: "storage.googleapis.com/Bucket"}})
	if err != nil {
		t.Fatalf("CreateKeyHandle: %v", err)
	}
	kh, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateKeyHandle: %v", err)
	}
	// A key handle has no update or delete: it is found, and stays.
	return &invMade{assets: []invAsset{{"//cloudkms.googleapis.com/" + kh.GetName(), "cloudkms.googleapis.com/KeyHandle", false, false}}}
}

func invFirestore(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := firestoreAdmin(e.t, h)
	parent := "projects/" + e.project
	op, err := c.CreateDatabase(ctx, &adminpb.CreateDatabaseRequest{Parent: parent, DatabaseId: "inv-db",
		Database: &adminpb.Database{LocationId: "us-east1", Type: adminpb.Database_FIRESTORE_NATIVE}})
	if err != nil {
		t.Fatalf("CreateDatabase: %v", err)
	}
	db, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateDatabase: %v", err)
	}
	e.later(func() {
		if op, err := c.DeleteDatabase(context.Background(), &adminpb.DeleteDatabaseRequest{Name: db.GetName()}); err == nil {
			_, _ = op.Wait(context.Background())
		}
	})
	n := "//firestore.googleapis.com/" + db.GetName()
	return &invMade{
		assets: []invAsset{{n, "firestore.googleapis.com/Database", false, false}},
		update: func(ctx context.Context) error {
			op, err := c.UpdateDatabase(ctx, &adminpb.UpdateDatabaseRequest{Database: &adminpb.Database{Name: db.GetName(),
				PointInTimeRecoveryEnablement: adminpb.Database_POINT_IN_TIME_RECOVERY_ENABLED},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"point_in_time_recovery_enablement"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := c.DeleteDatabase(ctx, &adminpb.DeleteDatabaseRequest{Name: db.GetName()})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n},
	}
}

func invRedis(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_MEMORYSTORE_ADMIN", EnvMemorystoreAdmin)
	c, err := redis.NewCloudRedisClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, c.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	name := parent + "/instances/inv-redis"
	op, err := c.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: parent, InstanceId: "inv-redis",
		Instance: &redispb.Instance{Tier: redispb.Instance_BASIC, MemorySizeGb: 1, DisplayName: "before"}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	e.later(func() {
		if op, err := c.DeleteInstance(context.Background(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	n := "//redis.googleapis.com/" + name
	return &invMade{
		assets: []invAsset{{n, "redis.googleapis.com/Instance", false, false}},
		update: func(ctx context.Context) error {
			op, err := c.UpdateInstance(ctx, &redispb.UpdateInstanceRequest{Instance: &redispb.Instance{Name: name, DisplayName: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = waitLRO(ctx, op)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := c.DeleteInstance(ctx, &redispb.DeleteInstanceRequest{Name: name})
			if err == nil {
				err = waitLRODone(ctx, op)
			}
			return err
		},
		removed: []string{n},
	}
}

func invDNSPolicies(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	svc := dnsClient(e.t, h)
	p := e.project
	zone, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: "inv-rr", DnsName: "rr-" + p + ".example.com.", Description: "rr"}).Context(ctx).Do()
	if err != nil {
		t.Fatalf("ManagedZones.Create: %v", err)
	}
	www := "www.rr-" + p + ".example.com."
	if _, err := svc.ResourceRecordSets.Create(p, "inv-rr", &dnsv1.ResourceRecordSet{Name: www, Type: "A", Ttl: 300,
		Rrdatas: []string{"10.0.0.7"}}).Context(ctx).Do(); err != nil {
		t.Fatalf("ResourceRecordSets.Create: %v", err)
	}
	pol, err := svc.Policies.Create(p, &dnsv1.Policy{Name: "inv-policy", Description: "before"}).Context(ctx).Do()
	if err != nil {
		t.Fatalf("Policies.Create: %v", err)
	}
	if _, err := svc.ResponsePolicies.Create(p, &dnsv1.ResponsePolicy{ResponsePolicyName: "inv-rp", Description: "before"}).Context(ctx).Do(); err != nil {
		t.Fatalf("ResponsePolicies.Create: %v", err)
	}
	if _, err := svc.ResponsePolicyRules.Create(p, "inv-rp", &dnsv1.ResponsePolicyRule{RuleName: "block", DnsName: "bad.example.com.",
		LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: "bad.example.com.", Type: "A", Ttl: 60,
			Rrdatas: []string{"10.9.9.9"}}}}}).Context(ctx).Do(); err != nil {
		t.Fatalf("ResponsePolicyRules.Create: %v", err)
	}
	e.later(func() {
		_ = svc.ResponsePolicyRules.Delete(p, "inv-rp", "block").Do()
		_ = svc.ResponsePolicies.Delete(p, "inv-rp").Do()
		_ = svc.Policies.Delete(p, "inv-policy").Do()
		_, _ = svc.ResourceRecordSets.Delete(p, "inv-rr", www, "A").Do()
		_ = svc.ManagedZones.Delete(p, "inv-rr").Do()
	})
	d := "//dns.googleapis.com/"
	num := "projects/" + e.number + "/locations/global/"
	rrn := fmt.Sprintf("%s%smanagedZones/%d/rrsets/%s/A", d, num, zone.Id, www)
	pn := fmt.Sprintf("%sprojects/%s/policies/%d", d, p, pol.Id)
	rpn := d + num + "responsePolicies/inv-rp"
	rule := rpn + "/rules/block"
	return &invMade{
		assets: []invAsset{{rrn, "dns.googleapis.com/ResourceRecordSet", false, false}, {pn, "dns.googleapis.com/Policy", false, false},
			{rpn, "dns.googleapis.com/ResponsePolicy", false, false}, {rule, "dns.googleapis.com/ResponsePolicyRule", false, false}},
		update: func(ctx context.Context) error {
			if _, err := svc.ResourceRecordSets.Patch(p, "inv-rr", www, "A", &dnsv1.ResourceRecordSet{Ttl: 60}).Context(ctx).Do(); err != nil {
				return err
			}
			if _, err := svc.Policies.Patch(p, "inv-policy", &dnsv1.Policy{Description: "after"}).Context(ctx).Do(); err != nil {
				return err
			}
			if _, err := svc.ResponsePolicies.Patch(p, "inv-rp", &dnsv1.ResponsePolicy{Description: "after"}).Context(ctx).Do(); err != nil {
				return err
			}
			_, err := svc.ResponsePolicyRules.Patch(p, "inv-rp", "block", &dnsv1.ResponsePolicyRule{Behavior: "bypassResponsePolicy"}).Context(ctx).Do()
			return err
		},
		updated: []string{rrn, pn, rpn, rule},
		remove: func(ctx context.Context) error {
			if err := svc.ResponsePolicyRules.Delete(p, "inv-rp", "block").Context(ctx).Do(); err != nil {
				return err
			}
			if err := svc.ResponsePolicies.Delete(p, "inv-rp").Context(ctx).Do(); err != nil {
				return err
			}
			if err := svc.Policies.Delete(p, "inv-policy").Context(ctx).Do(); err != nil {
				return err
			}
			_, err := svc.ResourceRecordSets.Delete(p, "inv-rr", www, "A").Context(ctx).Do()
			return err
		},
		removed: []string{rule, rpn, pn, rrn},
	}
}

func invWorkforcePool(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvResourceManager)
	pools := iamREST(e.t, h).Locations.WorkforcePools
	id := wfPoolID(h, "inv-"+invSuffix())
	name := "locations/global/workforcePools/" + id
	if _, err := pools.Create("locations/global", &iamv1.WorkforcePool{Parent: assetOrg, DisplayName: "before"}).
		WorkforcePoolId(id).Context(ctx).Do(); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	e.later(func() { _, _ = pools.Delete(name).Do() })
	idp := newWIFIdP(t)
	prov := name + "/providers/inv-idp"
	if _, err := pools.Providers.Create(name, &iamv1.WorkforcePoolProvider{
		Oidc: &iamv1.GoogleIamAdminV1WorkforcePoolProviderOidc{IssuerUri: "https://idp.example.test", ClientId: "inv", JwksJson: idp.jwks(),
			WebSsoConfig: wfWebSSO},
		AttributeMapping: map[string]string{"google.subject": "assertion.sub"}}).WorkforcePoolProviderId("inv-idp").Context(ctx).Do(); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	pn, prn := "//iam.googleapis.com/"+name, "//iam.googleapis.com/"+prov
	return &invMade{
		assets: []invAsset{{pn, "iam.googleapis.com/WorkforcePool", false, true}, {prn, "iam.googleapis.com/WorkforcePoolProvider", false, true}},
		update: func(ctx context.Context) error {
			if _, err := pools.Patch(name, &iamv1.WorkforcePool{DisplayName: "after"}).UpdateMask("displayName").Context(ctx).Do(); err != nil {
				return err
			}
			_, err := pools.Providers.Patch(prov, &iamv1.WorkforcePoolProvider{DisplayName: "after"}).UpdateMask("displayName").Context(ctx).Do()
			return err
		},
		updated: []string{pn, prn},
		remove: func(ctx context.Context) error {
			if _, err := pools.Providers.Delete(prov).Context(ctx).Do(); err != nil {
				return err
			}
			_, err := pools.Delete(name).Context(ctx).Do()
			return err
		},
		removed: []string{prn, pn},
	}
}

func invBigQuery(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	bq, project := bigqueryClient(e.t, h)
	ds := "inv_ds_" + invSuffix()
	if err := bq.Dataset(ds).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	e.later(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	run := func(sql string) {
		t.Helper()
		job, err := bq.Query(sql).Run(ctx)
		if err == nil {
			var st *bigquery.JobStatus
			if st, err = job.Wait(ctx); err == nil {
				err = st.Err()
			}
		}
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	tbl := "`" + project + "." + ds + ".points`"
	run("CREATE TABLE " + tbl + " AS SELECT 1.0 AS x, 3.0 AS y UNION ALL SELECT 2.0, 5.0 UNION ALL SELECT 3.0, 7.0 UNION ALL SELECT 4.0, 9.0")
	run("CREATE MODEL `" + project + "." + ds + ".line` OPTIONS(model_type='linear_reg', input_label_cols=['y']) AS SELECT x, y FROM " + tbl)
	run("CREATE ROW ACCESS POLICY inv_rap ON " + tbl + " GRANT TO ('allUsers') FILTER USING (x > 0)")
	b := "//bigquery.googleapis.com/projects/" + project + "/datasets/" + ds
	mn, rn := b+"/models/line", b+"/tables/points/rowAccessPolicies/inv_rap"
	return &invMade{
		assets: []invAsset{{mn, "bigquery.googleapis.com/Model", false, false}, {rn, "bigquery.googleapis.com/RowAccessPolicy", false, false}},
		update: func(ctx context.Context) error {
			if _, err := bq.Dataset(ds).Model("line").Update(ctx, bigquery.ModelMetadataToUpdate{Description: "after"}, ""); err != nil {
				return err
			}
			job, err := bq.Query("CREATE OR REPLACE ROW ACCESS POLICY inv_rap ON " + tbl + " GRANT TO ('allUsers') FILTER USING (x > 1)").Run(ctx)
			if err == nil {
				_, err = job.Wait(ctx)
			}
			return err
		},
		updated: []string{mn, rn},
		remove: func(ctx context.Context) error {
			job, err := bq.Query("DROP ROW ACCESS POLICY inv_rap ON " + tbl).Run(ctx)
			if err == nil {
				_, err = job.Wait(ctx)
			}
			if err != nil {
				return err
			}
			return bq.Dataset(ds).Model("line").Delete(ctx)
		},
		removed: []string{rn, mn},
	}
}

func invLoggingLink(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := h.Endpoint(EnvLogging)
	cfg, err := vlogging.NewConfigClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, cfg.Close)
	p := "projects/" + e.project
	id := "inv-links-" + invSuffix()
	bop, err := cfg.CreateBucketAsync(ctx, &loggingpb.CreateBucketRequest{Parent: p + "/locations/global", BucketId: id,
		Bucket: &loggingpb.LogBucket{AnalyticsEnabled: true, RetentionDays: 30}})
	if err != nil {
		t.Fatalf("CreateBucketAsync: %v", err)
	}
	bucket, err := bop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateBucketAsync: %v", err)
	}
	e.later(func() {
		_ = cfg.DeleteBucket(context.Background(), &loggingpb.DeleteBucketRequest{Name: bucket.GetName()})
	})
	lop, err := cfg.CreateLink(ctx, &loggingpb.CreateLinkRequest{Parent: bucket.GetName(), LinkId: "inv_link", Link: &loggingpb.Link{Description: "inv"}})
	if err != nil {
		t.Fatalf("CreateLink: %v", err)
	}
	link, err := lop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateLink: %v", err)
	}
	e.later(func() {
		if op, err := cfg.DeleteLink(context.Background(), &loggingpb.DeleteLinkRequest{Name: link.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	n := "//logging.googleapis.com/" + projectByNumberName(link.GetName(), e)
	return &invMade{
		assets: []invAsset{{n, "logging.googleapis.com/Link", false, false}},
		remove: func(ctx context.Context) error {
			op, err := cfg.DeleteLink(ctx, &loggingpb.DeleteLinkRequest{Name: link.GetName()})
			return waitOr(ctx, op, err)
		},
		removed: []string{n},
	}
}

// TestAlloyDBAssetInventory2366 (alloydb): AlloyDB's clusters, instances
// and backups, and Database Migration Service's connection profiles (one
// for the cluster's primary), found by ListAssets, SearchAllResources and
// QueryAssets, their updates and deletions in the history and a feed.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestAlloyDBAssetInventory2366(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvAlloyDB)
	runInventoryCasesAt(t, h, shardEndpoint(h, envSQLResourceManager, EnvResourceManager), "ar4a-", []invCase{{"AlloyDB", invAlloyDB}})
}

// TestMemorystoreAssetInventory2366 (memorystore): Memorystore for
// Valkey's instances, in the one project the shard's Memorystore serves.
// covers: google.cloud.asset.v1.AssetService/ListAssets
func TestMemorystoreAssetInventory2366(t *testing.T) {
	h := New(t)
	_, project := valkeyAdminClient(t, h)
	rm := shardEndpoint(h, envMemorystoreResourceManager, EnvResourceManager)
	e := invEnv{project: project, number: assetProjectNumber(t, h, rm, project)}
	runInventoryCasesIn(t, h, rm, e, []invCase{{"Valkey", invValkey}})
}

func invAlloyDB(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c := alloyDBClients(e.t, h)["grpc"]
	loc := "projects/" + e.project + "/locations/us-central1"
	network := "projects/" + e.project + "/global/networks/default"
	alloyDBPeered(e.t, h, e.project)
	cop, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "inv-adb", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network}, DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16,
		InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "Adb-pass1"}, DisplayName: "before"}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	cl, err := waitLRO(ctx, cop)
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	e.later(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: cl.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cl.GetName(), InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	bop, err := c.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: "inv-adb-b", Backup: &alloydbpb.Backup{ClusterName: cl.GetName()}})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	backup, err := waitLRO(ctx, bop)
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	e.later(func() {
		if op, err := c.DeleteBackup(context.Background(), &alloydbpb.DeleteBackupRequest{Name: backup.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	// A migration's source profile, at the primary's address.
	dms := dmsClient(e.t, h)
	pop, err := dms.CreateConnectionProfile(ctx, &dmspb.CreateConnectionProfileRequest{Parent: loc, ConnectionProfileId: "inv-src",
		ConnectionProfile: &dmspb.ConnectionProfile{DisplayName: "before", ConnectionProfile: &dmspb.ConnectionProfile_Postgresql{
			Postgresql: &dmspb.PostgreSqlConnectionProfile{Host: primary.GetIpAddress(), Port: 5432, Username: "postgres", Password: "Adb-pass1"}}}})
	if err != nil {
		t.Fatalf("CreateConnectionProfile: %v", err)
	}
	prof, err := pop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateConnectionProfile: %v", err)
	}
	e.later(func() {
		if op, err := dms.DeleteConnectionProfile(context.Background(), &dmspb.DeleteConnectionProfileRequest{Name: prof.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	a := "//alloydb.googleapis.com/"
	cn, in, bn := a+cl.GetName(), a+primary.GetName(), a+backup.GetName()
	pn := "//datamigration.googleapis.com/" + prof.GetName()
	return &invMade{
		assets: []invAsset{{cn, "alloydb.googleapis.com/Cluster", false, false}, {in, "alloydb.googleapis.com/Instance", false, false},
			{bn, "alloydb.googleapis.com/Backup", false, false}, {pn, "datamigration.googleapis.com/ConnectionProfile", false, false}},
		update: func(ctx context.Context) error {
			op, err := c.UpdateCluster(ctx, &alloydbpb.UpdateClusterRequest{Cluster: &alloydbpb.Cluster{Name: cl.GetName(), DisplayName: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = waitLRO(ctx, op)
			}
			if err != nil {
				return err
			}
			bo, err := c.UpdateBackup(ctx, &alloydbpb.UpdateBackupRequest{Backup: &alloydbpb.Backup{Name: backup.GetName(), Labels: map[string]string{"k": "v"}},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			if err == nil {
				_, err = waitLRO(ctx, bo)
			}
			if err != nil {
				return err
			}
			po, err := dms.UpdateConnectionProfile(ctx, &dmspb.UpdateConnectionProfileRequest{ConnectionProfile: &dmspb.ConnectionProfile{
				Name: prof.GetName(), DisplayName: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = po.Wait(ctx)
			}
			return err
		},
		updated: []string{cn, bn, pn},
		remove: func(ctx context.Context) error {
			if op, err := dms.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: prof.GetName()}); err != nil {
				return err
			} else if err := op.Wait(ctx); err != nil {
				return err
			}
			op, err := c.DeleteBackup(ctx, &alloydbpb.DeleteBackupRequest{Name: backup.GetName()})
			return waitOr(ctx, op, err)
		},
		removed: []string{pn, bn},
	}
}

func invValkey(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	vc, _ := valkeyAdminClient(e.t, h)
	parent := "projects/" + e.project + "/locations/us-central1"
	name := parent + "/instances/inv-vk"
	op, err := vc.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: "inv-vk", Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0), NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
		Labels:             map[string]string{"stage": "before"},
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: e.project, Network: "projects/" + e.project + "/global/networks/default"}}}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	e.later(func() {
		if op, err := vc.DeleteInstance(context.Background(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	n := "//memorystore.googleapis.com/" + name
	return &invMade{
		assets: []invAsset{{n, "memorystore.googleapis.com/Instance", false, false}},
		update: func(ctx context.Context) error {
			op, err := vc.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{Instance: &memorystorepb.Instance{Name: name,
				Labels: map[string]string{"stage": "after"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			if err == nil {
				_, err = waitLRO(ctx, op)
			}
			return err
		},
		updated: []string{n},
		remove: func(ctx context.Context) error {
			op, err := vc.DeleteInstance(ctx, &memorystorepb.DeleteInstanceRequest{Name: name})
			if err == nil {
				err = waitLRODone(ctx, op)
			}
			return err
		},
		removed: []string{n},
	}
}

func invFilestore(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	g, _ := filestoreClients(e.t, h)
	zone := "projects/" + e.project + "/locations/us-central1-a"
	region := "projects/" + e.project + "/locations/us-central1"
	op, err := g.CreateInstance(ctx, &filestorepb.CreateInstanceRequest{Parent: zone, InstanceId: "inv-fs", Instance: &filestorepb.Instance{
		Tier: filestorepb.Instance_BASIC_HDD, FileShares: fsShare("vol1", 1024), Networks: fsNetwork, Description: "before"}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	inst, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	e.later(func() {
		if op, err := g.DeleteInstance(context.Background(), &filestorepb.DeleteInstanceRequest{Name: inst.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	bop, err := g.CreateBackup(ctx, &filestorepb.CreateBackupRequest{Parent: region, BackupId: "inv-fs-b",
		Backup: &filestorepb.Backup{SourceInstance: inst.GetName(), SourceFileShare: "vol1", Description: "before"}})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	bk, err := bop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	e.later(func() {
		if op, err := g.DeleteBackup(context.Background(), &filestorepb.DeleteBackupRequest{Name: bk.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	f := "//file.googleapis.com/"
	in, bn := f+inst.GetName(), f+bk.GetName()
	return &invMade{
		assets: []invAsset{{in, "file.googleapis.com/Instance", false, false}, {bn, "file.googleapis.com/Backup", false, false}},
		update: func(ctx context.Context) error {
			op, err := g.UpdateInstance(ctx, &filestorepb.UpdateInstanceRequest{Instance: &filestorepb.Instance{Name: inst.GetName(), Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			if err != nil {
				return err
			}
			bo, err := g.UpdateBackup(ctx, &filestorepb.UpdateBackupRequest{Backup: &filestorepb.Backup{Name: bk.GetName(), Description: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = bo.Wait(ctx)
			}
			return err
		},
		updated: []string{in, bn},
		remove: func(ctx context.Context) error {
			op, err := g.DeleteBackup(ctx, &filestorepb.DeleteBackupRequest{Name: bk.GetName()})
			return waitOr(ctx, op, err)
		},
		removed: []string{bn},
	}
}

func invDataflow(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c, err := dataflow.NewJobsV1Beta3Client(ctx, option.WithEndpoint(h.Endpoint(EnvDataflow)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, c.Close)
	// A job with no pipeline: Dataflow lists it, and it stays listed.
	j, err := c.CreateJob(ctx, &dataflowpb.CreateJobRequest{ProjectId: e.project, Location: "us-central1",
		Job: &dataflowpb.Job{Name: "inv-job", Type: dataflowpb.JobType_JOB_TYPE_BATCH}})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	e.later(func() {
		_, _ = c.UpdateJob(context.Background(), &dataflowpb.UpdateJobRequest{ProjectId: e.project, Location: "us-central1", JobId: j.GetId(),
			Job: &dataflowpb.Job{RequestedState: dataflowpb.JobState_JOB_STATE_CANCELLED}})
	})
	n := "//dataflow.googleapis.com/projects/" + e.project + "/locations/us-central1/jobs/" + j.GetId()
	return &invMade{assets: []invAsset{{n, "dataflow.googleapis.com/Job", false, false}}}
}
