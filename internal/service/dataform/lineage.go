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
// Google's runner sends each BigQuery-job action's OpenLineage RunEvents
// (START, then COMPLETE, FAIL or ABORT) to the Data Lineage API. CloudBurrow
// serves no Data Lineage API (#2783), so no event is sent anywhere: the mode
// is recorded and resolved as Google reports it.

import (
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
