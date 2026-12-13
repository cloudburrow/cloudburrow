package dataform

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	b1pb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// v1beta1's InvocationConfig.lineage_emission_mode and
// effective_lineage_emission_mode (#2762), through the official v1beta1
// gRPC and REST clients.
func TestBetaLineageEmissionMode(t *testing.T) {
	ctx := context.Background()
	state := filepath.Join(t.TempDir(), "state.json")
	s, err := NewServer(Options{DataDir: t.TempDir(), State: state, Warehouse: &fakeTables{}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, rc := betaClients(t, s)
	const parent = "projects/p/locations/us-central1"
	repo, err := c.CreateRepository(ctx, &b1pb.CreateRepositoryRequest{Parent: parent, RepositoryId: "r", Repository: &b1pb.Repository{}})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := c.CreateReleaseConfig(ctx, &b1pb.CreateReleaseConfigRequest{Parent: repo.GetName(), ReleaseConfigId: "rel",
		ReleaseConfig: &b1pb.ReleaseConfig{GitCommitish: "main"}})
	if err != nil {
		t.Fatal(err)
	}
	// Two compilations with no actions: one of a project with
	// lineage.enabled, one without.
	on, off := repo.GetName()+"/compilationResults/on", repo.GetName()+"/compilationResults/off"
	s.mu.Lock()
	s.compilations[on] = &compilation{C: &dfpb.CompilationResult{Name: on}, Lineage: true}
	s.compilations[off] = &compilation{C: &dfpb.CompilationResult{Name: off}}
	s.releases[rel.GetName()].ReleaseCompilationResult = on
	s.mu.Unlock()

	mode := func(m b1pb.InvocationConfig_LineageEmissionMode) *b1pb.InvocationConfig {
		return &b1pb.InvocationConfig{LineageEmissionMode: m.Enum()}
	}
	if _, err := c.CreateWorkflowConfig(ctx, &b1pb.CreateWorkflowConfigRequest{Parent: repo.GetName(), WorkflowConfigId: "bad",
		WorkflowConfig: &b1pb.WorkflowConfig{ReleaseConfig: rel.GetName(), InvocationConfig: mode(7)}}); code(err) != codes.InvalidArgument {
		t.Fatalf("lineage_emission_mode 7: %v, want INVALID_ARGUMENT", err)
	}
	wc, err := c.CreateWorkflowConfig(ctx, &b1pb.CreateWorkflowConfigRequest{Parent: repo.GetName(), WorkflowConfigId: "wc",
		WorkflowConfig: &b1pb.WorkflowConfig{ReleaseConfig: rel.GetName(), InvocationConfig: mode(b1pb.InvocationConfig_DISABLED)}})
	if err != nil {
		t.Fatal(err)
	}
	if wc.GetInvocationConfig().GetLineageEmissionMode() != b1pb.InvocationConfig_DISABLED || wc.GetInvocationConfig().EffectiveLineageEmissionMode != 0 {
		t.Fatalf("created workflow config's invocation_config = %v; want DISABLED, no effective mode", wc.GetInvocationConfig())
	}
	if got, err := rc.GetWorkflowConfig(ctx, &b1pb.GetWorkflowConfigRequest{Name: wc.GetName()}); err != nil ||
		got.GetInvocationConfig().GetLineageEmissionMode() != b1pb.InvocationConfig_DISABLED {
		t.Fatalf("REST get = %v, %v", got.GetInvocationConfig(), err)
	}

	invoke := func(src *b1pb.WorkflowInvocation) *b1pb.WorkflowInvocation {
		t.Helper()
		inv, err := c.CreateWorkflowInvocation(ctx, &b1pb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: src})
		if err != nil {
			t.Fatal(err)
		}
		s.wg.Wait()
		return inv
	}
	eff := func(i *b1pb.WorkflowInvocation) b1pb.InvocationConfig_LineageEmissionMode {
		return i.GetInvocationConfig().GetEffectiveLineageEmissionMode()
	}
	// The workflow config's override beats the project's lineage.enabled.
	byConfig := invoke(&b1pb.WorkflowInvocation{CompilationSource: &b1pb.WorkflowInvocation_WorkflowConfig{WorkflowConfig: wc.GetName()}})
	if eff(byConfig) != b1pb.InvocationConfig_DISABLED || byConfig.GetInvocationConfig().GetLineageEmissionMode() != b1pb.InvocationConfig_DISABLED {
		t.Errorf("invocation of the workflow config = %v; want DISABLED, DISABLED", byConfig.GetInvocationConfig())
	}
	// No override: workflow_settings.yaml's lineage.enabled, else DISABLED.
	if i := invoke(&b1pb.WorkflowInvocation{CompilationSource: &b1pb.WorkflowInvocation_CompilationResult{CompilationResult: on}}); eff(i) != b1pb.InvocationConfig_ENABLED || i.GetInvocationConfig().LineageEmissionMode != nil {
		t.Errorf("lineage.enabled, no override = %v; want effective ENABLED", i.GetInvocationConfig())
	}
	if i := invoke(&b1pb.WorkflowInvocation{CompilationSource: &b1pb.WorkflowInvocation_CompilationResult{CompilationResult: off}}); eff(i) != b1pb.InvocationConfig_DISABLED {
		t.Errorf("no lineage.enabled, no override = %v; want effective DISABLED", i.GetInvocationConfig())
	}
	forced := invoke(&b1pb.WorkflowInvocation{CompilationSource: &b1pb.WorkflowInvocation_CompilationResult{CompilationResult: off},
		InvocationConfig: mode(b1pb.InvocationConfig_ENABLED)})
	if eff(forced) != b1pb.InvocationConfig_ENABLED || forced.GetInvocationConfig().GetLineageEmissionMode() != b1pb.InvocationConfig_ENABLED {
		t.Errorf("override ENABLED = %v", forced.GetInvocationConfig())
	}
	if _, err := c.CreateWorkflowInvocation(ctx, &b1pb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: &b1pb.WorkflowInvocation{
		CompilationSource: &b1pb.WorkflowInvocation_CompilationResult{CompilationResult: off}, InvocationConfig: mode(9)}}); code(err) != codes.InvalidArgument {
		t.Errorf("an invocation's lineage_emission_mode 9: %v, want INVALID_ARGUMENT", err)
	}
	got, err := rc.GetWorkflowInvocation(ctx, &b1pb.GetWorkflowInvocationRequest{Name: forced.GetName()})
	if err != nil || eff(got) != b1pb.InvocationConfig_ENABLED {
		t.Errorf("REST get of the invocation = %v, %v", got.GetInvocationConfig(), err)
	}
	it := c.ListWorkflowInvocations(ctx, &b1pb.ListWorkflowInvocationsRequest{Parent: repo.GetName()})
	for {
		i, err := it.Next()
		if err != nil {
			break
		}
		if eff(i) == b1pb.InvocationConfig_LINEAGE_EMISSION_MODE_UNSPECIFIED {
			t.Errorf("listed invocation %s has no effective mode", i.GetName())
		}
	}

	// Only the override, by its own mask path; v1 has nothing to update.
	up, err := c.UpdateWorkflowConfig(ctx, &b1pb.UpdateWorkflowConfigRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"invocation_config.lineage_emission_mode"}},
		WorkflowConfig: &b1pb.WorkflowConfig{Name: wc.GetName(), InvocationConfig: mode(b1pb.InvocationConfig_ENABLED)}})
	if err != nil || up.GetInvocationConfig().GetLineageEmissionMode() != b1pb.InvocationConfig_ENABLED || up.GetReleaseConfig() != rel.GetName() {
		t.Fatalf("updated = %v, %v", up, err)
	}
	// invocation_config replaces the whole config, the override with it.
	up, err = c.UpdateWorkflowConfig(ctx, &b1pb.UpdateWorkflowConfigRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"invocation_config"}},
		WorkflowConfig: &b1pb.WorkflowConfig{Name: wc.GetName(), InvocationConfig: &b1pb.InvocationConfig{FullyRefreshIncrementalTablesEnabled: true}}})
	if err != nil || up.GetInvocationConfig().LineageEmissionMode != nil || !up.GetInvocationConfig().GetFullyRefreshIncrementalTablesEnabled() {
		t.Fatalf("replaced = %v, %v", up.GetInvocationConfig(), err)
	}
	// The earlier invocation keeps the override it ran with.
	if got, err := c.GetWorkflowInvocation(ctx, &b1pb.GetWorkflowInvocationRequest{Name: byConfig.GetName()}); err != nil || eff(got) != b1pb.InvocationConfig_DISABLED {
		t.Errorf("the config's earlier invocation = %v, %v; want DISABLED", got.GetInvocationConfig(), err)
	}

	// The overrides and lineage.enabled persist.
	s.wg.Wait()
	s2, err := NewServer(Options{DataDir: t.TempDir(), State: state, Warehouse: &fakeTables{}})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.mu.Lock()
	defer s2.mu.Unlock()
	if s2.lineage[forced.GetName()] != int32(b1pb.InvocationConfig_ENABLED) || s2.lineage[byConfig.GetName()] != int32(b1pb.InvocationConfig_DISABLED) {
		t.Errorf("reloaded overrides = %v", s2.lineage)
	}
	if _, ok := s2.lineage[wc.GetName()]; ok {
		t.Errorf("the cleared workflow config override came back: %v", s2.lineage)
	}
}

// Dataform core's compiled graph: projectConfig.lineageEnabled is read, and
// a property graph (CompilationResultAction.property_graph, which
// CloudBurrow's BigQuery cannot create) is a compilation error naming it,
// never an action dropped silently.
func TestCompiledGraphLineageAndPropertyGraphs(t *testing.T) {
	g, err := parseGraph([]byte(`{"projectConfig":{"lineageEnabled":true},
		"propertyGraphs":[{"target":{"database":"p","schema":"d","name":"g"},"fileName":"definitions/g.sqlx"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !g.ProjectConfig.LineageEnabled {
		t.Error("projectConfig.lineageEnabled was not read")
	}
	errs := g.errors("p")
	if len(errs) != 1 || errs[0].GetPath() != "definitions/g.sqlx" || errs[0].GetActionTarget().GetName() != "g" {
		t.Errorf("errors = %v; want one naming the property graph", errs)
	}
	if acts := g.actions("p"); len(acts) != 0 {
		t.Errorf("actions = %v; want none", acts)
	}
}

// CreateWorkspaceLongRunning (v1 and v1beta1, #2762): a done operation whose
// response is the workspace and whose metadata is CreateWorkspaceMetadata.
func TestCreateWorkspaceLongRunning(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	s, err := NewServer(Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, rc := betaClients(t, s)
	const parent = "projects/p/locations/us-central1"
	repo, err := c.CreateRepository(ctx, &b1pb.CreateRepositoryRequest{Parent: parent, RepositoryId: "r", Repository: &b1pb.Repository{}})
	if err != nil {
		t.Fatal(err)
	}
	// REST: POST .../workspaces:createLongRunning.
	rop, err := rc.CreateWorkspaceLongRunning(ctx, &b1pb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "rest", Workspace: &b1pb.Workspace{}})
	if err != nil {
		t.Fatalf("REST: %v", err)
	}
	if rw, err := rop.Wait(ctx); err != nil || rw.GetName() != repo.GetName()+"/workspaces/rest" {
		t.Fatalf("REST workspace = %v, %v", rw, err)
	}
	op, err := c.CreateWorkspaceLongRunning(ctx, &b1pb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "w",
		Workspace: &b1pb.Workspace{EnableBranchManagement: ptr(true)}})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ws.GetName() != repo.GetName()+"/workspaces/w" || !ws.GetEnableBranchManagement() {
		t.Errorf("workspace = %v", ws)
	}
	md, err := op.Metadata()
	if err != nil {
		t.Fatal(err)
	}
	if md.GetState() != b1pb.CreateWorkspaceMetadata_SUCCEEDED || md.GetTarget() != ws.GetName() || md.GetId() == "" ||
		!md.GetCreateWorkspaceRequest().GetWorkspace().GetEnableBranchManagement() {
		t.Errorf("metadata = %v", md)
	}
	// Again: the workspace exists.
	if _, err := c.CreateWorkspaceLongRunning(ctx, &b1pb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "w", Workspace: &b1pb.Workspace{}}); code(err) != codes.AlreadyExists {
		t.Errorf("a second create: %v, want ALREADY_EXISTS", err)
	}
	// v1.
	v1op, err := s.CreateWorkspaceLongRunning(ctx, &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "v", Workspace: &dfpb.Workspace{}})
	if err != nil {
		t.Fatal(err)
	}
	w := &dfpb.Workspace{}
	if !v1op.GetDone() || v1op.GetResponse().UnmarshalTo(w) != nil || w.GetName() != repo.GetName()+"/workspaces/v" {
		t.Errorf("v1 operation = %v", v1op)
	}
	if _, err := s.CreateWorkspaceLongRunning(ctx, &dfpb.CreateWorkspaceRequest{Parent: "nope", WorkspaceId: "x"}); code(err) != codes.InvalidArgument {
		t.Errorf("a bad parent: %v", err)
	}
}
