package dataform

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// failingTables fails the SQL that mentions fail_me.
type failingTables struct{ fakeTables }

func (f *failingTables) Exec(_ context.Context, _, _, sql string) (string, error) {
	if strings.Contains(sql, "fail_me") {
		return "", errors.New("boom")
	}
	return "j", nil
}

type sentEvent struct {
	parent string
	ev     map[string]any
}

type recorder struct {
	mu   sync.Mutex
	sent []sentEvent
	err  error
}

func (r *recorder) emit(_ context.Context, parent string, ev *structpb.Struct) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, sentEvent{parent, ev.AsMap()})
	return r.err
}

func lineageCompilation(name string, enabled bool) *compilation {
	tgt := func(n string) *dfpb.Target { return &dfpb.Target{Database: "proj", Schema: "ds", Name: n} }
	return &compilation{Lineage: enabled, C: &dfpb.CompilationResult{Name: name, DataformCoreVersion: "3.0.0",
		CodeCompilationConfig: &dfpb.CodeCompilationConfig{DefaultLocation: "US"}},
		Actions: []*dfpb.CompilationResultAction{
			{Target: tgt("src"), CompiledObject: &dfpb.CompilationResultAction_Declaration_{Declaration: &dfpb.CompilationResultAction_Declaration{}}},
			{Target: tgt("out"), CompiledObject: &dfpb.CompilationResultAction_Relation_{Relation: &dfpb.CompilationResultAction_Relation{SelectQuery: "SELECT * FROM `proj.ds.src`",
				RelationType: dfpb.CompilationResultAction_Relation_TABLE, DependencyTargets: []*dfpb.Target{tgt("src")}}}},
			{Target: tgt("op"), CompiledObject: &dfpb.CompilationResultAction_Operations_{Operations: &dfpb.CompilationResultAction_Operations{Queries: []string{"SELECT 1"},
				DependencyTargets: []*dfpb.Target{tgt("out")}}}},
			{Target: tgt("bad"), CompiledObject: &dfpb.CompilationResultAction_Relation_{Relation: &dfpb.CompilationResultAction_Relation{SelectQuery: "SELECT fail_me",
				RelationType: dfpb.CompilationResultAction_Relation_TABLE, DependencyTargets: []*dfpb.Target{tgt("src")}}}},
		}}
}

// An invocation whose effective lineage emission mode is ENABLED sends
// each BigQuery action's START and COMPLETE or FAIL, as Dataform's
// LineagePayloadBuilder builds them (#2783).
func TestInvocationsEmitOpenLineageEvents(t *testing.T) {
	ctx := context.Background()
	rec := &recorder{}
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	s, err := NewServer(Options{DataDir: t.TempDir(), Warehouse: &failingTables{}, Lineage: rec.emit, Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	repo, err := s.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: "projects/proj/locations/us-central1", RepositoryId: "repo", Repository: &dfpb.Repository{}})
	if err != nil {
		t.Fatal(err)
	}
	on, off := repo.GetName()+"/compilationResults/on", repo.GetName()+"/compilationResults/off"
	s.mu.Lock()
	s.compilations[on] = lineageCompilation(on, true)
	s.compilations[off] = lineageCompilation(off, false)
	s.mu.Unlock()

	if _, err := s.CreateWorkflowInvocation(ctx, &dfpb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: &dfpb.WorkflowInvocation{
		CompilationSource: &dfpb.WorkflowInvocation_CompilationResult{CompilationResult: off}}}); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	if len(rec.sent) != 0 {
		t.Fatalf("lineage disabled sent %d events", len(rec.sent))
	}
	inv, err := s.CreateWorkflowInvocation(ctx, &dfpb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: &dfpb.WorkflowInvocation{
		CompilationSource: &dfpb.WorkflowInvocation_CompilationResult{CompilationResult: on}}})
	if err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	byAction := map[string][]map[string]any{}
	for _, e := range rec.sent {
		job := e.ev["job"].(map[string]any)
		name := job["facets"].(map[string]any)["gcp_bq_pipelines_job"].(map[string]any)["actionName"].(string)
		byAction[name] = append(byAction[name], e.ev)
		if e.parent != "projects/proj/locations/us" || job["namespace"] != "dataform" || job["name"] != "proj.us.repo."+strings.TrimPrefix(name, "proj.") {
			t.Errorf("event to %s, job %v", e.parent, job)
		}
	}
	types := func(name string) string {
		var out []string
		for _, e := range byAction[name] {
			out = append(out, e["eventType"].(string))
		}
		return strings.Join(out, ",")
	}
	if len(byAction) != 3 || types("proj.ds.out") != "START,COMPLETE" || types("proj.ds.op") != "START,COMPLETE" || types("proj.ds.bad") != "START,FAIL" {
		t.Fatalf("events %v", byAction)
	}
	complete := byAction["proj.ds.out"][1]
	if in := complete["inputs"].([]any); len(in) != 1 || in[0].(map[string]any)["name"] != "proj.ds.src" || in[0].(map[string]any)["namespace"] != "bigquery" {
		t.Errorf("COMPLETE inputs %v", in)
	}
	if out := complete["outputs"].([]any); len(out) != 1 || out[0].(map[string]any)["name"] != "proj.ds.out" {
		t.Errorf("COMPLETE outputs %v", out)
	}
	if complete["run"].(map[string]any)["runId"] != byAction["proj.ds.out"][0]["run"].(map[string]any)["runId"] {
		t.Error("START and COMPLETE have different run IDs")
	}
	parentOf := func(e map[string]any) any {
		return e["run"].(map[string]any)["facets"].(map[string]any)["parent"].(map[string]any)["run"].(map[string]any)["runId"]
	}
	if parentOf(complete) != parentOf(byAction["proj.ds.bad"][0]) {
		t.Error("an invocation's actions have different parent runs")
	}
	// An operations action without hasOutput names no datasets; a FAIL
	// none either.
	for _, e := range []map[string]any{byAction["proj.ds.op"][1], byAction["proj.ds.bad"][1]} {
		if len(e["inputs"].([]any))+len(e["outputs"].([]any)) != 0 {
			t.Errorf("event has datasets: %v", e)
		}
	}
	if got, _ := s.GetWorkflowInvocation(ctx, &dfpb.GetWorkflowInvocationRequest{Name: inv.GetName()}); got.GetState() != dfpb.WorkflowInvocation_FAILED {
		t.Errorf("invocation %v", got.GetState())
	}

	// PERMISSION_DENIED (the API disabled) stops the invocation's other
	// emissions and fails nothing.
	rec.sent, rec.err = nil, status.Error(codes.PermissionDenied, "Data Lineage API has not been used")
	if _, err := s.CreateWorkflowInvocation(ctx, &dfpb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: &dfpb.WorkflowInvocation{
		CompilationSource: &dfpb.WorkflowInvocation_CompilationResult{CompilationResult: on}}}); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	if len(rec.sent) != 1 {
		t.Errorf("%d events after PERMISSION_DENIED, want 1", len(rec.sent))
	}
}

// The events' location is the code compilation config's default location,
// else the one workflow_settings.yaml gives (Dataform core's
// projectConfig.defaultLocation); with neither, nothing is sent.
func TestLineageLocationFromWorkflowSettings(t *testing.T) {
	g, err := parseGraph([]byte(`{"projectConfig":{"lineageEnabled":true,"defaultLocation":"EU"}}`))
	if err != nil || g.ProjectConfig.DefaultLocation != "EU" {
		t.Fatalf("projectConfig.defaultLocation = %q, %v", g.ProjectConfig.DefaultLocation, err)
	}
	s := &Server{opts: Options{Lineage: func(context.Context, string, *structpb.Struct) error { return nil }}, lineage: map[string]int32{}}
	for _, c := range []struct{ config, settings, want string }{{"US", "EU", "us"}, {"", "EU", "eu"}, {"", "", ""}} {
		comp := &compilation{Lineage: true, Location: c.settings, C: &dfpb.CompilationResult{
			CodeCompilationConfig: &dfpb.CodeCompilationConfig{DefaultLocation: c.config}}}
		if got := s.lineageFor("projects/p/locations/l/repositories/r/workflowInvocations/i", comp).location; got != c.want {
			t.Errorf("config %q, settings %q: location %q, want %q", c.config, c.settings, got, c.want)
		}
	}
}
