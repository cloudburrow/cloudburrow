package main

// Agent Platform's TensorBoard, Feature Store and RAG Engine console pages
// (#2402), in Google's layout where its pages describe one
// (https://docs.cloud.google.com/vertex-ai/docs/experiments/tensorboard-setup,
// .../featurestore/latest/create-featuregroup, .../create-onlinestore,
// .../create-featureview, https://docs.cloud.google.com/vertex-ai/generative-ai/docs/rag-engine/rag-quickstart,
// read 2026-12-02):
//
//   - Experiments > TensorBoard instances: "Create" (Display name,
//     Description, Region), a TensorBoard's page listing its experiments,
//     runs and time series with each series' last value, and Read data,
//     which reads one series' points (CloudBurrow's: Google opens the
//     TensorBoard web app, which is not served);
//   - Feature Store's Feature groups ("Create feature group": the BigQuery
//     source and its entity ID columns; a group's page, its features and
//     Add features) and Online stores ("Create online store": Bigtable
//     with its node counts, or Optimized; a store's page, its feature
//     views, Create feature view from a BigQuery source or feature groups,
//     Sync and Fetch feature values);
//   - RAG Engine's corpora ("Create corpus": the embedding model and vector
//     database; a corpus's page, its files, Import files from Cloud
//     Storage and Test retrieval, which sends RetrieveContexts).
//
// UNVERIFIED (re-read 2026-12-02, not documented on the pages above): the
// lists' columns and the pages' field and tab names.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/localai"
)

func (v vertexAPI) ready() error {
	if v.at() == "" {
		return errors.New("the local AI endpoint is not running")
	}
	return nil
}

func (v vertexAPI) tensorboards(ctx context.Context) (*aiplatform.TensorboardClient, error) {
	if err := v.ready(); err != nil {
		return nil, err
	}
	return aiplatform.NewTensorboardClient(ctx, v.opts()...)
}

func (v vertexAPI) featureRegistry(ctx context.Context) (*aiplatform.FeatureRegistryClient, error) {
	if err := v.ready(); err != nil {
		return nil, err
	}
	return aiplatform.NewFeatureRegistryClient(ctx, v.opts()...)
}

func (v vertexAPI) featureAdmin(ctx context.Context) (*aiplatform.FeatureOnlineStoreAdminClient, error) {
	if err := v.ready(); err != nil {
		return nil, err
	}
	return aiplatform.NewFeatureOnlineStoreAdminClient(ctx, v.opts()...)
}

func (v vertexAPI) featureOnline(ctx context.Context) (*aiplatform.FeatureOnlineStoreClient, error) {
	if err := v.ready(); err != nil {
		return nil, err
	}
	return aiplatform.NewFeatureOnlineStoreClient(ctx, v.opts()...)
}

func (v vertexAPI) ragData(ctx context.Context) (*aiplatform.VertexRagDataClient, error) {
	if err := v.ready(); err != nil {
		return nil, err
	}
	return aiplatform.NewVertexRagDataClient(ctx, v.opts()...)
}

func (v vertexAPI) rag(ctx context.Context) (*aiplatform.VertexRagClient, error) {
	if err := v.ready(); err != nil {
		return nil, err
	}
	return aiplatform.NewVertexRagClient(ctx, v.opts()...)
}

func apSplitList(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == ' ' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// ---- TensorBoard instances

type tensorboardsProvider struct{ api vertexAPI }

func (tensorboardsProvider) ID() string           { return "vertex-tensorboards" }
func (tensorboardsProvider) Title() string        { return "Experiments" }
func (tensorboardsProvider) ScopeKey() string     { return colabRegionKey }
func (tensorboardsProvider) CreateTitle() string  { return "Create a Vertex AI TensorBoard instance" }
func (tensorboardsProvider) CreateSubmit() string { return "Create" }

func (p tensorboardsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	l := console.Listing{Columns: []string{"Name", "Runs", "Default", "Created"}, NameColumn: "ID", Noun: "TensorBoard instances", Scope: colabScope(ctx)}
	if project == "" {
		l.Prompt = "TensorBoard instances are listed per project. Choose one in the toolbar."
		return l, nil
	}
	c, err := p.api.tensorboards(ctx)
	if err != nil {
		return l, err
	}
	defer func() { _ = c.Close() }()
	for it := c.ListTensorboards(ctx, &aiplatformpb.ListTensorboardsRequest{Parent: colabParent(ctx, project)}); ; {
		tb, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return l, err
		}
		l.Items = append(l.Items, console.Resource{Name: vertexLast(tb.GetName()), Fields: map[string]string{"Name": tb.GetDisplayName(),
			"Runs": strconv.Itoa(int(tb.GetRunCount())), "Default": map[bool]string{true: "Yes", false: "No"}[tb.GetIsDefault()],
			"Created": optVertexTime(tb.GetCreateTime())}})
	}
	l.Total, l.RowsOpenable = len(l.Items), true
	return l, nil
}

func (tensorboardsProvider) CreateForm() (string, []console.Field) {
	return "Create a Vertex AI TensorBoard instance", []console.Field{
		{Name: "displayName", Label: "Display name", Type: "text", Required: true, Pattern: `^.{1,128}$`},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "isDefault", Label: "Make this the default TensorBoard of the region", Type: "checkbox"},
	}
}

func (p tensorboardsProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if project == "" {
		return "", errors.New("choose a project before creating a TensorBoard instance")
	}
	c, err := p.api.tensorboards(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	op, err := c.CreateTensorboard(ctx, &aiplatformpb.CreateTensorboardRequest{Parent: colabParent(ctx, project), Tensorboard: &aiplatformpb.Tensorboard{
		DisplayName: strings.TrimSpace(values["displayName"]), Description: values["description"], IsDefault: values["isDefault"] == "true"}})
	if err != nil {
		return "", err
	}
	tb, err := op.Wait(ctx)
	if err != nil {
		return "", err
	}
	return vertexLast(tb.GetName()), nil
}

// tbSeries are a TensorBoard's time series, by experiment and run.
type tbSeriesRow struct {
	exp, run string
	ts       *aiplatformpb.TensorboardTimeSeries
}

func tbAllSeries(ctx context.Context, c *aiplatform.TensorboardClient, board string) ([]tbSeriesRow, error) {
	var out []tbSeriesRow
	for ei := c.ListTensorboardExperiments(ctx, &aiplatformpb.ListTensorboardExperimentsRequest{Parent: board}); ; {
		e, err := ei.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		for ri := c.ListTensorboardRuns(ctx, &aiplatformpb.ListTensorboardRunsRequest{Parent: e.GetName()}); ; {
			r, err := ri.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				return nil, err
			}
			found := false
			for si := c.ListTensorboardTimeSeries(ctx, &aiplatformpb.ListTensorboardTimeSeriesRequest{Parent: r.GetName()}); ; {
				ts, err := si.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					return nil, err
				}
				found = true
				out = append(out, tbSeriesRow{exp: vertexLast(e.GetName()), run: vertexLast(r.GetName()), ts: ts})
			}
			if !found {
				out = append(out, tbSeriesRow{exp: vertexLast(e.GetName()), run: vertexLast(r.GetName())})
			}
		}
	}
	return out, nil
}

func tbValue(p *aiplatformpb.TimeSeriesDataPoint) string {
	switch {
	case p.GetScalar() != nil:
		return strconv.FormatFloat(p.GetScalar().GetValue(), 'g', 6, 64)
	case p.GetTensor() != nil:
		return fmt.Sprintf("tensor (%d bytes)", len(p.GetTensor().GetValue()))
	case p.GetBlobs() != nil:
		return fmt.Sprintf("%d blobs", len(p.GetBlobs().GetValues()))
	}
	return "—"
}

func (p tensorboardsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	c, err := p.api.tensorboards(ctx)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	defer func() { _ = c.Close() }()
	name := colabParent(ctx, project) + "/tensorboards/" + path[0]
	tb, err := c.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: name})
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	props := []console.Property{
		{Label: "Name", Value: tb.GetDisplayName()}, {Label: "ID", Value: path[0], Copy: tb.GetName()},
		{Label: "Region", Value: vertexLocation(tb.GetName())}, {Label: "Description", Value: dashIfEmpty(tb.GetDescription())},
		{Label: "Default", Value: map[bool]string{true: "Yes", false: "No"}[tb.GetIsDefault()]},
		{Label: "Runs", Value: strconv.Itoa(int(tb.GetRunCount()))}, {Label: "Created", Value: optVertexTime(tb.GetCreateTime())},
		{Label: "Labels", Value: pipelineLabels(tb.GetLabels())},
	}
	rows, err := tbAllSeries(ctx, c, name)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	series := console.Listing{Columns: []string{"Experiment", "Run", "Time series", "Type", "Last step", "Last value"}, NameColumn: "Series", Noun: "time series"}
	for _, r := range rows {
		f := map[string]string{"Experiment": r.exp, "Run": r.run, "Time series": "—", "Type": "—", "Last step": "—", "Last value": "—"}
		id := r.exp + "/" + r.run
		if r.ts != nil {
			id += "/" + vertexLast(r.ts.GetName())
			f["Time series"], f["Type"] = r.ts.GetDisplayName(), r.ts.GetValueType().String()
			if md := r.ts.GetMetadata(); md != nil {
				f["Last step"] = strconv.FormatInt(md.GetMaxStep(), 10)
				if d, err := c.ExportTensorboardTimeSeriesData(ctx, &aiplatformpb.ExportTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: r.ts.GetName(),
					OrderBy: "step desc", PageSize: 1}).Next(); err == nil {
					f["Last value"] = tbValue(d)
				}
			}
		}
		series.Items = append(series.Items, console.Resource{Name: id, Fields: f})
	}
	series.Total = len(series.Items)
	return console.Detail{Title: tb.GetDisplayName(), Sections: []console.Section{
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "TensorBoard instance", Properties: props}}},
		{ID: "series", Label: "Experiments", Listing: series},
	}, Actions: p.DetailActions(ctx, project, path)}, nil
}

func (p tensorboardsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 || project == "" {
		return nil
	}
	c, err := p.api.tensorboards(ctx)
	if err != nil {
		return nil
	}
	defer func() { _ = c.Close() }()
	rows, _ := tbAllSeries(ctx, c, colabParent(ctx, project)+"/tensorboards/"+path[0])
	var opts []string
	labels := map[string]string{}
	for _, r := range rows {
		if r.ts != nil {
			id := r.exp + "/" + r.run + "/" + vertexLast(r.ts.GetName())
			opts = append(opts, id)
			labels[id] = r.exp + " › " + r.run + " › " + r.ts.GetDisplayName()
		}
	}
	return []console.Action{{ID: "read", Label: "Read data", Title: "Read time series data", Submit: "Read", Fields: []console.Field{
		{Name: "series", Label: "Time series", Type: "select", Required: true, Options: opts, OptionLabels: labels},
		{Name: "maxDataPoints", Label: "Maximum data points", Type: "number", Default: "1000", Pattern: `^[1-9][0-9]*$`,
			Help: "Up to 10,000; a series with more points answers this many, chosen at random."}}}}
}

func (p tensorboardsProvider) ActAtResult(ctx context.Context, project string, path []string, action string, values map[string]string) (*console.Listing, error) {
	if len(path) != 1 || action != "read" {
		return nil, fmt.Errorf("unknown action %q", action)
	}
	parts := strings.Split(values["series"], "/")
	if len(parts) != 3 {
		return nil, errors.New("choose a time series")
	}
	c, err := p.api.tensorboards(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	n, _ := strconv.Atoi(values["maxDataPoints"])
	name := colabParent(ctx, project) + "/tensorboards/" + path[0] + "/experiments/" + parts[0] + "/runs/" + parts[1] + "/timeSeries/" + parts[2]
	resp, err := c.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: name, MaxDataPoints: int32(n)})
	if err != nil {
		return nil, err
	}
	l := &console.Listing{Columns: []string{"Step", "Value", "Wall time"}, NameColumn: "Step", Noun: "data points"}
	for _, pt := range resp.GetTimeSeriesData().GetValues() {
		s := strconv.FormatInt(pt.GetStep(), 10)
		l.Items = append(l.Items, console.Resource{Name: s, Fields: map[string]string{"Step": s, "Value": tbValue(pt), "Wall time": optVertexTime(pt.GetWallTime())}})
	}
	l.Total = len(l.Items)
	return l, nil
}

func (p tensorboardsProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	_, err := p.ActAtResult(ctx, project, path, action, values)
	return err
}

func (p tensorboardsProvider) Delete(ctx context.Context, project, name string) error {
	c, err := p.api.tensorboards(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	op, err := c.DeleteTensorboard(ctx, &aiplatformpb.DeleteTensorboardRequest{Name: colabParent(ctx, project) + "/tensorboards/" + name})
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}

// ---- Feature Store: feature groups

type featureGroupsProvider struct{ api vertexAPI }

func (featureGroupsProvider) ID() string           { return "vertex-feature-groups" }
func (featureGroupsProvider) Title() string        { return "Feature Store" }
func (featureGroupsProvider) ScopeKey() string     { return colabRegionKey }
func (featureGroupsProvider) CreateTitle() string  { return "Create feature group" }
func (featureGroupsProvider) CreateSubmit() string { return "Create" }

const fsIDPattern = `^[a-z_][a-z0-9_]{0,127}$`

func (p featureGroupsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	l := console.Listing{Columns: []string{"BigQuery source", "Entity ID columns", "Created"}, NameColumn: "Name", Noun: "feature groups", Scope: colabScope(ctx)}
	if project == "" {
		l.Prompt = "Feature groups are listed per project. Choose one in the toolbar."
		return l, nil
	}
	c, err := p.api.featureRegistry(ctx)
	if err != nil {
		return l, err
	}
	defer func() { _ = c.Close() }()
	for it := c.ListFeatureGroups(ctx, &aiplatformpb.ListFeatureGroupsRequest{Parent: colabParent(ctx, project)}); ; {
		g, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return l, err
		}
		ent := g.GetBigQuery().GetEntityIdColumns()
		if len(ent) == 0 {
			ent = []string{"entity_id"}
		}
		l.Items = append(l.Items, console.Resource{Name: vertexLast(g.GetName()), Fields: map[string]string{
			"BigQuery source": g.GetBigQuery().GetBigQuerySource().GetInputUri(), "Entity ID columns": strings.Join(ent, ", "),
			"Created": optVertexTime(g.GetCreateTime())}})
	}
	l.Total, l.RowsOpenable = len(l.Items), true
	return l, nil
}

func (featureGroupsProvider) CreateForm() (string, []console.Field) {
	return "Create feature group", []console.Field{
		{Name: "id", Label: "Name", Type: "text", Required: true, Pattern: fsIDPattern, Help: "Lowercase letters, numbers and underscores; not starting with a number."},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "uri", Label: "BigQuery table or view", Type: "text", Required: true, Pattern: `^bq://[^.]+\.[A-Za-z0-9_]+\.[^.]+$`, Help: "bq://PROJECT.DATASET.TABLE"},
		{Name: "entity", Label: "Entity ID columns", Type: "text", Help: "Separated by commas; empty uses entity_id."},
	}
}

func (p featureGroupsProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if project == "" {
		return "", errors.New("choose a project before creating a feature group")
	}
	c, err := p.api.featureRegistry(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	op, err := c.CreateFeatureGroup(ctx, &aiplatformpb.CreateFeatureGroupRequest{Parent: colabParent(ctx, project), FeatureGroupId: values["id"],
		FeatureGroup: &aiplatformpb.FeatureGroup{Description: values["description"], Source: &aiplatformpb.FeatureGroup_BigQuery_{BigQuery: &aiplatformpb.FeatureGroup_BigQuery{
			BigQuerySource: &aiplatformpb.BigQuerySource{InputUri: strings.TrimSpace(values["uri"])}, EntityIdColumns: apSplitList(values["entity"])}}}})
	if err != nil {
		return "", err
	}
	g, err := op.Wait(ctx)
	if err != nil {
		return "", err
	}
	return vertexLast(g.GetName()), nil
}

func (p featureGroupsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	c, err := p.api.featureRegistry(ctx)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	defer func() { _ = c.Close() }()
	name := colabParent(ctx, project) + "/featureGroups/" + path[0]
	g, err := c.GetFeatureGroup(ctx, &aiplatformpb.GetFeatureGroupRequest{Name: name})
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	props := []console.Property{{Label: "Name", Value: path[0], Copy: g.GetName()}, {Label: "Region", Value: vertexLocation(g.GetName())},
		{Label: "Description", Value: dashIfEmpty(g.GetDescription())}, {Label: "BigQuery source", Value: g.GetBigQuery().GetBigQuerySource().GetInputUri()},
		{Label: "Entity ID columns", Value: dashIfEmpty(strings.Join(g.GetBigQuery().GetEntityIdColumns(), ", "))},
		{Label: "Created", Value: optVertexTime(g.GetCreateTime())}, {Label: "Labels", Value: pipelineLabels(g.GetLabels())}}
	feats := console.Listing{Columns: []string{"Column", "Description", "Created"}, NameColumn: "Feature", Noun: "features"}
	for it := c.ListFeatures(ctx, &aiplatformpb.ListFeaturesRequest{Parent: name}); ; {
		f, err := it.Next()
		if err != nil {
			break
		}
		feats.Items = append(feats.Items, console.Resource{Name: vertexLast(f.GetName()), Fields: map[string]string{"Column": f.GetVersionColumnName(),
			"Description": dashIfEmpty(f.GetDescription()), "Created": optVertexTime(f.GetCreateTime())}})
	}
	feats.Total = len(feats.Items)
	return console.Detail{Title: path[0], Sections: []console.Section{
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Feature group", Properties: props}}},
		{ID: "features", Label: "Features", Listing: feats},
	}, Actions: p.DetailActions(ctx, project, path)}, nil
}

func (p featureGroupsProvider) DetailActions(_ context.Context, project string, path []string) []console.Action {
	if len(path) != 1 || project == "" {
		return nil
	}
	return []console.Action{{ID: "addFeatures", Label: "Add features", Title: "Add features", Submit: "Save", Fields: []console.Field{
		{Name: "features", Label: "Features", Type: "textarea", Required: true,
			Help: "One feature a line: its name, and optionally the BigQuery column holding it after a space (the name by default)."}}}}
}

func (p featureGroupsProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 1 || action != "addFeatures" {
		return fmt.Errorf("unknown action %q", action)
	}
	c, err := p.api.featureRegistry(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	var reqs []*aiplatformpb.CreateFeatureRequest
	for _, line := range strings.Split(values["features"], "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		ft := &aiplatformpb.Feature{}
		if len(f) > 1 {
			ft.VersionColumnName = f[1]
		}
		reqs = append(reqs, &aiplatformpb.CreateFeatureRequest{FeatureId: f[0], Feature: ft})
	}
	op, err := c.BatchCreateFeatures(ctx, &aiplatformpb.BatchCreateFeaturesRequest{Parent: colabParent(ctx, project) + "/featureGroups/" + path[0], Requests: reqs})
	if err != nil {
		return err
	}
	_, err = op.Wait(ctx)
	return err
}

func (p featureGroupsProvider) Delete(ctx context.Context, project, name string) error {
	c, err := p.api.featureRegistry(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	op, err := c.DeleteFeatureGroup(ctx, &aiplatformpb.DeleteFeatureGroupRequest{Name: colabParent(ctx, project) + "/featureGroups/" + name, Force: true})
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}

// ---- Feature Store: online stores

type featureOnlineStoresProvider struct{ api vertexAPI }

func (featureOnlineStoresProvider) ID() string           { return "vertex-feature-online-stores" }
func (featureOnlineStoresProvider) Title() string        { return "Feature Store" }
func (featureOnlineStoresProvider) ScopeKey() string     { return colabRegionKey }
func (featureOnlineStoresProvider) CreateTitle() string  { return "Create online store" }
func (featureOnlineStoresProvider) CreateSubmit() string { return "Create" }

func onlineType(s *aiplatformpb.FeatureOnlineStore) string {
	if s.GetOptimized() != nil {
		return "Optimized"
	}
	return "Bigtable"
}

func (p featureOnlineStoresProvider) List(ctx context.Context, project string) (console.Listing, error) {
	l := console.Listing{Columns: []string{"Type", "State", "Created"}, NameColumn: "Name", Noun: "online stores", Scope: colabScope(ctx)}
	if project == "" {
		l.Prompt = "Online stores are listed per project. Choose one in the toolbar."
		return l, nil
	}
	c, err := p.api.featureAdmin(ctx)
	if err != nil {
		return l, err
	}
	defer func() { _ = c.Close() }()
	for it := c.ListFeatureOnlineStores(ctx, &aiplatformpb.ListFeatureOnlineStoresRequest{Parent: colabParent(ctx, project)}); ; {
		s, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return l, err
		}
		l.Items = append(l.Items, console.Resource{Name: vertexLast(s.GetName()), Fields: map[string]string{"Type": onlineType(s),
			"State": s.GetState().String(), "Created": optVertexTime(s.GetCreateTime())}})
	}
	l.Total, l.RowsOpenable = len(l.Items), true
	return l, nil
}

func (featureOnlineStoresProvider) CreateForm() (string, []console.Field) {
	return "Create online store", []console.Field{
		{Name: "id", Label: "Name", Type: "text", Required: true, Pattern: `^[a-z_][a-z0-9_]{0,59}$`},
		{Name: "type", Label: "Online serving type", Type: "radio", Options: []string{"bigtable", "optimized"}, Default: "optimized",
			OptionLabels: map[string]string{"bigtable": "Bigtable online serving", "optimized": "Optimized online serving"}},
		{Name: "minNodes", Label: "Minimum node count", Type: "number", Default: "1", ShowWhen: "type=bigtable", Pattern: `^[1-9][0-9]*$`},
		{Name: "maxNodes", Label: "Maximum node count", Type: "number", Default: "1", ShowWhen: "type=bigtable", Pattern: `^[1-9][0-9]*$`},
		{Name: "cpuTarget", Label: "CPU utilization target", Type: "number", Default: "50", ShowWhen: "type=bigtable", Pattern: `^[0-9]{1,2}$`},
	}
}

func (p featureOnlineStoresProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if project == "" {
		return "", errors.New("choose a project before creating an online store")
	}
	c, err := p.api.featureAdmin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	fos := &aiplatformpb.FeatureOnlineStore{}
	if values["type"] == "bigtable" {
		lo, _ := strconv.Atoi(values["minNodes"])
		hi, _ := strconv.Atoi(values["maxNodes"])
		cpu, _ := strconv.Atoi(values["cpuTarget"])
		fos.StorageType = &aiplatformpb.FeatureOnlineStore_Bigtable_{Bigtable: &aiplatformpb.FeatureOnlineStore_Bigtable{
			AutoScaling: &aiplatformpb.FeatureOnlineStore_Bigtable_AutoScaling{MinNodeCount: int32(lo), MaxNodeCount: int32(hi), CpuUtilizationTarget: int32(cpu)}}}
	} else {
		fos.StorageType = &aiplatformpb.FeatureOnlineStore_Optimized_{Optimized: &aiplatformpb.FeatureOnlineStore_Optimized{}}
	}
	op, err := c.CreateFeatureOnlineStore(ctx, &aiplatformpb.CreateFeatureOnlineStoreRequest{Parent: colabParent(ctx, project), FeatureOnlineStoreId: values["id"], FeatureOnlineStore: fos})
	if err != nil {
		return "", err
	}
	s, err := op.Wait(ctx)
	if err != nil {
		return "", err
	}
	return vertexLast(s.GetName()), nil
}

func (p featureOnlineStoresProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	c, err := p.api.featureAdmin(ctx)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	defer func() { _ = c.Close() }()
	name := colabParent(ctx, project) + "/featureOnlineStores/" + path[0]
	s, err := c.GetFeatureOnlineStore(ctx, &aiplatformpb.GetFeatureOnlineStoreRequest{Name: name})
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	props := []console.Property{{Label: "Name", Value: path[0], Copy: s.GetName()}, {Label: "Region", Value: vertexLocation(s.GetName())},
		{Label: "Online serving type", Value: onlineType(s)}, {Label: "State", Value: s.GetState().String()},
		{Label: "Public endpoint", Value: dashIfEmpty(s.GetDedicatedServingEndpoint().GetPublicEndpointDomainName())},
		{Label: "Created", Value: optVertexTime(s.GetCreateTime())}, {Label: "Labels", Value: pipelineLabels(s.GetLabels())}}
	if bt := s.GetBigtable(); bt != nil {
		props = append(props, console.Property{Label: "Node count", Value: fmt.Sprintf("%d to %d", bt.GetAutoScaling().GetMinNodeCount(), bt.GetAutoScaling().GetMaxNodeCount())})
	}
	views := console.Listing{Columns: []string{"Source", "Sync schedule", "Last sync", "Rows synced"}, NameColumn: "Feature view", Noun: "feature views"}
	for it := c.ListFeatureViews(ctx, &aiplatformpb.ListFeatureViewsRequest{Parent: name}); ; {
		v, err := it.Next()
		if err != nil {
			break
		}
		src := v.GetBigQuerySource().GetUri()
		if fr := v.GetFeatureRegistrySource(); fr != nil {
			var gs []string
			for _, g := range fr.GetFeatureGroups() {
				gs = append(gs, g.GetFeatureGroupId()+" ("+strings.Join(g.GetFeatureIds(), ", ")+")")
			}
			src = "Feature groups: " + strings.Join(gs, "; ")
		}
		last, rows := "Never", "—"
		if sy, err := c.ListFeatureViewSyncs(ctx, &aiplatformpb.ListFeatureViewSyncsRequest{Parent: v.GetName(), OrderBy: "create_time desc"}).Next(); err == nil {
			last = optVertexTime(sy.GetCreateTime())
			switch {
			case sy.GetFinalStatus() == nil:
				rows = "Running"
			case sy.GetFinalStatus().GetCode() != 0:
				rows = "Failed: " + sy.GetFinalStatus().GetMessage()
			default:
				rows = strconv.FormatInt(sy.GetSyncSummary().GetRowSynced(), 10)
			}
		}
		views.Items = append(views.Items, console.Resource{Name: vertexLast(v.GetName()), Fields: map[string]string{"Source": src,
			"Sync schedule": dashIfEmpty(v.GetSyncConfig().GetCron()), "Last sync": last, "Rows synced": rows}})
	}
	views.Total = len(views.Items)
	return console.Detail{Title: path[0], Sections: []console.Section{
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Online store", Properties: props}}},
		{ID: "views", Label: "Feature views", Listing: views},
	}, Actions: p.DetailActions(ctx, project, path)}, nil
}

func (p featureOnlineStoresProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 || project == "" {
		return nil
	}
	c, err := p.api.featureAdmin(ctx)
	if err != nil {
		return nil
	}
	defer func() { _ = c.Close() }()
	var views []string
	for it := c.ListFeatureViews(ctx, &aiplatformpb.ListFeatureViewsRequest{Parent: colabParent(ctx, project) + "/featureOnlineStores/" + path[0]}); ; {
		v, err := it.Next()
		if err != nil {
			break
		}
		views = append(views, vertexLast(v.GetName()))
	}
	return []console.Action{
		{ID: "createView", Label: "Create feature view", Title: "Create feature view", Submit: "Create", Fields: []console.Field{
			{Name: "id", Label: "Name", Type: "text", Required: true, Pattern: `^[a-z_][a-z0-9_]{0,59}$`},
			{Name: "source", Label: "Data source", Type: "radio", Options: []string{"registry", "bigquery"}, Default: "registry",
				OptionLabels: map[string]string{"registry": "Feature groups", "bigquery": "BigQuery table or view"}},
			{Name: "groups", Label: "Feature groups and features", Type: "textarea", ShowWhen: "source=registry",
				Help: "One feature group a line: its name, then its features separated by spaces."},
			{Name: "uri", Label: "BigQuery table or view", Type: "text", ShowWhen: "source=bigquery", Help: "bq://PROJECT.DATASET.TABLE"},
			{Name: "entity", Label: "Entity ID columns", Type: "text", ShowWhen: "source=bigquery", Help: "Separated by commas."},
			{Name: "cron", Label: "Sync schedule (cron)", Type: "text", Help: "For example 0 * * * *; empty syncs only on demand."},
			{Name: "embedding", Label: "Embedding column", Type: "text", Help: "Optimized stores: the column searched by SearchNearestEntities."},
			{Name: "syncNow", Label: "Sync immediately", Type: "checkbox", Default: "true"}}},
		{ID: "sync", Label: "Sync", Title: "Sync feature view", Submit: "Sync", Fields: []console.Field{
			{Name: "view", Label: "Feature view", Type: "select", Required: true, Options: views}}},
		{ID: "fetch", Label: "Fetch feature values", Title: "Fetch feature values", Submit: "Fetch", Fields: []console.Field{
			{Name: "view", Label: "Feature view", Type: "select", Required: true, Options: views},
			{Name: "key", Label: "Entity ID", Type: "text", Required: true, Help: "A composite key's parts separated by commas, in the entity ID columns' order."}}},
	}
}

func (p featureOnlineStoresProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	_, err := p.ActAtResult(ctx, project, path, action, values)
	return err
}

func (p featureOnlineStoresProvider) ActAtResult(ctx context.Context, project string, path []string, action string, values map[string]string) (*console.Listing, error) {
	if len(path) != 1 {
		return nil, fmt.Errorf("unknown action %q", action)
	}
	store := colabParent(ctx, project) + "/featureOnlineStores/" + path[0]
	switch action {
	case "createView":
		c, err := p.api.featureAdmin(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = c.Close() }()
		fv := &aiplatformpb.FeatureView{}
		if values["source"] == "bigquery" {
			fv.Source = &aiplatformpb.FeatureView_BigQuerySource_{BigQuerySource: &aiplatformpb.FeatureView_BigQuerySource{Uri: strings.TrimSpace(values["uri"]),
				EntityIdColumns: apSplitList(values["entity"])}}
		} else {
			src := &aiplatformpb.FeatureView_FeatureRegistrySource{}
			for _, line := range strings.Split(values["groups"], "\n") {
				f := strings.Fields(line)
				if len(f) > 0 {
					src.FeatureGroups = append(src.FeatureGroups, &aiplatformpb.FeatureView_FeatureRegistrySource_FeatureGroup{FeatureGroupId: f[0], FeatureIds: f[1:]})
				}
			}
			fv.Source = &aiplatformpb.FeatureView_FeatureRegistrySource_{FeatureRegistrySource: src}
		}
		if cron := strings.TrimSpace(values["cron"]); cron != "" {
			fv.SyncConfig = &aiplatformpb.FeatureView_SyncConfig{Cron: cron}
		}
		if e := strings.TrimSpace(values["embedding"]); e != "" {
			fv.IndexConfig = &aiplatformpb.FeatureView_IndexConfig{EmbeddingColumn: e}
		}
		op, err := c.CreateFeatureView(ctx, &aiplatformpb.CreateFeatureViewRequest{Parent: store, FeatureViewId: values["id"], FeatureView: fv,
			RunSyncImmediately: values["syncNow"] == "true"})
		if err != nil {
			return nil, err
		}
		_, err = op.Wait(ctx)
		return nil, err
	case "sync":
		c, err := p.api.featureAdmin(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = c.Close() }()
		_, err = c.SyncFeatureView(ctx, &aiplatformpb.SyncFeatureViewRequest{FeatureView: store + "/featureViews/" + values["view"]})
		return nil, err
	case "fetch":
		c, err := p.api.featureOnline(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = c.Close() }()
		key := &aiplatformpb.FeatureViewDataKey{KeyOneof: &aiplatformpb.FeatureViewDataKey_Key{Key: strings.TrimSpace(values["key"])}}
		if parts := apSplitList(values["key"]); len(parts) > 1 {
			key.KeyOneof = &aiplatformpb.FeatureViewDataKey_CompositeKey_{CompositeKey: &aiplatformpb.FeatureViewDataKey_CompositeKey{Parts: parts}}
		}
		resp, err := c.FetchFeatureValues(ctx, &aiplatformpb.FetchFeatureValuesRequest{FeatureView: store + "/featureViews/" + values["view"], DataKey: key})
		if err != nil {
			return nil, err
		}
		l := &console.Listing{Columns: []string{"Feature", "Value"}, NameColumn: "Feature", Noun: "features"}
		for _, f := range resp.GetKeyValues().GetFeatures() {
			b, _ := protojson.Marshal(f.GetValue())
			l.Items = append(l.Items, console.Resource{Name: f.GetName(), Fields: map[string]string{"Feature": f.GetName(), "Value": string(b)}})
		}
		l.Total = len(l.Items)
		return l, nil
	}
	return nil, fmt.Errorf("unknown action %q", action)
}

func (p featureOnlineStoresProvider) Delete(ctx context.Context, project, name string) error {
	c, err := p.api.featureAdmin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	op, err := c.DeleteFeatureOnlineStore(ctx, &aiplatformpb.DeleteFeatureOnlineStoreRequest{Name: colabParent(ctx, project) + "/featureOnlineStores/" + name, Force: true})
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}

// ---- RAG Engine

type ragCorporaProvider struct{ api vertexAPI }

func (ragCorporaProvider) ID() string           { return "vertex-rag-corpora" }
func (ragCorporaProvider) Title() string        { return "RAG Engine" }
func (ragCorporaProvider) ScopeKey() string     { return colabRegionKey }
func (ragCorporaProvider) CreateTitle() string  { return "Create corpus" }
func (ragCorporaProvider) CreateSubmit() string { return "Create" }

func ragModelText(c *aiplatformpb.RagCorpus) string {
	ep := c.GetVectorDbConfig().GetRagEmbeddingModelConfig().GetVertexPredictionEndpoint().GetEndpoint()
	if ep == "" {
		return "text-embedding-005 (default)"
	}
	return vertexLast(ep)
}

func ragDBText(c *aiplatformpb.RagCorpus) string {
	if vs := c.GetVectorDbConfig().GetVertexVectorSearch(); vs != nil {
		return "Vector Search: " + vertexLast(vs.GetIndex())
	}
	return "RagManagedDb"
}

func (p ragCorporaProvider) List(ctx context.Context, project string) (console.Listing, error) {
	l := console.Listing{Columns: []string{"Name", "Embedding model", "Vector database", "Created"}, NameColumn: "ID", Noun: "corpora", Scope: colabScope(ctx)}
	if project == "" {
		l.Prompt = "Corpora are listed per project. Choose one in the toolbar."
		return l, nil
	}
	c, err := p.api.ragData(ctx)
	if err != nil {
		return l, err
	}
	defer func() { _ = c.Close() }()
	for it := c.ListRagCorpora(ctx, &aiplatformpb.ListRagCorporaRequest{Parent: colabParent(ctx, project)}); ; {
		rc, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return l, err
		}
		l.Items = append(l.Items, console.Resource{Name: vertexLast(rc.GetName()), Fields: map[string]string{"Name": rc.GetDisplayName(),
			"Embedding model": ragModelText(rc), "Vector database": ragDBText(rc), "Created": optVertexTime(rc.GetCreateTime())}})
	}
	l.Total, l.RowsOpenable = len(l.Items), true
	return l, nil
}

func (ragCorporaProvider) CreateForm() (string, []console.Field) {
	models := append([]string{"text-embedding-005"}, localai.EmbeddingModelIDs...)
	return "Create corpus", []console.Field{
		{Name: "displayName", Label: "Corpus name", Type: "text", Required: true, Pattern: `^.{1,128}$`},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "model", Label: "Embedding model", Type: "select", Options: models, Default: localai.EmbeddingGemmaONNXID,
			Help: "text-embedding-005 is Google's default; this instance embeds only with its local models, so a corpus on it cannot import files."},
		{Name: "db", Label: "Vector database", Type: "radio", Options: []string{"managed", "vectorSearch"}, Default: "managed",
			OptionLabels: map[string]string{"managed": "RagManaged vector store", "vectorSearch": "Vector Search"}},
		{Name: "index", Label: "Index", Type: "text", ShowWhen: "db=vectorSearch", Help: "projects/PROJECT/locations/REGION/indexes/ID, a streaming index"},
		{Name: "indexEndpoint", Label: "Index endpoint", Type: "text", ShowWhen: "db=vectorSearch", Help: "projects/PROJECT/locations/REGION/indexEndpoints/ID, where the index is deployed"},
	}
}

func (p ragCorporaProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if project == "" {
		return "", errors.New("choose a project before creating a corpus")
	}
	c, err := p.api.ragData(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	parent := colabParent(ctx, project)
	vdb := &aiplatformpb.RagVectorDbConfig{RagEmbeddingModelConfig: &aiplatformpb.RagEmbeddingModelConfig{ModelConfig: &aiplatformpb.RagEmbeddingModelConfig_VertexPredictionEndpoint_{
		VertexPredictionEndpoint: &aiplatformpb.RagEmbeddingModelConfig_VertexPredictionEndpoint{Endpoint: parent + "/publishers/google/models/" + values["model"]}}}}
	if values["db"] == "vectorSearch" {
		vdb.VectorDb = &aiplatformpb.RagVectorDbConfig_VertexVectorSearch_{VertexVectorSearch: &aiplatformpb.RagVectorDbConfig_VertexVectorSearch{
			Index: strings.TrimSpace(values["index"]), IndexEndpoint: strings.TrimSpace(values["indexEndpoint"])}}
	}
	op, err := c.CreateRagCorpus(ctx, &aiplatformpb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &aiplatformpb.RagCorpus{
		DisplayName: strings.TrimSpace(values["displayName"]), Description: values["description"],
		BackendConfig: &aiplatformpb.RagCorpus_VectorDbConfig{VectorDbConfig: vdb}}})
	if err != nil {
		return "", err
	}
	rc, err := op.Wait(ctx)
	if err != nil {
		return "", err
	}
	return vertexLast(rc.GetName()), nil
}

func (p ragCorporaProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	c, err := p.api.ragData(ctx)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	defer func() { _ = c.Close() }()
	name := colabParent(ctx, project) + "/ragCorpora/" + path[0]
	rc, err := c.GetRagCorpus(ctx, &aiplatformpb.GetRagCorpusRequest{Name: name})
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	props := []console.Property{{Label: "Name", Value: rc.GetDisplayName()}, {Label: "ID", Value: path[0], Copy: rc.GetName()},
		{Label: "Region", Value: vertexLocation(rc.GetName())}, {Label: "Description", Value: dashIfEmpty(rc.GetDescription())},
		{Label: "Embedding model", Value: ragModelText(rc)}, {Label: "Vector database", Value: ragDBText(rc)},
		{Label: "State", Value: rc.GetCorpusStatus().GetState().String()}, {Label: "Created", Value: optVertexTime(rc.GetCreateTime())}}
	files := console.Listing{Columns: []string{"Name", "Source", "State", "Created"}, NameColumn: "ID", Noun: "files"}
	for it := c.ListRagFiles(ctx, &aiplatformpb.ListRagFilesRequest{Parent: name}); ; {
		f, err := it.Next()
		if err != nil {
			break
		}
		src := "Uploaded"
		if g := f.GetGcsSource(); g != nil {
			src = strings.Join(g.GetUris(), ", ")
		}
		files.Items = append(files.Items, console.Resource{Name: vertexLast(f.GetName()), Fields: map[string]string{"Name": f.GetDisplayName(),
			"Source": src, "State": f.GetFileStatus().GetState().String(), "Created": optVertexTime(f.GetCreateTime())}})
	}
	files.Total = len(files.Items)
	return console.Detail{Title: rc.GetDisplayName(), Sections: []console.Section{
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Corpus", Properties: props}}},
		{ID: "files", Label: "Files", Listing: files},
	}, Actions: p.DetailActions(ctx, project, path)}, nil
}

func (ragCorporaProvider) DetailActions(_ context.Context, project string, path []string) []console.Action {
	if len(path) != 1 || project == "" {
		return nil
	}
	return []console.Action{
		{ID: "import", Label: "Import files", Title: "Import files", Submit: "Import", Fields: []console.Field{
			{Name: "uris", Label: "Cloud Storage files or folders", Type: "textarea", Required: true, Help: "gs://BUCKET/PATH, one a line; a folder imports every file in it."},
			{Name: "chunkSize", Label: "Chunk size", Type: "number", Default: "1024", Pattern: `^[1-9][0-9]*$`},
			{Name: "chunkOverlap", Label: "Chunk overlap", Type: "number", Default: "200", Pattern: `^[0-9]+$`}}},
		{ID: "retrieve", Label: "Test retrieval", Title: "Test retrieval", Submit: "Retrieve", Fields: []console.Field{
			{Name: "query", Label: "Query", Type: "text", Required: true},
			{Name: "topK", Label: "Top k", Type: "number", Default: "10", Pattern: `^[1-9][0-9]*$`}}},
	}
}

func (p ragCorporaProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	_, err := p.ActAtResult(ctx, project, path, action, values)
	return err
}

func (p ragCorporaProvider) ActAtResult(ctx context.Context, project string, path []string, action string, values map[string]string) (*console.Listing, error) {
	if len(path) != 1 {
		return nil, fmt.Errorf("unknown action %q", action)
	}
	name := colabParent(ctx, project) + "/ragCorpora/" + path[0]
	switch action {
	case "import":
		c, err := p.api.ragData(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = c.Close() }()
		size, _ := strconv.Atoi(values["chunkSize"])
		overlap, _ := strconv.Atoi(values["chunkOverlap"])
		op, err := c.ImportRagFiles(ctx, &aiplatformpb.ImportRagFilesRequest{Parent: name, ImportRagFilesConfig: &aiplatformpb.ImportRagFilesConfig{
			ImportSource: &aiplatformpb.ImportRagFilesConfig_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: apSplitList(values["uris"])}},
			RagFileTransformationConfig: &aiplatformpb.RagFileTransformationConfig{RagFileChunkingConfig: &aiplatformpb.RagFileChunkingConfig{
				ChunkingConfig: &aiplatformpb.RagFileChunkingConfig_FixedLengthChunking_{FixedLengthChunking: &aiplatformpb.RagFileChunkingConfig_FixedLengthChunking{
					ChunkSize: int32(size), ChunkOverlap: int32(overlap)}}}}}})
		if err != nil {
			return nil, err
		}
		resp, err := op.Wait(ctx)
		if err != nil {
			return nil, err
		}
		l := &console.Listing{Columns: []string{"Imported", "Skipped", "Failed"}, NameColumn: "Result", Noun: "results", Items: []console.Resource{{Name: "Import",
			Fields: map[string]string{"Imported": strconv.FormatInt(resp.GetImportedRagFilesCount(), 10), "Skipped": strconv.FormatInt(resp.GetSkippedRagFilesCount(), 10),
				"Failed": strconv.FormatInt(resp.GetFailedRagFilesCount(), 10)}}}, Total: 1}
		return l, nil
	case "retrieve":
		c, err := p.api.rag(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = c.Close() }()
		k, _ := strconv.Atoi(values["topK"])
		resp, err := c.RetrieveContexts(ctx, &aiplatformpb.RetrieveContextsRequest{Parent: colabParent(ctx, project),
			Query: &aiplatformpb.RagQuery{Query: &aiplatformpb.RagQuery_Text{Text: values["query"]}, RagRetrievalConfig: &aiplatformpb.RagRetrievalConfig{TopK: int32(k)}},
			DataSource: &aiplatformpb.RetrieveContextsRequest_VertexRagStore_{VertexRagStore: &aiplatformpb.RetrieveContextsRequest_VertexRagStore{
				RagResources: []*aiplatformpb.RetrieveContextsRequest_VertexRagStore_RagResource{{RagCorpus: name}}}}})
		if err != nil {
			return nil, err
		}
		l := &console.Listing{Columns: []string{"Rank", "Source", "Distance", "Text"}, NameColumn: "Rank", Noun: "contexts"}
		for i, x := range resp.GetContexts().GetContexts() {
			r := strconv.Itoa(i + 1)
			l.Items = append(l.Items, console.Resource{Name: r, Fields: map[string]string{"Rank": r, "Source": dashIfEmpty(x.GetSourceUri()),
				"Distance": strconv.FormatFloat(x.GetScore(), 'g', 4, 64), "Text": x.GetText()}})
		}
		l.Total = len(l.Items)
		return l, nil
	}
	return nil, fmt.Errorf("unknown action %q", action)
}

func (p ragCorporaProvider) Delete(ctx context.Context, project, name string) error {
	c, err := p.api.ragData(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	op, err := c.DeleteRagCorpus(ctx, &aiplatformpb.DeleteRagCorpusRequest{Name: colabParent(ctx, project) + "/ragCorpora/" + name, Force: true})
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}
