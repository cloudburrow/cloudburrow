//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	dataformb1 "cloud.google.com/go/dataform/apiv1beta1"
	b1pb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.dataform.v1beta1.Dataform/CreateWorkflowConfig, google.cloud.dataform.v1beta1.Dataform/UpdateWorkflowConfig, google.cloud.dataform.v1beta1.Dataform/GetWorkflowConfig, google.cloud.dataform.v1beta1.Dataform/ListWorkflowConfigs, google.cloud.dataform.v1beta1.Dataform/CreateWorkflowInvocation, google.cloud.dataform.v1beta1.Dataform/GetWorkflowInvocation, google.cloud.dataform.v1beta1.Dataform/ListWorkflowInvocations
//
// TestDataformV1beta1LineageEmissionMode2772 (#2772): v1beta1's
// InvocationConfig.lineage_emission_mode and effective_lineage_emission_mode
// through the official v1beta1 clients (gRPC and REST), wherever the fields
// exist: a workflow invocation and a workflow config (a repository and a
// release config have no InvocationConfig).
//
//   - Every combination of the project's workflow_settings.yaml lineage
//     (absent, `enabled: true`, `enabled: false`) and the invocation's
//     override (unset, ENABLED, DISABLED): the override is returned as
//     given, and the effective mode is the override, else the settings
//     file's value, else DISABLED (dataform-co/dataform docs/lineage.md:
//     "Unset | Unset | ... | Disabled (default)").
//   - Workflow configs keep an override (create, update by
//     `invocation_config.lineage_emission_mode`, clear by
//     `invocation_config`), report no effective mode, and an invocation of
//     the config takes the config's override.
//   - A value outside the enum is INVALID_ARGUMENT on create and update.
func TestDataformV1beta1LineageEmissionMode2772(t *testing.T) {
	h := New(t)
	clients := dataformBetaClients(t, h)
	bq, project := dataformBigQuery(t, h)
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required: Dataform core runs in a container")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	t.Cleanup(cancel)
	c, rest := clients["grpc"], clients["rest"]
	both := []*dataformb1.Client{c, rest}
	parent := fmt.Sprintf("projects/%s/locations/us-central1", project)
	sfx := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	dataset := "dfl_" + sfx
	t.Cleanup(func() { _ = bq.Dataset(dataset).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(dataset).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create the dataset: %v", err)
	}
	repo, err := rest.CreateRepository(ctx, &b1pb.CreateRepositoryRequest{Parent: parent, RepositoryId: "l" + sfx, Repository: &b1pb.Repository{}})
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	t.Cleanup(func() {
		_ = c.DeleteRepository(context.Background(), &b1pb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
	})
	ws, err := c.CreateWorkspace(ctx, &b1pb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "dev", Workspace: &b1pb.Workspace{}})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	write := func(path, body string) {
		t.Helper()
		if _, err := c.WriteFile(ctx, &b1pb.WriteFileRequest{Workspace: ws.GetName(), Path: path, Contents: []byte(body)}); err != nil {
			t.Fatalf("WriteFile %s: %v", path, err)
		}
	}
	write("definitions/one.sqlx", "config { type: \"table\" }\nselect 1 as n\n")
	base := fmt.Sprintf("defaultProject: %s\ndefaultLocation: US\ndefaultDataset: %s\ndataformCoreVersion: 3.1.6\n", project, dataset)
	settings := []struct {
		name, yaml string
		want       b1pb.InvocationConfig_LineageEmissionMode
	}{
		{"no lineage setting", base, b1pb.InvocationConfig_DISABLED},
		{"lineage.enabled true", base + "lineage:\n  enabled: true\n", b1pb.InvocationConfig_ENABLED},
		{"lineage.enabled false", base + "lineage:\n  enabled: false\n", b1pb.InvocationConfig_DISABLED},
	}
	comps := make([]string, len(settings))
	for i, s := range settings {
		write("workflow_settings.yaml", s.yaml)
		comp, err := both[i%2].CreateCompilationResult(ctx, &b1pb.CreateCompilationResultRequest{Parent: repo.GetName(),
			CompilationResult: &b1pb.CompilationResult{Source: &b1pb.CompilationResult_Workspace{Workspace: ws.GetName()}}})
		if err != nil || len(comp.GetCompilationErrors()) > 0 {
			t.Fatalf("CreateCompilationResult(%s) = %v, %v", s.name, comp, err)
		}
		comps[i] = comp.GetName()
	}

	wait := func(name string) *b1pb.WorkflowInvocation {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			got, err := c.GetWorkflowInvocation(ctx, &b1pb.GetWorkflowInvocationRequest{Name: name})
			if err != nil {
				t.Fatalf("GetWorkflowInvocation: %v", err)
			}
			if got.GetState() != b1pb.WorkflowInvocation_RUNNING && got.GetState() != b1pb.WorkflowInvocation_CANCELING {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("invocation %s still %v", name, got.GetState())
			}
			time.Sleep(time.Second)
		}
	}
	// checkOverride asserts an InvocationConfig's override (nil: none).
	checkOverride := func(what string, ic *b1pb.InvocationConfig, override *b1pb.InvocationConfig_LineageEmissionMode) {
		t.Helper()
		set := ic != nil && ic.LineageEmissionMode != nil
		switch {
		case override == nil && set:
			t.Errorf("%s: lineage_emission_mode = %v, want unset", what, ic.GetLineageEmissionMode())
		case override != nil && (!set || ic.GetLineageEmissionMode() != *override):
			t.Errorf("%s: lineage_emission_mode = %v (set %v), want %v", what, ic.GetLineageEmissionMode(), set, *override)
		}
	}
	// check asserts an invocation's override (nil: none) and effective mode.
	check := func(what string, inv *b1pb.WorkflowInvocation, override *b1pb.InvocationConfig_LineageEmissionMode, eff b1pb.InvocationConfig_LineageEmissionMode) {
		t.Helper()
		ic := inv.GetInvocationConfig()
		checkOverride(what, ic, override)
		if got := ic.GetEffectiveLineageEmissionMode(); got != eff {
			t.Errorf("%s: effective_lineage_emission_mode = %v, want %v", what, got, eff)
		}
	}

	// Every settings file x every override, on a compilation result.
	overrides := []*b1pb.InvocationConfig_LineageEmissionMode{nil, b1pb.InvocationConfig_ENABLED.Enum(), b1pb.InvocationConfig_DISABLED.Enum()}
	type run struct {
		what     string
		name     string
		override *b1pb.InvocationConfig_LineageEmissionMode
		eff      b1pb.InvocationConfig_LineageEmissionMode
	}
	var runs []run
	n := 0
	for i, s := range settings {
		for _, o := range overrides {
			eff := s.want
			if o != nil {
				eff = *o
			}
			what := fmt.Sprintf("%s, override %v", s.name, o)
			if o == nil {
				what = s.name + ", no override"
			}
			wi := &b1pb.WorkflowInvocation{CompilationSource: &b1pb.WorkflowInvocation_CompilationResult{CompilationResult: comps[i]}}
			if o != nil {
				wi.InvocationConfig = &b1pb.InvocationConfig{LineageEmissionMode: o}
			}
			inv, err := both[n%2].CreateWorkflowInvocation(ctx, &b1pb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: wi})
			n++
			if err != nil {
				t.Fatalf("CreateWorkflowInvocation(%s): %v", what, err)
			}
			check("CreateWorkflowInvocation("+what+")", inv, o, eff)
			// One at a time: each replaces the same table.
			got := wait(inv.GetName())
			if got.GetState() != b1pb.WorkflowInvocation_SUCCEEDED {
				t.Errorf("%s: the invocation = %v", what, got)
			}
			check("GetWorkflowInvocation("+what+")", got, o, eff)
			runs = append(runs, run{what, inv.GetName(), o, eff})
		}
	}
	listed := map[string]*b1pb.WorkflowInvocation{}
	for it := rest.ListWorkflowInvocations(ctx, &b1pb.ListWorkflowInvocationsRequest{Parent: repo.GetName()}); ; {
		x, err := it.Next()
		if err != nil {
			break
		}
		listed[x.GetName()] = x
	}
	for _, r := range runs {
		if x := listed[r.name]; x == nil {
			t.Errorf("ListWorkflowInvocations does not list %s", r.what)
		} else {
			check("ListWorkflowInvocations("+r.what+")", x, r.override, r.eff)
		}
	}

	// A value outside the enum.
	bad := b1pb.InvocationConfig_LineageEmissionMode(7).Enum()
	for _, cl := range both {
		if _, err := cl.CreateWorkflowInvocation(ctx, &b1pb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: &b1pb.WorkflowInvocation{
			CompilationSource: &b1pb.WorkflowInvocation_CompilationResult{CompilationResult: comps[0]},
			InvocationConfig:  &b1pb.InvocationConfig{LineageEmissionMode: bad}}}); betaCode(err) != codes.InvalidArgument {
			t.Errorf("CreateWorkflowInvocation with lineage_emission_mode 7: %v, want INVALID_ARGUMENT", err)
		}
	}

	// Workflow configs, on a release whose settings enable lineage.
	write("workflow_settings.yaml", settings[1].yaml)
	if _, err := c.CommitWorkspaceChanges(ctx, &b1pb.CommitWorkspaceChangesRequest{Name: ws.GetName(), CommitMessage: "lineage on",
		Author: &b1pb.CommitAuthor{Name: "Ada", EmailAddress: "ada@example.com"}}); err != nil {
		t.Fatalf("CommitWorkspaceChanges: %v", err)
	}
	if _, err := c.PushGitCommits(ctx, &b1pb.PushGitCommitsRequest{Name: ws.GetName()}); err != nil {
		t.Fatalf("PushGitCommits: %v", err)
	}
	rc, err := c.CreateReleaseConfig(ctx, &b1pb.CreateReleaseConfigRequest{Parent: repo.GetName(), ReleaseConfigId: "prod",
		ReleaseConfig: &b1pb.ReleaseConfig{GitCommitish: "main"}})
	if err != nil {
		t.Fatalf("CreateReleaseConfig: %v", err)
	}
	rcomp, err := c.CreateCompilationResult(ctx, &b1pb.CreateCompilationResultRequest{Parent: repo.GetName(),
		CompilationResult: &b1pb.CompilationResult{Source: &b1pb.CompilationResult_ReleaseConfig{ReleaseConfig: rc.GetName()}}})
	if err != nil || len(rcomp.GetCompilationErrors()) > 0 {
		t.Fatalf("CreateCompilationResult(release config) = %v, %v", rcomp, err)
	}
	if _, err := rest.UpdateReleaseConfig(ctx, &b1pb.UpdateReleaseConfigRequest{ReleaseConfig: &b1pb.ReleaseConfig{Name: rc.GetName(), ReleaseCompilationResult: rcomp.GetName()},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"release_compilation_result"}}}); err != nil {
		t.Fatalf("UpdateReleaseConfig: %v", err)
	}
	for _, cl := range both {
		if _, err := cl.CreateWorkflowConfig(ctx, &b1pb.CreateWorkflowConfigRequest{Parent: repo.GetName(), WorkflowConfigId: "bad",
			WorkflowConfig: &b1pb.WorkflowConfig{ReleaseConfig: rc.GetName(), InvocationConfig: &b1pb.InvocationConfig{LineageEmissionMode: bad}}}); betaCode(err) != codes.InvalidArgument {
			t.Errorf("CreateWorkflowConfig with lineage_emission_mode 7: %v, want INVALID_ARGUMENT", err)
		}
	}
	configs := map[string]*b1pb.InvocationConfig_LineageEmissionMode{
		"lineage-on": b1pb.InvocationConfig_ENABLED.Enum(), "lineage-off": b1pb.InvocationConfig_DISABLED.Enum(), "lineage-unset": nil,
	}
	checkConfig := func(what string, wc *b1pb.WorkflowConfig, override *b1pb.InvocationConfig_LineageEmissionMode) {
		t.Helper()
		ic := wc.GetInvocationConfig()
		checkOverride(what, ic, override)
		if got := ic.GetEffectiveLineageEmissionMode(); got != b1pb.InvocationConfig_LINEAGE_EMISSION_MODE_UNSPECIFIED {
			t.Errorf("%s: a workflow config's effective_lineage_emission_mode = %v, want unset", what, got)
		}
	}
	names := map[string]string{}
	n = 0
	for id, o := range configs {
		wc := &b1pb.WorkflowConfig{ReleaseConfig: rc.GetName()}
		if o != nil {
			wc.InvocationConfig = &b1pb.InvocationConfig{LineageEmissionMode: o}
		}
		got, err := both[n%2].CreateWorkflowConfig(ctx, &b1pb.CreateWorkflowConfigRequest{Parent: repo.GetName(), WorkflowConfigId: id, WorkflowConfig: wc})
		n++
		if err != nil {
			t.Fatalf("CreateWorkflowConfig(%s): %v", id, err)
		}
		checkConfig("CreateWorkflowConfig("+id+")", got, o)
		names[id] = got.GetName()
		got, err = both[n%2].GetWorkflowConfig(ctx, &b1pb.GetWorkflowConfigRequest{Name: got.GetName()})
		if err != nil {
			t.Fatalf("GetWorkflowConfig(%s): %v", id, err)
		}
		checkConfig("GetWorkflowConfig("+id+")", got, o)
	}
	seen := 0
	for it := c.ListWorkflowConfigs(ctx, &b1pb.ListWorkflowConfigsRequest{Parent: repo.GetName()}); ; {
		x, err := it.Next()
		if err != nil {
			break
		}
		for id, name := range names {
			if x.GetName() == name {
				checkConfig("ListWorkflowConfigs("+id+")", x, configs[id])
				seen++
			}
		}
	}
	if seen != len(names) {
		t.Errorf("ListWorkflowConfigs listed %d of the %d configs", seen, len(names))
	}
	invokeConfig := func(cl *dataformb1.Client, id string, override *b1pb.InvocationConfig_LineageEmissionMode, eff b1pb.InvocationConfig_LineageEmissionMode) {
		t.Helper()
		inv, err := cl.CreateWorkflowInvocation(ctx, &b1pb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: &b1pb.WorkflowInvocation{
			CompilationSource: &b1pb.WorkflowInvocation_WorkflowConfig{WorkflowConfig: names[id]}}})
		if err != nil {
			t.Fatalf("CreateWorkflowInvocation(workflow config %s): %v", id, err)
		}
		got := wait(inv.GetName())
		if got.GetState() != b1pb.WorkflowInvocation_SUCCEEDED || got.GetResolvedCompilationResult() != rcomp.GetName() {
			t.Errorf("the invocation of %s = %v", id, got)
		}
		check("an invocation of workflow config "+id, got, override, eff)
	}
	invokeConfig(c, "lineage-on", b1pb.InvocationConfig_ENABLED.Enum(), b1pb.InvocationConfig_ENABLED)
	invokeConfig(rest, "lineage-off", b1pb.InvocationConfig_DISABLED.Enum(), b1pb.InvocationConfig_DISABLED)
	invokeConfig(c, "lineage-unset", nil, b1pb.InvocationConfig_ENABLED)

	// Update the override alone, then clear it with the whole invocation_config.
	for _, cl := range both {
		if _, err := cl.UpdateWorkflowConfig(ctx, &b1pb.UpdateWorkflowConfigRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"invocation_config.lineage_emission_mode"}},
			WorkflowConfig: &b1pb.WorkflowConfig{Name: names["lineage-unset"], InvocationConfig: &b1pb.InvocationConfig{LineageEmissionMode: bad}}}); betaCode(err) != codes.InvalidArgument {
			t.Errorf("UpdateWorkflowConfig with lineage_emission_mode 7: %v, want INVALID_ARGUMENT", err)
		}
	}
	up, err := rest.UpdateWorkflowConfig(ctx, &b1pb.UpdateWorkflowConfigRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"invocation_config.lineage_emission_mode"}},
		WorkflowConfig: &b1pb.WorkflowConfig{Name: names["lineage-unset"], InvocationConfig: &b1pb.InvocationConfig{LineageEmissionMode: b1pb.InvocationConfig_DISABLED.Enum()}}})
	if err != nil {
		t.Fatalf("UpdateWorkflowConfig(invocation_config.lineage_emission_mode): %v", err)
	}
	checkConfig("UpdateWorkflowConfig(lineage-unset -> DISABLED)", up, b1pb.InvocationConfig_DISABLED.Enum())
	if up.GetReleaseConfig() != rc.GetName() {
		t.Errorf("UpdateWorkflowConfig(invocation_config.lineage_emission_mode) changed release_config: %v", up)
	}
	invokeConfig(c, "lineage-unset", b1pb.InvocationConfig_DISABLED.Enum(), b1pb.InvocationConfig_DISABLED)
	up, err = c.UpdateWorkflowConfig(ctx, &b1pb.UpdateWorkflowConfigRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"invocation_config"}},
		WorkflowConfig: &b1pb.WorkflowConfig{Name: names["lineage-off"], InvocationConfig: &b1pb.InvocationConfig{}}})
	if err != nil {
		t.Fatalf("UpdateWorkflowConfig(invocation_config): %v", err)
	}
	checkConfig("UpdateWorkflowConfig(lineage-off, invocation_config cleared)", up, nil)
	if got, err := rest.GetWorkflowConfig(ctx, &b1pb.GetWorkflowConfigRequest{Name: names["lineage-off"]}); err != nil {
		t.Errorf("GetWorkflowConfig: %v", err)
	} else {
		checkConfig("GetWorkflowConfig(lineage-off, cleared)", got, nil)
	}
	invokeConfig(rest, "lineage-off", nil, b1pb.InvocationConfig_ENABLED)
}
