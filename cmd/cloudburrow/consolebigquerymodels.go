package main

// BigQuery ML models on a dataset's page (#1465): LINEAR_REG and binary
// LOGISTIC_REG models, which CREATE MODEL in the query editor's Read-write
// mode trains (the BQML rows of docs/compatibility.md). The dataset's page
// lists them (models.list); a model's page shows its type, features,
// label, training iterations, evaluation metrics and weights (models.get
// and ML.WEIGHTS); Edit model sets its description and friendly name
// (models.patch); Delete model drops it (models.delete), each through the
// official client against the forwarded REST port.
//
// A model's page is addressed [dataset, "models", model], as a routine's
// is [dataset, "routines", routine].

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
	bq "google.golang.org/api/bigquery/v2"
	"google.golang.org/api/iterator"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

const bigqueryModelsSegment = "models"

const (
	actDeleteModel = "deletemodel"
	actEditModel   = "editmodel"
	actExportModel = "exportmodel"
)

func modelPath(datasetID, modelID string) []string {
	return []string{datasetID, bigqueryModelsSegment, modelID}
}

func isModelPath(path []string) bool {
	return len(path) == 3 && path[1] == bigqueryModelsSegment
}

func deleteModelAction() console.Action {
	return console.Action{ID: actDeleteModel, Label: "Delete model", Destructive: true, Leaves: true}
}

// exportModelAction is the model page's Export model (#2210): Google's
// console exports a model to a Cloud Storage location it asks for, in the
// model's format ("Export models": TF SavedModel, or XGBoost Booster for
// boosted tree and random forest models), as bq extract -m does.
func exportModelAction() console.Action {
	return console.Action{ID: actExportModel, Label: "Export model", Fields: []console.Field{
		{Name: "uri", Label: "Cloud Storage location", Type: "text", Required: true, Pattern: "gs://.+",
			Help: "The folder the model is exported to, gs://bucket/path. The bucket must be in the dataset's location."},
	}}
}

// exportModelWait is how long Export model waits for its extract job
// before closing its dialog (#3126). Google's console submits the export
// and leaves it running: "To check on the progress of the job, in the
// Explorer pane, click Job history, and look for an EXTRACT type job"
// (https://docs.cloud.google.com/bigquery/docs/exporting-models, read
// 2026-12-17). A job that ends within the wait reports its error in the
// dialog; one still running goes on in Job history. Waiting for the job's
// end instead outlasted the minute the console gives an action whenever
// the first export built the TensorFlow converter (main run 50141835589:
// 47 s of build, then a TRANSFORM model's two SavedModels; the action
// failed "context deadline exceeded" and the dialog stayed open). It is
// well inside bigqueryJobTimeout, which is inside that minute.
var exportModelWait = 20 * time.Second

// exportModel exports a model to values["uri"] with an extract job
// (Model.ExtractorTo), in its type's format: it starts the job and waits
// at most exportModelWait for it.
func (p bigqueryProvider) exportModel(ctx context.Context, datasetID, modelID string, values map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, bigqueryJobTimeout)
	defer cancel()
	c, err := p.client(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	m := c.Dataset(datasetID).Model(modelID)
	md, err := m.Metadata(ctx)
	if err != nil {
		return bigqueryRefusal(err)
	}
	ref := bigquery.NewGCSReference(strings.TrimSpace(values["uri"]))
	ref.DestinationFormat = bigquery.TFSavedModel
	if strings.HasPrefix(md.Type, "BOOSTED_TREE_") || strings.HasPrefix(md.Type, "RANDOM_FOREST_") {
		ref.DestinationFormat = bigquery.XGBoostBooster
	}
	job, err := m.ExtractorTo(ref).Run(ctx)
	if err != nil {
		return bigqueryRefusal(err)
	}
	wait, stop := context.WithTimeout(ctx, exportModelWait)
	defer stop()
	st, err := job.Wait(wait)
	if err != nil {
		if wait.Err() != nil && ctx.Err() == nil {
			return nil // still running: it goes on, in Job history
		}
		return bigqueryRefusal(err)
	}
	return bigqueryRefusal(st.Err())
}

func editModelAction(md *bigquery.ModelMetadata) console.Action {
	return console.Action{ID: actEditModel, Label: "Edit model", Fields: []console.Field{
		{Name: "description", Label: "Description", Type: "text", Default: md.Description},
		{Name: "name", Label: "Friendly name", Type: "text", Default: md.Name},
	}}
}

// modelsSection lists a dataset's models, each opening its page.
func (p bigqueryProvider) modelsSection(ctx context.Context, ds *bigquery.Dataset) console.Section {
	out := console.Listing{Columns: []string{"Type", "Created"}, NameColumn: "Model", Noun: "models"}
	it := ds.Models(ctx)
	for {
		m, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			out.Unavailable = "listing models: " + bigqueryRefusal(err).Error()
			break
		}
		fields := map[string]string{"Type": "—", "Created": "—"}
		if md, err := m.Metadata(ctx); err == nil {
			fields["Type"] = orDash(md.Type)
			if md.Type == "" {
				fields["Type"] = "Remote" // #1760: a remote model has none
			}
			if !md.CreationTime.IsZero() {
				fields["Created"] = md.CreationTime.UTC().Format(time.RFC3339)
			}
		}
		out.Items = append(out.Items, console.Resource{
			Name: m.ModelID, Fields: fields,
			Opens:   modelPath(ds.DatasetID, m.ModelID),
			Actions: []console.Action{deleteModelAction()},
			ActsOn:  modelPath(ds.DatasetID, m.ModelID),
		})
		if len(out.Items) >= detailLimit {
			out.Note = truncatedNote(len(out.Items), "models")
			break
		}
	}
	sort.SliceStable(out.Items, func(i, j int) bool { return out.Items[i].Name < out.Items[j].Name })
	out.Total = len(out.Items)
	if out.Total == 0 && out.Unavailable == "" {
		out.Note = "This dataset has no models. CREATE MODEL ... OPTIONS(model_type='linear_reg' or 'logistic_reg') AS SELECT ... " +
			"in the query editor's Read-write mode trains one; CREATE MODEL ... REMOTE WITH CONNECTION `project.us.connection` OPTIONS(ENDPOINT = '...') " +
			"makes a remote model on the instance's local Vertex AI."
	}
	return console.Section{ID: "models", Label: "Models", Listing: out}
}

// modelDetail is a model's page.
func (p bigqueryProvider) modelDetail(ctx context.Context, datasetID, modelID string) (console.Detail, error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	trail := []console.Crumb{{Label: datasetID, Path: []string{datasetID}}, {Label: modelID}}
	c, err := p.client(ctx)
	if err != nil {
		return console.Detail{Unavailable: err.Error(), Trail: trail}, nil
	}
	defer c.Close()
	md, err := c.Dataset(datasetID).Model(modelID).Metadata(ctx)
	if err != nil {
		return console.Detail{Unavailable: "cannot read the model: " + bigqueryRefusal(err).Error(), Trail: trail}, nil
	}
	if md.Type == "ONNX" || md.Type == "XGBOOST" || md.Type == "TENSORFLOW_LITE" || md.Type == "TENSORFLOW" {
		return p.onnxModelDetail(md, datasetID, modelID, trail), nil
	}
	if md.Type == "" {
		// A remote model has no model type (#1760).
		if d, ok := p.remoteModelDetail(ctx, md, datasetID, modelID, trail); ok {
			return d, nil
		}
	}
	feats := console.Listing{Columns: []string{"Type", "Weight"}, NameColumn: "Feature", Noun: "features"}
	cols, _ := md.RawFeatureColumns()
	weights := map[string]string{}
	q := c.Query(fmt.Sprintf("SELECT processed_input, weight, ARRAY_LENGTH(category_weights) AS n FROM ML.WEIGHTS(MODEL `%s.%s.%s`)",
		p.project, datasetID, modelID))
	if it, err := q.Read(ctx); err == nil {
		for {
			var row struct {
				Input  string               `bigquery:"processed_input"`
				Weight bigquery.NullFloat64 `bigquery:"weight"`
				N      int64                `bigquery:"n"`
			}
			if err := it.Next(&row); err != nil {
				break
			}
			if row.Weight.Valid {
				weights[row.Input] = strconv.FormatFloat(row.Weight.Float64, 'g', 8, 64)
			} else {
				weights[row.Input] = fmt.Sprintf("%d category weights", row.N)
			}
		}
	}
	for _, f := range cols {
		feats.Items = append(feats.Items, console.Resource{Name: f.Name, Fields: map[string]string{
			"Type": orDash(sqlType(f.Type)), "Weight": orDash(weights[f.Name])}})
	}
	if w, ok := weights["__INTERCEPT__"]; ok {
		feats.Items = append(feats.Items, console.Resource{Name: "__INTERCEPT__", Fields: map[string]string{"Type": "—", "Weight": w}})
	}
	feats.Total = len(feats.Items)

	iters := console.Listing{Columns: []string{"Loss", "Eval loss", "Learn rate", "Duration (ms)"}, NameColumn: "Iteration", Noun: "iterations"}
	var metrics []console.Property
	props := []console.Property{
		{Label: "Model ID", Value: p.project + "." + datasetID + "." + modelID},
		{Label: "Type", Value: orDash(md.Type)},
		{Label: "Location", Value: orDash(md.Location)},
	}
	if labels, _ := md.RawLabelColumns(); len(labels) > 0 {
		props = append(props, console.Property{Label: "Label column", Value: labels[0].Name + " " + sqlType(labels[0].Type)})
	}
	if runs := md.RawTrainingRuns(); len(runs) > 0 {
		run := runs[0]
		for _, r := range run.Results {
			if r.ArimaResult != nil {
				// An ARIMA_PLUS model has no iterations (#1504).
				continue
			}
			iters.Items = append(iters.Items, console.Resource{Name: fmt.Sprint(r.Index), Fields: map[string]string{
				"Loss": strconv.FormatFloat(r.TrainingLoss, 'g', 8, 64), "Eval loss": evalLoss(r.EvalLoss),
				"Learn rate": strconv.FormatFloat(r.LearnRate, 'g', 6, 64), "Duration (ms)": fmt.Sprint(r.DurationMs)}})
		}
		if o := run.TrainingOptions; o != nil {
			props = append(props,
				console.Property{Label: "Optimization", Value: orDash(o.OptimizationStrategy)},
				console.Property{Label: "Data split", Value: orDash(o.DataSplitMethod)},
				console.Property{Label: "L1 / L2", Value: fmt.Sprintf("%g / %g", o.L1Regularization, o.L2Regularization)})
			if o.CategoryEncodingMethod != "" {
				// A boosted tree's (#1595): LABEL_ENCODING by default.
				props = append(props, console.Property{Label: "Category encoding", Value: o.CategoryEncodingMethod})
			}
		}
		if em := run.EvaluationMetrics; em != nil {
			f := func(l string, v float64) {
				metrics = append(metrics, console.Property{Label: l, Value: strconv.FormatFloat(v, 'g', 8, 64)})
			}
			if rm := em.RegressionMetrics; rm != nil {
				f("Mean absolute error", rm.MeanAbsoluteError)
				f("Mean squared error", rm.MeanSquaredError)
				f("Median absolute error", rm.MedianAbsoluteError)
				f("R²", rm.RSquared)
			}
			agg := func(a *bq.AggregateClassificationMetrics) {
				f("Precision", a.Precision)
				f("Recall", a.Recall)
				f("Accuracy", a.Accuracy)
				f("F1", a.F1Score)
				f("Log loss", a.LogLoss)
				f("ROC AUC", a.RocAuc)
			}
			if mm := em.MultiClassClassificationMetrics; mm != nil && mm.AggregateClassificationMetrics != nil {
				agg(mm.AggregateClassificationMetrics)
			}
			if cm := em.ClusteringMetrics; cm != nil {
				f("Davies-Bouldin index", cm.DaviesBouldinIndex)
				f("Mean squared distance", cm.MeanSquaredDistance)
			}
			if rk := em.RankingMetrics; rk != nil {
				// An IMPLICIT matrix factorization's (#1766).
				f("Mean average precision", rk.MeanAveragePrecision)
				f("Mean squared error", rk.MeanSquaredError)
				f("Normalized discounted cumulative gain", rk.NormalizedDiscountedCumulativeGain)
				f("Average rank", rk.AverageRank)
			}
			if dm := em.DimensionalityReductionMetrics; dm != nil {
				f("Total explained variance ratio", dm.TotalExplainedVarianceRatio)
			}
			if bm := em.BinaryClassificationMetrics; bm != nil && bm.AggregateClassificationMetrics != nil {
				a := bm.AggregateClassificationMetrics
				f("Precision", a.Precision)
				f("Recall", a.Recall)
				f("Accuracy", a.Accuracy)
				f("F1", a.F1Score)
				f("Log loss", a.LogLoss)
				f("ROC AUC", a.RocAuc)
			}
		}
	}
	iters.Total = len(iters.Items)
	if md.Description != "" {
		props = append(props, console.Property{Label: "Description", Value: md.Description})
	}
	if md.Name != "" {
		props = append(props, console.Property{Label: "Friendly name", Value: md.Name})
	}
	if len(md.Labels) > 0 {
		props = append(props, console.Property{Label: "Labels", Value: formatLabels(md.Labels)})
	}
	if !md.CreationTime.IsZero() {
		props = append(props, console.Property{Label: "Created", Value: md.CreationTime.UTC().Format(time.RFC3339)})
	}
	groups := []console.PropertyGroup{{Heading: "Model", Properties: props}}
	if len(metrics) > 0 {
		groups = append(groups, console.PropertyGroup{Heading: "Evaluation", Properties: metrics})
	}
	return console.Detail{
		Trail: trail,
		Summary: []console.Property{
			{Label: "Dataset", Value: datasetID},
			{Label: "Type", Value: orDash(md.Type)},
			{Label: "Features", Value: fmt.Sprint(len(cols))},
		},
		Sections: append(append([]console.Section{{ID: "features", Label: "Features", Listing: feats}},
			p.modelResultSections(ctx, c, md.Type, datasetID, modelID)...),
			console.Section{ID: "training", Label: "Training", Listing: iters},
			console.Section{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: groups}),
	}, nil
}

// onnxModelDetail is an imported ONNX, XGBoost, TensorFlow Lite or TensorFlow model's page (#1711, #1755, #1775): its inputs and
// outputs, which models.get reports as featureColumns and labelColumns,
// and the Cloud Storage URI it was imported from. It has no training,
// weights or evaluation: BigQuery imports the model as it is.
func (p bigqueryProvider) onnxModelDetail(md *bigquery.ModelMetadata, datasetID, modelID string, trail []console.Crumb) console.Detail {
	ports := func(cols []*bigquery.StandardSQLField, name, noun string) console.Listing {
		l := console.Listing{Columns: []string{"Type"}, NameColumn: name, Noun: noun}
		for _, f := range cols {
			l.Items = append(l.Items, console.Resource{Name: f.Name, Fields: map[string]string{"Type": orDash(sqlType(f.Type))}})
		}
		l.Total = len(l.Items)
		return l
	}
	in, _ := md.RawFeatureColumns()
	out, _ := md.RawLabelColumns()
	props := []console.Property{
		{Label: "Model ID", Value: p.project + "." + datasetID + "." + modelID},
		{Label: "Type", Value: md.Type},
		{Label: "Location", Value: orDash(md.Location)},
	}
	if runs := md.RawTrainingRuns(); len(runs) > 0 && runs[0].TrainingOptions != nil && runs[0].TrainingOptions.ModelUri != "" {
		props = append(props, console.Property{Label: "Imported from", Value: runs[0].TrainingOptions.ModelUri})
	}
	if md.Description != "" {
		props = append(props, console.Property{Label: "Description", Value: md.Description})
	}
	if md.Name != "" {
		props = append(props, console.Property{Label: "Friendly name", Value: md.Name})
	}
	if len(md.Labels) > 0 {
		props = append(props, console.Property{Label: "Labels", Value: formatLabels(md.Labels)})
	}
	if !md.CreationTime.IsZero() {
		props = append(props, console.Property{Label: "Created", Value: md.CreationTime.UTC().Format(time.RFC3339)})
	}
	return console.Detail{
		Trail: trail,
		Summary: []console.Property{
			{Label: "Dataset", Value: datasetID},
			{Label: "Type", Value: md.Type},
			{Label: "Inputs", Value: fmt.Sprint(len(in))},
			{Label: "Outputs", Value: fmt.Sprint(len(out))},
		},
		Sections: []console.Section{
			{ID: "inputs", Label: "Inputs", Listing: ports(in, "Input", "inputs")},
			{ID: "outputs", Label: "Outputs", Listing: ports(out, "Output", "outputs")},
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Model", Properties: props}}},
		},
	}
}

// remoteModelDetail is a remote model's page (#1760): its endpoint and
// connection, as models.get's remoteModelInfo reads them, and the
// function that runs it. ok is false when the model is not remote.
func (p bigqueryProvider) remoteModelDetail(ctx context.Context, md *bigquery.ModelMetadata, datasetID, modelID string, trail []console.Crumb) (console.Detail, bool) {
	svc, err := p.service(ctx)
	if err != nil {
		return console.Detail{}, false
	}
	m, err := svc.Models.Get(p.project, datasetID, modelID).Context(ctx).Do()
	if err != nil || m.RemoteModelInfo == nil {
		return console.Detail{}, false
	}
	ri := m.RemoteModelInfo
	fn := "ML.GENERATE_TEXT(MODEL `" + datasetID + "." + modelID + "`, (SELECT 'Hello' AS prompt), STRUCT(TRUE AS flatten_json_output))"
	if strings.Contains(strings.ToLower(ri.Endpoint), "embedding") {
		fn = "ML.GENERATE_EMBEDDING(MODEL `" + datasetID + "." + modelID + "`, (SELECT 'Hello' AS content))"
	}
	// A model over a Cloud AI service names its service type, not an
	// endpoint (#1773): a Vision model runs ML.ANNOTATE_IMAGE over an
	// object table, a Speech-to-Text model ML.TRANSCRIBE, and a Translation
	// model ML.TRANSLATE and a Natural Language model ML.UNDERSTAND_TEXT
	// over a text_content column (#1799).
	target := console.Property{Label: "Endpoint", Value: ri.Endpoint}
	if ri.RemoteServiceType != "" {
		target = console.Property{Label: "Remote service type", Value: ri.RemoteServiceType}
		fn = "ML.ANNOTATE_IMAGE(MODEL `" + datasetID + "." + modelID + "`, TABLE `" + datasetID + ".OBJECT_TABLE`, STRUCT(['TEXT_DETECTION'] AS vision_features))"
		if ri.RemoteServiceType == "CLOUD_AI_SPEECH_TO_TEXT_V2" { // #1799
			fn = "ML.TRANSCRIBE(MODEL `" + datasetID + "." + modelID + "`, TABLE `" + datasetID + ".OBJECT_TABLE`, " +
				`recognition_config => (JSON '{"model": "chirp", "language_codes": ["en-US"], "auto_decoding_config": {}}'))`
		}
		if ri.RemoteServiceType == "CLOUD_AI_TRANSLATE_V3" { // #1799
			fn = "ML.TRANSLATE(MODEL `" + datasetID + "." + modelID + "`, (SELECT comment AS text_content FROM `" + datasetID + ".TABLE`), " +
				"STRUCT('TRANSLATE_TEXT' AS translate_mode, 'en' AS target_language_code))"
		}
		if ri.RemoteServiceType == "CLOUD_AI_NATURAL_LANGUAGE_V1" { // #1799
			fn = "ML.UNDERSTAND_TEXT(MODEL `" + datasetID + "." + modelID + "`, (SELECT comment AS text_content FROM `" + datasetID + ".TABLE`), " +
				"STRUCT('ANALYZE_SENTIMENT' AS nlu_option))"
		}
	}
	props := []console.Property{
		{Label: "Model ID", Value: p.project + "." + datasetID + "." + modelID},
		{Label: "Type", Value: "Remote model"},
		target,
		{Label: "Connection", Value: ri.Connection},
		{Label: "Location", Value: orDash(md.Location)},
		{Label: "Runs on", Value: "the instance's local Vertex AI endpoint; never Google's"},
		{Label: "Try it", Value: "SELECT * FROM " + fn},
	}
	if md.Description != "" {
		props = append(props, console.Property{Label: "Description", Value: md.Description})
	}
	if md.Name != "" {
		props = append(props, console.Property{Label: "Friendly name", Value: md.Name})
	}
	if !md.CreationTime.IsZero() {
		props = append(props, console.Property{Label: "Created", Value: md.CreationTime.UTC().Format(time.RFC3339)})
	}
	return console.Detail{
		Trail:   trail,
		Summary: []console.Property{{Label: "Dataset", Value: datasetID}, {Label: "Type", Value: "Remote"}, target},
		Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Model", Properties: props}}},
		},
	}, true
}

// modelResultSections are a model's centroids (KMEANS, ML.CENTROIDS),
// confusion matrix (LOGISTIC_REG, ML.CONFUSION_MATRIX) or principal
// components (PCA, ML.PRINCIPAL_COMPONENT_INFO and
// ML.PRINCIPAL_COMPONENTS), each where the model has them (#1481), or
// recommendations and factors (MATRIX_FACTORIZATION, #1504), or feature
// importance (BOOSTED_TREE_*, #1504), or forecasts and candidate models
// (ARIMA_PLUS, ML.FORECAST and ML.ARIMA_EVALUATE, #1504).
func (p bigqueryProvider) modelResultSections(ctx context.Context, c *bigquery.Client, typ, datasetID, modelID string) []console.Section {
	out := p.modelTypeSections(ctx, c, typ, datasetID, modelID)
	switch typ {
	case "LINEAR_REGRESSION", "LOGISTIC_REGRESSION", "BOOSTED_TREE_REGRESSOR", "BOOSTED_TREE_CLASSIFIER", "RANDOM_FOREST_REGRESSOR", "RANDOM_FOREST_CLASSIFIER":
	default:
		return out
	}
	// Each feature's global attribution (ML.GLOBAL_EXPLAIN, #1504), for a
	// model trained with enable_global_explain; the front refuses it
	// otherwise, and the section is left out.
	it, err := c.Query(fmt.Sprintf("SELECT feature, attribution FROM ML.GLOBAL_EXPLAIN(MODEL `%s.%s.%s`)", p.project, datasetID, modelID)).Read(ctx)
	if err != nil {
		return out
	}
	l := console.Listing{Columns: []string{"Attribution"}, NameColumn: "Feature", Noun: "features"}
	for {
		var row []bigquery.Value
		if it.Next(&row) != nil {
			break
		}
		v, _ := row[1].(float64)
		l.Items = append(l.Items, console.Resource{Name: fmt.Sprint(row[0]), Fields: map[string]string{"Attribution": strconv.FormatFloat(v, 'g', 8, 64)}})
	}
	if len(l.Items) == 0 {
		return out
	}
	l.Total = len(l.Items)
	return append(out, console.Section{ID: "explain", Label: "Global explanation", Listing: l})
}

// modelTypeSections are modelResultSections' sections of a model type.
func (p bigqueryProvider) modelTypeSections(ctx context.Context, c *bigquery.Client, typ, datasetID, modelID string) []console.Section {
	model := fmt.Sprintf("MODEL `%s.%s.%s`", p.project, datasetID, modelID)
	read := func(sql string) (bigquery.Schema, [][]bigquery.Value) {
		it, err := c.Query(sql).Read(ctx)
		if err != nil {
			return nil, nil
		}
		var rows [][]bigquery.Value
		for {
			var row []bigquery.Value
			if err := it.Next(&row); err != nil {
				break
			}
			rows = append(rows, row)
		}
		return it.Schema, rows
	}
	num := func(v bigquery.Value) string {
		if f, ok := v.(float64); ok {
			return strconv.FormatFloat(f, 'g', 8, 64)
		}
		if v == nil {
			return "—"
		}
		return fmt.Sprint(v)
	}
	cats := func(v bigquery.Value) string {
		var parts []string
		arr, _ := v.([]bigquery.Value)
		for _, e := range arr {
			if st, ok := e.([]bigquery.Value); ok && len(st) == 2 {
				cat := "NULL"
				if st[0] != nil {
					cat = fmt.Sprint(st[0])
				}
				parts = append(parts, cat+"="+num(st[1]))
			}
		}
		return strings.Join(parts, ", ")
	}
	switch typ {
	case "KMEANS":
		_, rows := read("SELECT centroid_id, feature, numerical_value, categorical_value FROM ML.CENTROIDS(" + model + ") ORDER BY centroid_id, feature")
		if len(rows) == 0 {
			return nil
		}
		l := console.Listing{Columns: []string{"Feature", "Value"}, NameColumn: "Centroid", Noun: "centroid features"}
		for _, r := range rows {
			v := num(r[2])
			if r[2] == nil {
				v = orDash(cats(r[3]))
			}
			l.Items = append(l.Items, console.Resource{Name: fmt.Sprint(r[0]), Fields: map[string]string{"Feature": fmt.Sprint(r[1]), "Value": v}})
		}
		l.Total = len(l.Items)
		return []console.Section{{ID: "centroids", Label: "Centroids", Listing: l}}
	case "LOGISTIC_REGRESSION":
		schema, rows := read("SELECT * FROM ML.CONFUSION_MATRIX(" + model + ") ORDER BY expected_label")
		if len(rows) == 0 || len(schema) < 2 {
			return nil
		}
		l := console.Listing{NameColumn: "Expected label", Noun: "labels"}
		for _, fs := range schema[1:] {
			l.Columns = append(l.Columns, "Predicted "+fs.Name)
		}
		for _, r := range rows {
			fields := map[string]string{}
			for i, fs := range schema[1:] {
				fields["Predicted "+fs.Name] = fmt.Sprint(r[i+1])
			}
			l.Items = append(l.Items, console.Resource{Name: fmt.Sprint(r[0]), Fields: fields})
		}
		l.Total = len(l.Items)
		return []console.Section{{ID: "confusion", Label: "Confusion matrix", Listing: l}}
	case "PCA":
		_, info := read("SELECT principal_component_id, eigenvalue, explained_variance_ratio, cumulative_explained_variance_ratio " +
			"FROM ML.PRINCIPAL_COMPONENT_INFO(" + model + ") ORDER BY principal_component_id")
		if len(info) == 0 {
			return nil
		}
		_, comps := read("SELECT principal_component_id, feature, numerical_value FROM ML.PRINCIPAL_COMPONENTS(" + model + ") ORDER BY principal_component_id, feature")
		load := map[string][]string{}
		for _, r := range comps {
			id := fmt.Sprint(r[0])
			load[id] = append(load[id], fmt.Sprint(r[1])+"="+num(r[2]))
		}
		l := console.Listing{Columns: []string{"Eigenvalue", "Explained variance", "Cumulative", "Loadings"}, NameColumn: "Component", Noun: "components"}
		for _, r := range info {
			id := fmt.Sprint(r[0])
			l.Items = append(l.Items, console.Resource{Name: id, Fields: map[string]string{"Eigenvalue": num(r[1]), "Explained variance": num(r[2]),
				"Cumulative": num(r[3]), "Loadings": orDash(strings.Join(load[id], ", "))}})
		}
		l.Total = len(l.Items)
		return []console.Section{{ID: "components", Label: "Components", Listing: l}}
	case "BOOSTED_TREE_REGRESSOR", "BOOSTED_TREE_CLASSIFIER", "RANDOM_FOREST_REGRESSOR", "RANDOM_FOREST_CLASSIFIER":
		// Each feature's importance (ML.FEATURE_IMPORTANCE, #1504).
		_, rows := read("SELECT feature, importance_weight, importance_gain, importance_cover FROM ML.FEATURE_IMPORTANCE(" + model + ") ORDER BY feature")
		if len(rows) == 0 {
			return nil
		}
		l := console.Listing{Columns: []string{"Splits", "Mean gain", "Mean cover"}, NameColumn: "Feature", Noun: "features"}
		for _, r := range rows {
			l.Items = append(l.Items, console.Resource{Name: fmt.Sprint(r[0]), Fields: map[string]string{"Splits": fmt.Sprint(r[1]),
				"Mean gain": num(r[2]), "Mean cover": num(r[3])}})
		}
		l.Total = len(l.Items)
		return []console.Section{{ID: "importance", Label: "Feature importance", Listing: l}}
	case "ARIMA_PLUS", "ARIMA_PLUS_XREG":
		var out []console.Section
		if typ == "ARIMA_PLUS_XREG" {
			// Its regression's weights (ML.ARIMA_COEFFICIENTS, #1766); its
			// ML.FORECAST needs the future features, so the page shows
			// none.
			_, co := read("SELECT DISTINCT processed_input, weight, ARRAY_TO_STRING(ARRAY(SELECT FORMAT('%s=%g', category, weight) FROM " +
				"UNNEST(category_weights) ORDER BY category), ', ') FROM ML.ARIMA_COEFFICIENTS(" + model + ") ORDER BY processed_input")
			if len(co) > 0 {
				l := console.Listing{Columns: []string{"Weight", "Category weights"}, NameColumn: "Regressor", Noun: "regressors"}
				for _, r := range co {
					l.Items = append(l.Items, console.Resource{Name: fmt.Sprint(r[0]), Fields: map[string]string{"Weight": num(r[1]), "Category weights": orDash(fmt.Sprint(r[2]))}})
				}
				l.Total = len(l.Items)
				out = append(out, console.Section{ID: "regressors", Label: "Regressors", Listing: l})
			}
		}
		schema, fc := read("SELECT * FROM ML.FORECAST(" + model + ") ORDER BY 1, 2 LIMIT 100")
		if len(fc) > 0 {
			// The series ID, when there is one, comes before
			// forecast_timestamp.
			off := 0
			if len(schema) > 0 && schema[0].Name != "forecast_timestamp" {
				off = 1
			}
			cols := []string{"Forecast", "Standard error", "Interval"}
			if off == 1 {
				cols = append([]string{"Series"}, cols...)
			}
			l := console.Listing{Columns: cols, NameColumn: "Time", Noun: "forecasts"}
			for _, r := range fc {
				name := fmt.Sprint(r[off])
				if tm, ok := r[off].(time.Time); ok {
					name = tm.UTC().Format(time.RFC3339)
				}
				fields := map[string]string{"Forecast": num(r[off+1]), "Standard error": num(r[off+2]),
					"Interval": num(r[off+4]) + " – " + num(r[off+5])}
				if off == 1 {
					fields["Series"] = fmt.Sprint(r[0])
				}
				l.Items = append(l.Items, console.Resource{Name: name, Fields: fields})
			}
			l.Total = len(l.Items)
			out = append(out, console.Section{ID: "forecast", Label: "Forecast", Listing: l})
		}
		_, ev := read("SELECT FORMAT('ARIMA(%d, %d, %d)%s', non_seasonal_p, non_seasonal_d, non_seasonal_q, IF(has_drift, ' with drift', '')), " +
			"log_likelihood, AIC, variance, ARRAY_TO_STRING(seasonal_periods, ', '), has_spikes_and_dips, has_step_changes, has_holiday_effect " +
			"FROM ML.ARIMA_EVALUATE(" + model + ") WHERE error_message IS NULL")
		if len(ev) > 0 {
			// The pipeline's stages too: the seasonal periods found, and
			// whether spikes and dips, step changes (#1518) or a custom
			// holiday's effect (#1776) were.
			l := console.Listing{Columns: []string{"Log likelihood", "AIC", "Variance", "Seasonal periods", "Spikes and dips", "Step changes", "Holiday effect"},
				NameColumn: "Model", Noun: "candidate models"}
			for _, r := range ev {
				f := map[string]string{"Log likelihood": num(r[1]), "AIC": num(r[2]), "Variance": num(r[3])}
				if len(r) >= 7 {
					f["Seasonal periods"], f["Spikes and dips"], f["Step changes"] = fmt.Sprint(r[4]), fmt.Sprint(r[5]), fmt.Sprint(r[6])
				}
				if len(r) >= 8 {
					f["Holiday effect"] = fmt.Sprint(r[7])
				}
				l.Items = append(l.Items, console.Resource{Name: fmt.Sprint(r[0]), Fields: f})
			}
			l.Total = len(l.Items)
			out = append(out, console.Section{ID: "candidates", Label: "Candidate models", Listing: l})
		}
		// The holidays it was trained with, custom and holiday_region's
		// (ML.HOLIDAY_INFO, #1776).
		_, hol := read("SELECT holiday_name, region, CAST(primary_date AS STRING), preholiday_days, postholiday_days FROM ML.HOLIDAY_INFO(" + model +
			") ORDER BY holiday_name, primary_date LIMIT 500")
		if len(hol) > 0 {
			l := console.Listing{Columns: []string{"Region", "Primary date", "Days before", "Days after"}, NameColumn: "Holiday", Noun: "holidays"}
			for _, r := range hol {
				l.Items = append(l.Items, console.Resource{Name: fmt.Sprint(r[0]), Fields: map[string]string{"Region": fmt.Sprint(r[1]),
					"Primary date": fmt.Sprint(r[2]), "Days before": fmt.Sprint(r[3]), "Days after": fmt.Sprint(r[4])}})
			}
			l.Total = len(l.Items)
			out = append(out, console.Section{ID: "holidays", Label: "Holidays", Listing: l})
		}
		return out
	case "MATRIX_FACTORIZATION":
		// The highest predicted ratings (ML.RECOMMEND), and each user's
		// and item's intercept and factor weights (ML.WEIGHTS) (#1504).
		schema, recs := read("SELECT * FROM ML.RECOMMEND(" + model + ") ORDER BY 1 DESC LIMIT 50")
		_, ws := read("SELECT processed_input, feature, intercept, ARRAY(SELECT weight FROM UNNEST(factor_weights) ORDER BY factor) FROM ML.WEIGHTS(" +
			model + ") ORDER BY processed_input DESC, feature")
		var out []console.Section
		if len(recs) > 0 && len(schema) >= 3 {
			l := console.Listing{Columns: []string{schema[1].Name, schema[2].Name}, NameColumn: schema[0].Name, Noun: "recommendations"}
			for _, r := range recs {
				l.Items = append(l.Items, console.Resource{Name: num(r[0]), Fields: map[string]string{schema[1].Name: fmt.Sprint(r[1]), schema[2].Name: fmt.Sprint(r[2])}})
			}
			l.Total = len(l.Items)
			out = append(out, console.Section{ID: "recommendations", Label: "Recommendations", Listing: l})
		}
		if len(ws) > 0 {
			l := console.Listing{Columns: []string{"Column", "Intercept", "Factor weights"}, NameColumn: "Feature", Noun: "users and items"}
			for _, r := range ws {
				var f []string
				arr, _ := r[3].([]bigquery.Value)
				for _, v := range arr {
					f = append(f, num(v))
				}
				l.Items = append(l.Items, console.Resource{Name: fmt.Sprint(r[1]), Fields: map[string]string{"Column": fmt.Sprint(r[0]),
					"Intercept": num(r[2]), "Factor weights": orDash(strings.Join(f, ", "))}})
			}
			l.Total = len(l.Items)
			out = append(out, console.Section{ID: "factors", Label: "Factors", Listing: l})
		}
		return out
	}
	return nil
}

func evalLoss(v float64) string {
	if v == 0 {
		return "—"
	}
	return strconv.FormatFloat(v, 'g', 8, 64)
}

// modelMetadata reads a model with models.get.
func (p bigqueryProvider) modelMetadata(ctx context.Context, datasetID, modelID string) (*bigquery.ModelMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	c, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.Dataset(datasetID).Model(modelID).Metadata(ctx)
}

// editModel sets a model's description and friendly name (models.patch).
func (p bigqueryProvider) editModel(ctx context.Context, datasetID, modelID string, values map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	c, err := p.client(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Dataset(datasetID).Model(modelID).Update(ctx, bigquery.ModelMetadataToUpdate{
		Description: strings.TrimSpace(values["description"]), Name: strings.TrimSpace(values["name"])}, "")
	return bigqueryRefusal(err)
}

// deleteModel drops a model (models.delete).
func (p bigqueryProvider) deleteModel(ctx context.Context, datasetID, modelID string) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	c, err := p.client(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	return bigqueryRefusal(c.Dataset(datasetID).Model(modelID).Delete(ctx))
}
