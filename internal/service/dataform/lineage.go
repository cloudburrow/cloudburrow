package dataform

// InvocationConfig.lineage_emission_mode and effective_lineage_emission_mode
// (v1beta1 only, cloud.google.com/go/dataform v1.10.0, #2762).
//
// lineage_emission_mode is an "Override for OpenLineage emission. When
// unset, the `lineage.enabled` value from `workflow_settings.yaml` is
// used", set on a workflow invocation or a workflow config;
// effective_lineage_emission_mode is output only: "whether OpenLineage
// events are emitted for actions in this workflow invocation. Reflects the
// resolved emission state (from `workflow_settings.yaml` and
// `lineage_emission_mode`)". The override is kept per workflow config and
// per invocation (an invocation of a workflow config, by a caller, its cron
// schedule or a trigger, takes the config's), and an invocation's effective
// mode is the override, else ENABLED when the compiled project's
// workflow_settings.yaml has lineage.enabled true (Dataform core's
// ProjectConfig.lineage_enabled), else DISABLED: Dataform's lineage guide
// (dataform-co/dataform docs/lineage.md, re-read 2026-12-13) lists "Unset |
// Unset | ... | Disabled (default)", and the reference's UNSPECIFIED is
// "Default. Yaml value from workflow_settings.yaml is used". A workflow
// config has no effective mode: it names no compilation until it is
// invoked. Verified by TestDataformV1beta1LineageEmissionMode2772 (#2772).
//
// When the effective mode is ENABLED, each action that runs a BigQuery job
// (a table, view or incremental table, an operations action and an
// assertion: Dataform's isLineageEligibleAction, "every action that runs a
// BigQuery job emits lineage events") sends OpenLineage RunEvents to the
// Data Lineage API's ProcessOpenLineageRunEvent (#2783): START when it
// starts, then COMPLETE, FAIL or ABORT, with the payload Dataform's
// LineagePayloadBuilder (dataform-co/dataform cli/api/lineage, read
// 2026-12-16) builds: namespace "dataform"; on COMPLETE the inputs are
// the action's dependency targets and the output its target, as
// {namespace: bigquery, name: project.dataset.table}, both left out for an
// operations action without hasOutput; the gcp_lineage, jobType and
// gcp_bq_pipelines_job job facets; and a parent run facet shared by the
// invocation's actions. The parent is projects/{target project}/locations/
// {the default location, lowercased}. Emission fails open: an error is
// logged and never fails the action, and PERMISSION_DENIED (the API not
// enabled, or no datalineage.events.create) stops the invocation's other
// emissions, as the CLI's emitter does. UNVERIFIED: the job name, which the
// CLI builds as {project}.{location}.cli.{workdir}.{schema}.{name}; a
// repository's invocations use {project}.{location}.{repository}.{schema}.
// {name} here, with the invocation as the parent job.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	b1pb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// lineageOverride is the override an InvocationConfig carries: 0 when it
// has none (or UNSPECIFIED, the default, which uses the settings file).
func lineageOverride(c *b1pb.InvocationConfig) (int32, error) {
	if c == nil || c.LineageEmissionMode == nil {
		return 0, nil
	}
	m := int32(c.GetLineageEmissionMode())
	if _, ok := b1pb.InvocationConfig_LineageEmissionMode_name[m]; !ok {
		return 0, apierror.InvalidArgument("invocation_config.lineage_emission_mode %d is not a LineageEmissionMode", m)
	}
	return m, nil
}

// setLineage records name's override (0 clears it).
func (s *Server) setLineage(name string, mode int32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mode == 0 {
		delete(s.lineage, name)
	} else {
		s.lineage[name] = mode
	}
	return s.save()
}

// inheritLineageLocked gives a new invocation of a workflow config the
// config's override; the caller holds mu.
func (s *Server) inheritLineageLocked(in *dfpb.WorkflowInvocation) {
	if wf := in.GetWorkflowConfig(); wf != "" {
		if m := s.lineage[wf]; m != 0 {
			s.lineage[in.GetName()] = m
		} else {
			delete(s.lineage, in.GetName())
		}
	}
}

// decorateInvocationConfig sets c's override for the resource name, and,
// for an invocation, its effective mode; the caller holds mu.
func (s *Server) decorateInvocationConfig(name string, c **b1pb.InvocationConfig, compilation string) {
	m := s.lineage[name]
	if m == 0 && compilation == "" {
		return
	}
	if *c == nil {
		*c = &b1pb.InvocationConfig{}
	}
	if m != 0 {
		(*c).LineageEmissionMode = b1pb.InvocationConfig_LineageEmissionMode(m).Enum()
	}
	if compilation == "" {
		return
	}
	eff := b1pb.InvocationConfig_DISABLED
	switch {
	case m != 0:
		eff = b1pb.InvocationConfig_LineageEmissionMode(m)
	case s.compilations[compilation] != nil && s.compilations[compilation].Lineage:
		eff = b1pb.InvocationConfig_ENABLED
	}
	(*c).EffectiveLineageEmissionMode = eff
}

// decorateInvocation sets a workflow invocation's lineage modes; the caller
// holds mu.
func (s *Server) decorateInvocation(w *b1pb.WorkflowInvocation) {
	s.decorateInvocationConfig(w.GetName(), &w.InvocationConfig, w.GetResolvedCompilationResult())
}

// LineageEmitter sends one OpenLineage RunEvent to the Data Lineage API's
// ProcessOpenLineageRunEvent under parent (projects/*/locations/*).
type LineageEmitter func(ctx context.Context, parent string, event *structpb.Struct) error

const (
	lineageProducer   = "https://github.com/dataform-co/dataform"
	lineageRunSchema  = "https://openlineage.io/spec/2-0-2/OpenLineage.json#/$defs/RunEvent"
	lineageParentSch  = "https://openlineage.io/spec/facets/1-2-0/ParentRunFacet.json#/$defs/ParentRunFacet"
	lineageNominalSch = "https://openlineage.io/spec/facets/1-0-1/NominalTimeRunFacet.json"
	lineageGcpJobSch  = "https://openlineage.io/spec/facets/1-0-0/GcpLineageJobFacet.json#/$defs/GcpLineageJobFacet"
	lineageJobTypeSch = "https://openlineage.io/spec/facets/2-0-4/JobTypeJobFacet.json#/$defs/JobTypeJobFacet"
)

// lineageActionType is an action's gcp_bq_pipelines_job.actionType, or ""
// for an action that runs no BigQuery job and so emits nothing.
func lineageActionType(a *dfpb.CompilationResultAction) string {
	switch {
	case a.GetRelation() != nil:
		return "TABLE"
	case a.GetOperations() != nil:
		return "OPERATIONS"
	case a.GetAssertion() != nil:
		return "ASSERTION"
	}
	return ""
}

// lineageRun emits one invocation's events.
type lineageRun struct {
	s          *Server
	emit       LineageEmitter
	invocation string
	repository string
	location   string
	core       string
	parentRun  string
	stopped    bool
	runIDs     map[string]string
}

// lineageFor is the invocation's emitter, or nil when its effective mode
// is not ENABLED or no Data Lineage API is served.
func (s *Server) lineageFor(name string, comp *compilation) *lineageRun {
	if s.opts.Lineage == nil {
		return nil
	}
	s.mu.Lock()
	m := s.lineage[name]
	s.mu.Unlock()
	if m == int32(b1pb.InvocationConfig_DISABLED) || (m == 0 && !comp.Lineage) {
		return nil
	}
	repo := name
	if i := strings.Index(repo, "/workflowInvocations/"); i >= 0 {
		repo = repo[:i]
	}
	location := comp.C.GetCodeCompilationConfig().GetDefaultLocation()
	if location == "" {
		location = comp.Location
	}
	return &lineageRun{s: s, emit: s.opts.Lineage, invocation: name, repository: repo[strings.LastIndex(repo, "/")+1:],
		location:  strings.ToLower(location),
		core:      comp.C.GetDataformCoreVersion(),
		parentRun: lineageUUID(name), runIDs: map[string]string{}}
}

// lineageUUID is a UUID-formatted digest of parts.
func lineageUUID(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	x := hex.EncodeToString(h[:16])
	return x[0:8] + "-" + x[8:12] + "-4" + x[13:16] + "-a" + x[17:20] + "-" + x[20:32]
}

func lineageFQN(t *dfpb.Target) string {
	return t.GetDatabase() + "." + t.GetSchema() + "." + t.GetName()
}

// event sends an action's event: eventType START, COMPLETE, FAIL or ABORT.
func (l *lineageRun) event(ctx context.Context, a *dfpb.CompilationResultAction, eventType string, start, end time.Time) {
	if l == nil || l.stopped || l.location == "" || eventType == "" {
		return
	}
	actionType := lineageActionType(a)
	if actionType == "" {
		return
	}
	t := a.GetTarget()
	project, fqn := t.GetDatabase(), lineageFQN(t)
	runID, ok := l.runIDs[fqn]
	if !ok {
		runID = lineageUUID(l.invocation, fqn)
		l.runIDs[fqn] = runID
	}
	inputs, outputs := []any{}, []any{}
	if eventType == "COMPLETE" && (actionType != "OPERATIONS" || a.GetOperations().GetHasOutput()) {
		for _, d := range deps(a) {
			inputs = append(inputs, map[string]any{"namespace": "bigquery", "name": lineageFQN(d)})
		}
		outputs = append(outputs, map[string]any{"namespace": "bigquery", "name": fqn})
	}
	prefix := project + "." + l.location + "." + l.repository
	nominal := map[string]any{"_schemaURL": lineageNominalSch, "nominalStartTime": start.UTC().Format(time.RFC3339Nano)}
	when := start
	if !end.IsZero() {
		nominal["nominalEndTime"] = end.UTC().Format(time.RFC3339Nano)
		when = end
	}
	ev, err := structpb.NewStruct(map[string]any{
		"eventType": eventType,
		"eventTime": when.UTC().Format(time.RFC3339Nano),
		"run": map[string]any{"runId": runID, "facets": map[string]any{
			"nominalTime": nominal,
			"parent": map[string]any{"_producer": lineageProducer, "_schemaURL": lineageParentSch,
				"job": map[string]any{"namespace": "dataform", "name": prefix + ".run"},
				"run": map[string]any{"runId": l.parentRun}},
		}},
		"job": map[string]any{"namespace": "dataform", "name": prefix + "." + t.GetSchema() + "." + t.GetName(), "facets": map[string]any{
			"gcp_lineage": map[string]any{"_producer": lineageProducer, "_schemaURL": lineageGcpJobSch,
				"displayName": "BigQuery Pipelines action " + fqn,
				"origin":      map[string]any{"name": l.invocation, "sourceType": "BIGQUERY_PIPELINES"}},
			"jobType": map[string]any{"_producer": lineageProducer, "_schemaURL": lineageJobTypeSch,
				"integration": "BIGQUERY_PIPELINES", "jobType": "ACTION", "processingType": "BATCH"},
			"gcp_bq_pipelines_job": map[string]any{"dataformCoreVersion": l.core, "actionType": actionType, "actionName": fqn},
		}},
		"inputs":    inputs,
		"outputs":   outputs,
		"producer":  lineageProducer,
		"schemaURL": lineageRunSchema,
	})
	if err != nil {
		slog.Warn("dataform lineage: build the event", "invocation", l.invocation, "action", fqn, "err", err)
		return
	}
	parent := "projects/" + project + "/locations/" + l.location
	if err := l.emit(context.WithoutCancel(ctx), parent, ev); err != nil {
		// Fail open; the API disabled or no permission skips the rest of
		// the invocation's emissions.
		switch status.Code(err) {
		case codes.PermissionDenied, codes.FailedPrecondition, codes.Unauthenticated:
			l.stopped = true
		}
		slog.Warn("dataform lineage: ProcessOpenLineageRunEvent", "invocation", l.invocation, "action", fqn, "parent", parent, "err", err)
	}
}
