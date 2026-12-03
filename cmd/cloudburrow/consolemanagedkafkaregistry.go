package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	srpb "cloud.google.com/go/managedkafka/schemaregistry/apiv1/schemaregistrypb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// The console's Schema registries page (#2358 round 6), as Google's
// how-tos walk it (create-schema-registry, create-subject-version-one,
// schema-lifecycle, read 2026-12-02): a project's registries in every
// region; Create with the registry ID and region; a registry's page with
// its subjects (each subject's context, latest version and schema type)
// and its configuration (compatibility, mode), and Create subject (subject
// name, context, schema type Avro or Protocol Buffer, the definition and
// its references), Edit (compatibility and mode) and Delete. A subject's
// page lists its versions with each one's schema, and offers Add version,
// Delete version, Edit (the subject's compatibility and mode) and Delete. Console names
// are REGION/REGISTRY; a subject is REGION/REGISTRY/subjects/SUBJECT, the
// subject qualified (:.CONTEXT:SUBJECT) outside the default context. The
// pages' layout beyond those fields is UNVERIFIED: Google's how-tos name
// the steps, not the columns (re-read 2026-12-02).

type managedKafkaRegistryProvider struct{ svc *managedKafkaService }

func (managedKafkaRegistryProvider) ID() string    { return "managedkafka-schemaregistry" }
func (managedKafkaRegistryProvider) Title() string { return "Schema registries" }

func (p managedKafkaRegistryProvider) registry() (*managedkafka.SchemaRegistryServer, error) {
	s, err := managedKafkaAPI(p.svc)
	if err != nil {
		return nil, err
	}
	return s.Registry(), nil
}

func managedKafkaRegistryName(project, name string) (string, error) {
	loc, id, ok := strings.Cut(name, "/")
	if !ok || loc == "" || id == "" || strings.Contains(id, "/") {
		return "", fmt.Errorf("no such schema registry: %s", name)
	}
	return "projects/" + project + "/locations/" + loc + "/schemaRegistries/" + id, nil
}

// registrySubjectPath is a qualified subject's name under reg: the
// context's own path for a subject outside the default context.
func registrySubjectPath(reg, subject string) string {
	if strings.HasPrefix(subject, ":.") {
		if ctx, sub, ok := strings.Cut(strings.TrimPrefix(subject, ":."), ":"); ok {
			return reg + "/contexts/" + ctx + "/subjects/" + sub
		}
	}
	return reg + "/subjects/" + subject
}

func (p managedKafkaRegistryProvider) List(ctx context.Context, project string) (console.Listing, error) {
	r, err := p.registry()
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Region", "Contexts"}, NameColumn: "Schema registry ID", Noun: "schema registries"}
	if project == "" {
		l.Prompt = "Schema registries are listed per project. Choose one in the toolbar."
		return l, nil
	}
	for _, n := range r.Names() {
		if !strings.HasPrefix(n, "projects/"+project+"/") {
			continue
		}
		reg, err := r.GetSchemaRegistry(ctx, &srpb.GetSchemaRegistryRequest{Name: n})
		if err != nil {
			continue
		}
		parts := strings.Split(n, "/")
		l.Items = append(l.Items, console.Resource{Name: parts[3] + "/" + parts[5], Fields: map[string]string{
			"Region": parts[3], "Contexts": strconv.Itoa(len(reg.GetContexts()))}})
	}
	l.Total = len(l.Items)
	l.RowsOpenable = true
	return l, nil
}

// CreateForm is the registry's Create page: its ID and region.
func (managedKafkaRegistryProvider) CreateForm() (string, []console.Field) {
	return "Create schema registry", []console.Field{
		{Name: "schemaRegistryId", Label: "Schema registry ID", Type: "text", Required: true, Pattern: `^[A-Za-z][A-Za-z0-9_]{0,62}$`,
			Help: "Starts with a letter; letters, numbers and underscores; at most 63 characters. It cannot be changed later."},
		{Name: "region", Label: "Region", Type: "text", Required: true, Default: "us-central1", Section: "Location"},
	}
}

func (managedKafkaRegistryProvider) CreateTitle() string  { return "Create schema registry" }
func (managedKafkaRegistryProvider) CreateSubmit() string { return "Create" }
func (managedKafkaRegistryProvider) CreateLayout() string { return console.CreateLayoutPage }
func (managedKafkaRegistryProvider) CreateOnPage() bool   { return true }

func (p managedKafkaRegistryProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	r, err := p.registry()
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", errors.New("choose a project before creating a schema registry")
	}
	region, id := strings.TrimSpace(values["region"]), strings.TrimSpace(values["schemaRegistryId"])
	if _, err := r.CreateSchemaRegistry(ctx, &srpb.CreateSchemaRegistryRequest{Parent: "projects/" + project + "/locations/" + region,
		SchemaRegistryId: id}); err != nil {
		return "", err
	}
	return region + "/" + id, nil
}

// Detail is a registry's page, [REG], or a subject's, [REG, "subjects", S].
func (p managedKafkaRegistryProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	r, err := p.registry()
	if err != nil {
		return console.Detail{}, err
	}
	if len(path) != 1 && !(len(path) == 3 && path[1] == "subjects") {
		return console.DeeperThan(1, path), nil
	}
	name, err := managedKafkaRegistryName(project, path[0])
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	reg, err := r.GetSchemaRegistry(ctx, &srpb.GetSchemaRegistryRequest{Name: name})
	if err != nil {
		return console.Detail{Unavailable: "cannot read the schema registry: " + consoleErr(err)}, nil
	}
	subjects, err := r.Subjects(name)
	if err != nil {
		return console.Detail{Unavailable: consoleErr(err)}, nil
	}
	if len(path) == 3 {
		return p.subjectDetail(ctx, r, name, path, subjects[path[2]])
	}
	cfg, _ := r.GetSchemaConfig(ctx, &srpb.GetSchemaConfigRequest{Name: name + "/config"})
	mode, _ := r.GetSchemaMode(ctx, &srpb.GetSchemaModeRequest{Name: name + "/mode"})
	var contexts []string
	for _, c := range reg.GetContexts() {
		contexts = append(contexts, lastSegment(c))
	}
	list := console.Listing{Columns: []string{"Context", "Latest version", "Schema type"}, NameColumn: "Subject", Noun: "subjects"}
	names := make([]string, 0, len(subjects))
	for n := range subjects {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		vs := subjects[n]
		latest := vs[len(vs)-1]
		ctxName, sub := ".", n
		if strings.HasPrefix(n, ":.") {
			c, s, _ := strings.Cut(strings.TrimPrefix(n, ":."), ":")
			ctxName, sub = c, s
		}
		list.Items = append(list.Items, console.Resource{Name: sub, Opens: []string{path[0], "subjects", n}, Fields: map[string]string{
			"Context": ctxName, "Latest version": strconv.Itoa(int(latest.GetVersionId())), "Schema type": registryType(latest.GetSchemaType())}})
	}
	list.Total = len(list.Items)
	return console.Detail{Summary: []console.Property{{Label: "Region", Value: strings.Split(name, "/")[3]}},
		Sections: []console.Section{
			{ID: "subjects", Label: "Subjects", Listing: list},
			{ID: "configurations", Label: "Configurations", Kind: console.KindProperties, Groups: []console.PropertyGroup{
				{Heading: "Schema registry", Properties: []console.Property{{Label: "Schema registry ID", Value: lastSegment(name)},
					{Label: "Region", Value: strings.Split(name, "/")[3]}, {Label: "Contexts", Value: strings.Join(contexts, ", ")},
					{Label: "Compatibility", Value: cfg.GetCompatibility().String()}, {Label: "Mode", Value: mode.GetMode().String()},
					{Label: "URL", Value: "https://managedkafka.googleapis.com/v1/" + name}}}}}}}, nil
}

func registryType(t srpb.Schema_SchemaType) string {
	if t == srpb.Schema_PROTOBUF {
		return "Protocol Buffer"
	}
	return "Avro"
}

func (p managedKafkaRegistryProvider) subjectDetail(ctx context.Context, r *managedkafka.SchemaRegistryServer, reg string, path []string, vs []*srpb.SchemaVersion) (console.Detail, error) {
	if len(vs) == 0 {
		return console.Detail{Unavailable: "no such subject: " + path[2]}, nil
	}
	cfgName, modeName := registryConfigNames(reg, path[2])
	compat := "Inherited from the schema registry"
	if cfg, err := r.GetSchemaConfig(ctx, &srpb.GetSchemaConfigRequest{Name: cfgName}); err == nil {
		compat = cfg.GetCompatibility().String()
	}
	mode := "Inherited from the schema registry"
	if m, err := r.GetSchemaMode(ctx, &srpb.GetSchemaModeRequest{Name: modeName}); err == nil && m.GetMode() != srpb.SchemaMode_NONE {
		mode = m.GetMode().String()
	}
	list := console.Listing{Columns: []string{"Schema ID", "Schema type", "References", "Schema definition"}, NameColumn: "Version", Noun: "versions"}
	for i := len(vs) - 1; i >= 0; i-- {
		v := vs[i]
		var refs []string
		for _, ref := range v.GetReferences() {
			refs = append(refs, fmt.Sprintf("%s (%s v%d)", ref.GetName(), ref.GetSubject(), ref.GetVersion()))
		}
		list.Items = append(list.Items, console.Resource{Name: strconv.Itoa(int(v.GetVersionId())), Fields: map[string]string{
			"Schema ID": strconv.Itoa(int(v.GetSchemaId())), "Schema type": registryType(v.GetSchemaType()),
			"References": kmsOrDash(strings.Join(refs, ", ")), "Schema definition": v.GetSchemaPayload()}})
	}
	list.Total = len(list.Items)
	return console.Detail{Summary: []console.Property{{Label: "Latest version", Value: strconv.Itoa(int(vs[len(vs)-1].GetVersionId()))}},
		Sections: []console.Section{
			{ID: "versions", Label: "Versions", Listing: list},
			{ID: "configurations", Label: "Configurations", Kind: console.KindProperties, Groups: []console.PropertyGroup{
				{Heading: "Subject", Properties: []console.Property{{Label: "Subject", Value: path[2]},
					{Label: "Compatibility", Value: compat}, {Label: "Mode", Value: mode}}}}}}}, nil
}

// registryConfigNames are a subject's config and mode names.
func registryConfigNames(reg, subject string) (string, string) {
	return reg + "/config/" + subject, reg + "/mode/" + subject
}

var registryCompatibilities = []string{"BACKWARD", "BACKWARD_TRANSITIVE", "FORWARD", "FORWARD_TRANSITIVE", "FULL", "FULL_TRANSITIVE", "NONE"}

func registrySchemaFields() []console.Field {
	return []console.Field{
		{Name: "schemaType", Label: "Schema type", Type: "select", Required: true, Default: "AVRO", Options: []string{"AVRO", "PROTOBUF"},
			OptionLabels: map[string]string{"AVRO": "Avro", "PROTOBUF": "Protocol Buffer"}},
		{Name: "schema", Label: "Schema definition", Type: "textarea", Required: true},
		{Name: "references", Label: "Schema references", Type: "text",
			Help: "Comma-separated NAME=SUBJECT:VERSION, such as money.proto=money:1, for the schemas this one imports."},
	}
}

func registryRefs(v string) ([]*srpb.Schema_SchemaReference, error) {
	var out []*srpb.Schema_SchemaReference
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		name, rest, ok := strings.Cut(part, "=")
		i := strings.LastIndex(rest, ":")
		if !ok || i < 1 {
			return nil, fmt.Errorf("reference %q is not NAME=SUBJECT:VERSION", part)
		}
		ver, err := strconv.Atoi(rest[i+1:])
		if err != nil {
			return nil, fmt.Errorf("reference %q: version %q is not a number", part, rest[i+1:])
		}
		out = append(out, &srpb.Schema_SchemaReference{Name: name, Subject: rest[:i], Version: int32(ver)})
	}
	return out, nil
}

func (p managedKafkaRegistryProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	r, err := p.registry()
	if err != nil {
		return nil
	}
	name, err := managedKafkaRegistryName(project, path[0])
	if err != nil {
		return nil
	}
	if len(path) == 3 && path[1] == "subjects" {
		var versions []string
		if subjects, err := r.Subjects(name); err == nil {
			for _, v := range subjects[path[2]] {
				versions = append(versions, strconv.Itoa(int(v.GetVersionId())))
			}
		}
		return []console.Action{
			{ID: "version", Label: "Add version", Title: "Add a version", Submit: "Create", Fields: registrySchemaFields()},
			{ID: "deleteVersion", Label: "Delete version", Title: "Delete a version", Submit: "Delete", Destructive: true, Fields: []console.Field{
				{Name: "version", Label: "Version", Type: "select", Required: true, Options: versions,
					Help: "The version is soft deleted, then permanently deleted. A version another schema references cannot be deleted."}}},
			{ID: "edit", Label: "Edit", Title: "Edit subject", Submit: "Save", Fields: []console.Field{
				{Name: "compatibility", Label: "Compatibility", Type: "select", Options: append([]string{""}, registryCompatibilities...),
					OptionLabels: map[string]string{"": "Inherited from the schema registry"}},
				{Name: "mode", Label: "Mode", Type: "select", Options: []string{"", "READWRITE", "READONLY", "IMPORT"},
					OptionLabels: map[string]string{"": "Unchanged"}}}},
			{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, ConfirmWord: path[2],
				Confirm: "Every version of the subject is soft deleted, then permanently deleted."},
		}
	}
	if len(path) != 1 {
		return nil
	}
	cfg, _ := r.GetSchemaConfig(ctx, &srpb.GetSchemaConfigRequest{Name: name + "/config"})
	mode, _ := r.GetSchemaMode(ctx, &srpb.GetSchemaModeRequest{Name: name + "/mode"})
	return []console.Action{
		{ID: "subject", Label: "Create subject", Title: "Create subject", Submit: "Create", Page: true, Fields: append([]console.Field{
			{Name: "subject", Label: "Subject name", Type: "text", Required: true, Pattern: `^[A-Za-z][A-Za-z0-9._~%+\-]*$`,
				Help: "Such as orders-value, the topic's value subject. Starts with a letter."},
			{Name: "context", Label: "Context", Type: "text", Default: ".",
				Help: "\".\", the default context, or a context's name, which is created with its first subject."}},
			registrySchemaFields()...)},
		{ID: "edit", Label: "Edit", Title: "Edit schema registry", Submit: "Save", Fields: []console.Field{
			{Name: "compatibility", Label: "Compatibility", Type: "select", Required: true, Default: cfg.GetCompatibility().String(), Options: registryCompatibilities},
			{Name: "mode", Label: "Mode", Type: "select", Required: true, Default: mode.GetMode().String(), Options: []string{"READWRITE", "READONLY", "IMPORT"}}}},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, ConfirmWord: lastSegment(name),
			Confirm: "The schema registry and every schema in it are deleted."},
	}
}

func (p managedKafkaRegistryProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	r, err := p.registry()
	if err != nil {
		return err
	}
	if len(path) == 0 {
		return errors.New("no schema registry")
	}
	name, err := managedKafkaRegistryName(project, path[0])
	if err != nil {
		return err
	}
	register := func(subject string) error {
		refs, err := registryRefs(values["references"])
		if err != nil {
			return err
		}
		t := srpb.Schema_SchemaType(srpb.Schema_SchemaType_value[values["schemaType"]])
		_, err = r.CreateVersion(ctx, &srpb.CreateVersionRequest{Parent: subject, Schema: values["schema"], SchemaType: &t, References: refs})
		return err
	}
	if len(path) == 3 && path[1] == "subjects" {
		cfgName, modeName := registryConfigNames(name, path[2])
		switch action {
		case "version":
			return register(registrySubjectPath(name, path[2]))
		case "deleteVersion":
			v := registrySubjectPath(name, path[2]) + "/versions/" + strings.TrimSpace(values["version"])
			if _, err := r.DeleteVersion(ctx, &srpb.DeleteVersionRequest{Name: v}); err != nil {
				return err
			}
			t := true
			_, err := r.DeleteVersion(ctx, &srpb.DeleteVersionRequest{Name: v, Permanent: &t})
			return err
		case "edit":
			setConfig := func() error {
				if c := values["compatibility"]; c != "" {
					v := srpb.SchemaConfig_CompatibilityType(srpb.SchemaConfig_CompatibilityType_value[c])
					_, err := r.UpdateSchemaConfig(ctx, &srpb.UpdateSchemaConfigRequest{Name: cfgName, Compatibility: &v})
					return err
				}
				if _, err := r.GetSchemaConfig(ctx, &srpb.GetSchemaConfigRequest{Name: cfgName}); err == nil {
					_, err := r.DeleteSchemaConfig(ctx, &srpb.DeleteSchemaConfigRequest{Name: cfgName})
					return err
				}
				return nil
			}
			m := values["mode"]
			setMode := func() error {
				if m == "" {
					return nil
				}
				_, err := r.UpdateSchemaMode(ctx, &srpb.UpdateSchemaModeRequest{Name: modeName,
					Mode: srpb.SchemaMode_ModeType(srpb.SchemaMode_ModeType_value[m])})
				return err
			}
			// READONLY refuses a configuration change: the compatibility
			// is set while the subject is still writable.
			if m == "READONLY" {
				if err := setConfig(); err != nil {
					return err
				}
				return setMode()
			}
			if err := setMode(); err != nil {
				return err
			}
			return setConfig()
		case "delete":
			sub := registrySubjectPath(name, path[2])
			if _, err := r.DeleteSubject(ctx, &srpb.DeleteSubjectRequest{Name: sub}); err != nil {
				return err
			}
			t := true
			_, err := r.DeleteSubject(ctx, &srpb.DeleteSubjectRequest{Name: sub, Permanent: &t})
			return err
		}
		return fmt.Errorf("unknown action %q", action)
	}
	switch action {
	case "subject":
		sub := strings.TrimSpace(values["subject"])
		if c := strings.TrimPrefix(strings.TrimSpace(values["context"]), "."); c != "" {
			return register(name + "/contexts/" + c + "/subjects/" + sub)
		}
		return register(name + "/subjects/" + sub)
	case "edit":
		// READONLY refuses a configuration change: the compatibility is set
		// while the registry is still writable.
		v := srpb.SchemaConfig_CompatibilityType(srpb.SchemaConfig_CompatibilityType_value[values["compatibility"]])
		setConfig := func() error {
			_, err := r.UpdateSchemaConfig(ctx, &srpb.UpdateSchemaConfigRequest{Name: name + "/config", Compatibility: &v})
			return err
		}
		setMode := func() error {
			_, err := r.UpdateSchemaMode(ctx, &srpb.UpdateSchemaModeRequest{Name: name + "/mode",
				Mode: srpb.SchemaMode_ModeType(srpb.SchemaMode_ModeType_value[values["mode"]])})
			return err
		}
		if values["mode"] == "READONLY" {
			if err := setConfig(); err != nil {
				return err
			}
			return setMode()
		}
		if err := setMode(); err != nil {
			return err
		}
		return setConfig()
	case "delete":
		_, err := r.DeleteSchemaRegistry(ctx, &srpb.DeleteSchemaRegistryRequest{Name: name})
		return err
	}
	return fmt.Errorf("unknown action %q", action)
}
