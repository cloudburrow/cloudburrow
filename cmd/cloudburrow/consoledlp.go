package main

// Sensitive Data Protection's Configuration > Templates pages (#2571): the
// project's inspection and de-identification templates, as Google's
// console has them in two tabs (read 2026-12-16:
// https://docs.cloud.google.com/sensitive-data-protection/docs/creating-templates-inspect
// and .../creating-templates-deid). Create template (ID, display name,
// description, location; the inspection template's infoTypes, likelihood
// threshold and findings limit, or the de-identification template's
// transformation for those infoTypes; either kind's whole configuration as
// JSON); a template's page with its Overview and Configuration; Edit, Delete
// and Test, which runs inspectContent or deidentifyContent on sample text
// with the template, as Google's Test tab does. Paths are [template name].

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	pb "cloud.google.com/go/dlp/apiv2/dlppb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dlp"
)

const (
	dlpInspect    = "inspect"
	dlpDeidentify = "deidentify"
	actDLPTest    = "test"
)

// dlpTemplatesProvider is one of the two tabs: kind is dlpInspect or
// dlpDeidentify.
type dlpTemplatesProvider struct {
	srv  *dlp.Server
	kind string
}

func (p dlpTemplatesProvider) ID() string { return "dlp-" + p.kind + "-templates" }
func (p dlpTemplatesProvider) Title() string {
	if p.kind == dlpInspect {
		return "Inspection templates"
	}
	return "De-identification templates"
}

func (p dlpTemplatesProvider) api() (*dlp.Server, error) {
	if p.srv == nil {
		return nil, errors.New("Sensitive Data Protection has not started")
	}
	return p.srv, nil
}

// dlpTemplate is what the pages show of either kind.
type dlpTemplate struct {
	name, display, description string
	created, updated           string
	config                     proto.Message
}

func (p dlpTemplatesProvider) templates(project string) ([]dlpTemplate, error) {
	s, err := p.api()
	if err != nil {
		return nil, err
	}
	var out []dlpTemplate
	if p.kind == dlpInspect {
		all, err := s.InspectTemplates(project)
		if err != nil {
			return nil, err
		}
		for _, t := range all {
			out = append(out, dlpTemplate{t.GetName(), t.GetDisplayName(), t.GetDescription(), kmsTime(t.GetCreateTime()), kmsTime(t.GetUpdateTime()), t.GetInspectConfig()})
		}
	} else {
		all, err := s.DeidentifyTemplates(project)
		if err != nil {
			return nil, err
		}
		for _, t := range all {
			out = append(out, dlpTemplate{t.GetName(), t.GetDisplayName(), t.GetDescription(), kmsTime(t.GetCreateTime()), kmsTime(t.GetUpdateTime()), t.GetDeidentifyConfig()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func (p dlpTemplatesProvider) template(ctx context.Context, project, name string) (dlpTemplate, error) {
	s, err := p.api()
	if err != nil {
		return dlpTemplate{}, err
	}
	if err := kmsOwned(project, name); err != nil {
		return dlpTemplate{}, err
	}
	if p.kind == dlpInspect {
		t, err := s.GetInspectTemplate(ctx, &pb.GetInspectTemplateRequest{Name: name})
		if err != nil {
			return dlpTemplate{}, err
		}
		return dlpTemplate{t.GetName(), t.GetDisplayName(), t.GetDescription(), kmsTime(t.GetCreateTime()), kmsTime(t.GetUpdateTime()), t.GetInspectConfig()}, nil
	}
	t, err := s.GetDeidentifyTemplate(ctx, &pb.GetDeidentifyTemplateRequest{Name: name})
	if err != nil {
		return dlpTemplate{}, err
	}
	return dlpTemplate{t.GetName(), t.GetDisplayName(), t.GetDescription(), kmsTime(t.GetCreateTime()), kmsTime(t.GetUpdateTime()), t.GetDeidentifyConfig()}, nil
}

// dlpLocation is a template's location: global when its name has none.
func dlpLocation(name string) string {
	if l := kmsLocation(name); l != "—" {
		return l
	}
	return "global"
}

func (p dlpTemplatesProvider) List(_ context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Display name", "Location", "Created", "Last updated"}, NameColumn: "Template ID", Noun: "templates"}
	if project == "" {
		listing.Prompt = "Sensitive Data Protection lists templates per project. Choose one in the toolbar."
		return listing, nil
	}
	all, err := p.templates(project)
	if err != nil {
		return console.Listing{}, err
	}
	for _, t := range all {
		listing.Items = append(listing.Items, console.Resource{Name: t.name, Fields: map[string]string{
			"Display name": kmsOrDash(t.display), "Location": dlpLocation(t.name), "Created": t.created, "Last updated": t.updated}})
	}
	listing.Total = len(listing.Items)
	listing.RowsOpenable = true
	return listing, nil
}

// dlpLikelihoods are Google's Likelihood values, least likely first.
var dlpLikelihoods = []string{"VERY_UNLIKELY", "UNLIKELY", "POSSIBLE", "LIKELY", "VERY_LIKELY"}

var dlpLikelihoodLabels = map[string]string{"VERY_UNLIKELY": "Very unlikely", "UNLIKELY": "Unlikely", "POSSIBLE": "Possible",
	"LIKELY": "Likely", "VERY_LIKELY": "Very likely"}

// dlpTransforms are the de-identification form's simple choices; any other
// transformation is written as JSON.
var dlpTransforms = []string{"replaceWithInfoType", "redact", "mask", "replace"}

var dlpTransformLabels = map[string]string{"replaceWithInfoType": "Replace with infoType name", "redact": "Redact",
	"mask": "Mask with character", "replace": "Replace with a value"}

const dlpIDPattern = `^[a-zA-Z0-9_-]{0,100}$`

func (p dlpTemplatesProvider) CreateForm() (string, []console.Field) {
	fields := []console.Field{
		{Name: "templateId", Label: "Template ID", Type: "text", Section: "Define template", Pattern: dlpIDPattern,
			Help: "Letters, numbers, hyphens and underscores; at most 100 characters. Empty, one is generated."},
		{Name: "displayName", Label: "Display name", Type: "text", Section: "Define template"},
		{Name: "description", Label: "Description", Type: "text", Section: "Define template"},
		{Name: "location", Label: "Resource location", Type: "text", Default: "global", Section: "Define template", Pattern: `^[a-z0-9\-]+$`,
			Help: "global, or a region such as us-central1."},
	}
	section := "Configure detection"
	if p.kind == dlpDeidentify {
		section = "Configure de-identification"
	}
	fields = append(fields, p.configFields(section, nil)...)
	if p.kind == dlpInspect {
		return "Create inspection template", fields
	}
	return "Create de-identification template", fields
}

// configFields are the configuration part of Create and Edit: the simple
// choices, and the whole configuration as JSON, which wins when given.
func (p dlpTemplatesProvider) configFields(section string, current proto.Message) []console.Field {
	// The built-in infoTypes, as ListInfoTypes answers them.
	var detectors []string
	if p.srv != nil {
		if r, err := p.srv.ListInfoTypes(context.Background(), &pb.ListInfoTypesRequest{Parent: "locations/global"}); err == nil {
			for _, d := range r.GetInfoTypes() {
				detectors = append(detectors, d.GetName())
			}
		}
	}
	sort.Strings(detectors)
	jsonDefault := ""
	if current != nil {
		jsonDefault = dlpJSON(current)
	}
	mode := "simple"
	if current != nil {
		mode = "json"
	}
	fields := []console.Field{{Name: "mode", Label: "Configuration", Type: "radio", Default: mode, Section: section, Options: []string{"simple", "json"},
		OptionLabels: map[string]string{"simple": "Choose infoTypes", "json": "JSON"}}}
	fields = append(fields, console.Field{Name: "infoTypes", Label: "InfoTypes", Type: "multiselect", Options: detectors, Section: section, ShowWhen: "mode=simple",
		Help: "The built-in infoTypes CloudBurrow detects. None chosen: every one of them."})
	if p.kind == dlpInspect {
		fields = append(fields,
			console.Field{Name: "minLikelihood", Label: "Likelihood threshold", Type: "select", Default: "POSSIBLE", Options: dlpLikelihoods,
				OptionLabels: dlpLikelihoodLabels, Section: section, ShowWhen: "mode=simple"},
			console.Field{Name: "maxFindings", Label: "Maximum findings per request", Type: "text", Default: "0", Pattern: `^[0-9]{1,4}$`, Section: section,
				ShowWhen: "mode=simple", Help: "0 is the server's maximum, 3000."},
			console.Field{Name: "config", Label: "Inspect config (JSON)", Type: "textarea", Default: jsonDefault, Section: section, ShowWhen: "mode=json",
				Help: "An InspectConfig, as the API takes it."})
		return fields
	}
	return append(fields,
		console.Field{Name: "transform", Label: "Transformation", Type: "select", Default: "replaceWithInfoType", Options: dlpTransforms,
			OptionLabels: dlpTransformLabels, Section: section, ShowWhen: "mode=simple"},
		console.Field{Name: "maskingCharacter", Label: "Masking character", Type: "text", Default: "*", Pattern: `^.?$`, Section: section, ShowWhen: "transform=mask"},
		console.Field{Name: "newValue", Label: "Replacement value", Type: "text", Section: section, ShowWhen: "transform=replace"},
		console.Field{Name: "config", Label: "De-identify config (JSON)", Type: "textarea", Default: jsonDefault, Section: section, ShowWhen: "mode=json",
			Help: "A DeidentifyConfig, as the API takes it: info_type_transformations or record_transformations."})
}

// dlpInfoTypes are a multiselect's values.
func dlpInfoTypes(v string) []*pb.InfoType {
	var out []*pb.InfoType
	for _, n := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == ',' }) {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, &pb.InfoType{Name: n})
		}
	}
	return out
}

func (p dlpTemplatesProvider) inspectConfig(values map[string]string) (*pb.InspectConfig, error) {
	if values["mode"] == "json" {
		c := &pb.InspectConfig{}
		if err := protojson.Unmarshal([]byte(values["config"]), c); err != nil {
			return nil, fmt.Errorf("the inspect config is not an InspectConfig: %v", err)
		}
		return c, nil
	}
	c := &pb.InspectConfig{InfoTypes: dlpInfoTypes(values["infoTypes"])}
	if l, ok := pb.Likelihood_value[values["minLikelihood"]]; ok {
		c.MinLikelihood = pb.Likelihood(l)
	}
	if v := strings.TrimSpace(values["maxFindings"]); v != "" && v != "0" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("maximum findings: %v", err)
		}
		c.Limits = &pb.InspectConfig_FindingLimits{MaxFindingsPerRequest: int32(n)}
	}
	return c, nil
}

func (p dlpTemplatesProvider) deidentifyConfig(values map[string]string) (*pb.DeidentifyConfig, error) {
	if values["mode"] == "json" {
		c := &pb.DeidentifyConfig{}
		if err := protojson.Unmarshal([]byte(values["config"]), c); err != nil {
			return nil, fmt.Errorf("the de-identify config is not a DeidentifyConfig: %v", err)
		}
		return c, nil
	}
	var prim *pb.PrimitiveTransformation
	switch values["transform"] {
	case "redact":
		prim = &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_RedactConfig{RedactConfig: &pb.RedactConfig{}}}
	case "mask":
		prim = &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_CharacterMaskConfig{CharacterMaskConfig: &pb.CharacterMaskConfig{
			MaskingCharacter: values["maskingCharacter"]}}}
	case "replace":
		prim = &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_ReplaceConfig{ReplaceConfig: &pb.ReplaceValueConfig{
			NewValue: &pb.Value{Type: &pb.Value_StringValue{StringValue: values["newValue"]}}}}}
	default:
		prim = &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_ReplaceWithInfoTypeConfig{ReplaceWithInfoTypeConfig: &pb.ReplaceWithInfoTypeConfig{}}}
	}
	return &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
		Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{{InfoTypes: dlpInfoTypes(values["infoTypes"]), PrimitiveTransformation: prim}}}}}, nil
}

func (p dlpTemplatesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	s, err := p.api()
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a template")
	}
	loc := strings.TrimSpace(values["location"])
	if loc == "" {
		loc = "global"
	}
	parent := "projects/" + project + "/locations/" + loc
	id := strings.TrimSpace(values["templateId"])
	if p.kind == dlpInspect {
		c, err := p.inspectConfig(values)
		if err != nil {
			return "", err
		}
		t, err := s.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: parent, TemplateId: id, InspectTemplate: &pb.InspectTemplate{
			DisplayName: values["displayName"], Description: values["description"], InspectConfig: c}})
		if err != nil {
			return "", err
		}
		return t.GetName(), nil
	}
	c, err := p.deidentifyConfig(values)
	if err != nil {
		return "", err
	}
	t, err := s.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: parent, TemplateId: id, DeidentifyTemplate: &pb.DeidentifyTemplate{
		DisplayName: values["displayName"], Description: values["description"], DeidentifyConfig: c}})
	if err != nil {
		return "", err
	}
	return t.GetName(), nil
}

func (p dlpTemplatesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	t, err := p.template(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the template: " + consoleErr(err)}, nil
	}
	cfg := dlpJSON(t.config)
	return console.Detail{
		Summary: []console.Property{{Label: "Location", Value: dlpLocation(t.name)}, {Label: "Display name", Value: kmsOrDash(t.display)}},
		Sections: []console.Section{
			{ID: "overview", Label: "Overview", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Template", Properties: []console.Property{
				{Label: "Name", Value: t.name}, {Label: "Display name", Value: kmsOrDash(t.display)}, {Label: "Description", Value: kmsOrDash(t.description)},
				{Label: "Location", Value: dlpLocation(t.name)}, {Label: "Created", Value: t.created}, {Label: "Last updated", Value: t.updated}}}}},
			{ID: "configuration", Label: "Configuration", Kind: console.KindText, Text: cfg},
		},
	}, nil
}

func (p dlpTemplatesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 {
		return nil
	}
	t, err := p.template(ctx, project, path[0])
	if err != nil {
		return nil
	}
	edit := []console.Field{
		{Name: "displayName", Label: "Display name", Type: "text", Default: t.display},
		{Name: "description", Label: "Description", Type: "text", Default: t.description},
	}
	edit = append(edit, p.configFields("", t.config)...)
	test := []console.Field{{Name: "sample", Label: "Sample text", Type: "textarea", Required: true,
		Default: "My email is jo@example.com and my card is 4111-1111-1111-1111.", Help: "At most 512 KB."}}
	if p.kind == dlpDeidentify {
		test = append(test, console.Field{Name: "inspectTemplate", Label: "Inspection template (optional)", Type: "text",
			Help: "projects/PROJECT/inspectTemplates/ID: what to find; empty, every infoType the template names, or every built-in one."})
	}
	return []console.Action{
		{ID: actDLPTest, Label: "Test", Title: "Test template", Submit: "Test", Fields: test},
		{ID: "edit", Label: "Edit", Title: "Edit template", Submit: "Save", Page: true, Fields: edit},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Confirm: "Jobs and templates that name this template can no longer use it."},
	}
}

func (p dlpTemplatesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	_, err := p.ActAtResult(ctx, project, path, action, values)
	return err
}

// ActAtResult implements console.ResultActor: Test shows the findings or
// the de-identified text; Edit and Delete nothing.
func (p dlpTemplatesProvider) ActAtResult(ctx context.Context, project string, path []string, action string, values map[string]string) (*console.Listing, error) {
	if len(path) != 1 {
		return nil, fmt.Errorf("no template")
	}
	if _, err := p.template(ctx, project, path[0]); err != nil {
		return nil, err
	}
	s, _ := p.api()
	name := path[0]
	parent := "projects/" + project
	switch action {
	case "delete":
		if p.kind == dlpInspect {
			_, err := s.DeleteInspectTemplate(ctx, &pb.DeleteInspectTemplateRequest{Name: name})
			return nil, err
		}
		_, err := s.DeleteDeidentifyTemplate(ctx, &pb.DeleteDeidentifyTemplateRequest{Name: name})
		return nil, err
	case "edit":
		mask := &fieldmaskpb.FieldMask{Paths: []string{"display_name", "description"}}
		if p.kind == dlpInspect {
			c, err := p.inspectConfig(values)
			if err != nil {
				return nil, err
			}
			mask.Paths = append(mask.Paths, "inspect_config")
			_, err = s.UpdateInspectTemplate(ctx, &pb.UpdateInspectTemplateRequest{Name: name, UpdateMask: mask, InspectTemplate: &pb.InspectTemplate{
				DisplayName: values["displayName"], Description: values["description"], InspectConfig: c}})
			return nil, err
		}
		c, err := p.deidentifyConfig(values)
		if err != nil {
			return nil, err
		}
		mask.Paths = append(mask.Paths, "deidentify_config")
		_, err = s.UpdateDeidentifyTemplate(ctx, &pb.UpdateDeidentifyTemplateRequest{Name: name, UpdateMask: mask, DeidentifyTemplate: &pb.DeidentifyTemplate{
			DisplayName: values["displayName"], Description: values["description"], DeidentifyConfig: c}})
		return nil, err
	case actDLPTest:
		item := &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: values["sample"]}}
		if p.kind == dlpInspect {
			r, err := s.InspectContent(ctx, &pb.InspectContentRequest{Parent: parent, InspectTemplateName: name, Item: item,
				InspectConfig: &pb.InspectConfig{IncludeQuote: true}})
			if err != nil {
				return nil, err
			}
			out := &console.Listing{NameColumn: "InfoType", Noun: "findings", Columns: []string{"Likelihood", "Quote", "Characters"}}
			for _, f := range r.GetResult().GetFindings() {
				cr := f.GetLocation().GetCodepointRange()
				out.Items = append(out.Items, console.Resource{Name: f.GetInfoType().GetName(), Fields: map[string]string{
					"Likelihood": dlpLikelihoodLabels[f.GetLikelihood().String()], "Quote": f.GetQuote(),
					"Characters": fmt.Sprintf("%d–%d", cr.GetStart(), cr.GetEnd())}})
			}
			out.Total = len(out.Items)
			out.Note = fmt.Sprintf("%d findings in the sample.", out.Total)
			return out, nil
		}
		r, err := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: parent, DeidentifyTemplateName: name,
			InspectTemplateName: strings.TrimSpace(values["inspectTemplate"]), Item: item})
		if err != nil {
			return nil, err
		}
		return &console.Listing{NameColumn: "Result", Noun: "results", Columns: []string{"De-identified text", "Transformed"}, Total: 1,
			Items: []console.Resource{{Name: "Output", Fields: map[string]string{"De-identified text": r.GetItem().GetValue(),
				"Transformed": strconv.FormatInt(r.GetOverview().GetTransformedBytes(), 10) + " bytes"}}},
			Note: "De-identified: " + r.GetItem().GetValue()}, nil
	}
	return nil, fmt.Errorf("unknown action %q", action)
}

var (
	_ console.Creator     = dlpTemplatesProvider{}
	_ console.Driller     = dlpTemplatesProvider{}
	_ console.ResultActor = dlpTemplatesProvider{}
)

// dlpJSON is m as indented JSON with one space after each colon:
// protojson's own Multiline output varies its spacing from build to build
// on purpose, which a page (and its test) must not show.
func dlpJSON(m proto.Message) string {
	b, err := protojson.Marshal(m)
	if err != nil {
		return ""
	}
	var out bytes.Buffer
	if json.Indent(&out, b, "", "  ") != nil {
		return string(b)
	}
	return out.String()
}
