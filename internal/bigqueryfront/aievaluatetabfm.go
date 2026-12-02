package bigqueryfront

import (
	"encoding/json"
	"fmt"

	"math/rand"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// AI.EVALUATE's TabFM form (#2295), the Preview form of
// https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/bigqueryml-syntax-ai-evaluate
// (read 2026-12-01):
//
//	AI.EVALUATE({TABLE training | (training_query)},
//	  {TABLE prediction | (prediction_query)}, label_col => 'LABEL_COL'
//	  [, n_ensembles => 4])
//
// TabFM reads the training rows in context and predicts the prediction
// rows' labels; AI.EVALUATE compares them with those rows' own labels.
// Every training column but the label is a feature; features and label are
// STRING, BOOL, INT64, FLOAT64, NUMERIC or BIGNUMERIC; the prediction data
// has every feature with the same type (and may have more columns); a
// STRING or BOOL label is classification (at most 10 classes), a numeric
// one regression. n_ensembles is 1 to 32, 4 when not given. At most 128
// features, and up to 80,000 sampled training rows. A training input with
// a column named label needs no label_col, as the page says ("a column
// named label or the column that you specify").
//
// The answer is one row: regression's mean_absolute_error,
// mean_squared_error, mean_squared_log_error, median_absolute_error,
// r2_score and explained_variance (ML.EVALUATE's, modeltrain.go's
// regressionMetrics), or classification's precision, recall, accuracy
// and f1_score, precision, recall and f1 macro-averaged over the classes
// of the labels and the predictions.
//
// TabFM's checkpoints are published under the TabFM Non-Commercial License
// v1.0, which only the end user may accept (aiforecast3.go's gatedReady):
// until they do the form is 501, naming the licence and the opt-in, and
// nothing is read or run. The instance's broker serves TabFM 1.1.0 (or
// 1.0.0: CLOUDBURROW_TABFM_VERSION); which one BigQuery runs is not
// documented.
//
// UNVERIFIED (re-read 2026-12-01; no Google project was run, and the real checkpoints never
// were): the metrics' values; which checkpoint BigQuery runs; training
// rows with a NULL label being left out, and prediction rows with one
// being predicted but left out of the metrics; how the 80,000 rows are
// sampled (here a fixed-seed sample without replacement); the refusals'
// words; a class seen in no prediction scoring precision 0.

// TabFM's limits in AI.EVALUATE.
const (
	tabfmMaxFeatures  = 128
	tabfmMaxClasses   = 10
	tabfmMaxTrainRows = 80000
	tabfmMaxEnsembles = 32
)

// aiEvaluateTabFM is AI.EVALUATE's TabFM form.
func (f front) aiEvaluateTabFM(r *http.Request, q queryOptions, a *tfArgs, ctes []string) (string, int, string) {
	c := a.c
	if len(c.inputs) != 2 {
		return "", 400, "AI.EVALUATE takes the training data and the prediction data: TABLE table_name or a query in parentheses"
	}
	for _, n := range []string{"data_col", "timestamp_col", "model", "id_cols", "horizon", "context_window"} {
		if a.has(n) {
			return "", 400, "AI.EVALUATE's TabFM form (label_col, n_ensembles) takes no " + n + " argument; that is its TimesFM form's"
		}
	}
	label := "label"
	if a.has("label_col") {
		label = a.str("label_col", true)
	}
	k := a.integer("n_ensembles", 4)
	if a.msg != "" {
		return "", 400, a.msg
	}
	if k < 1 || k > tabfmMaxEnsembles {
		return "", 400, fmt.Sprintf("Invalid n_ensembles %d of AI.EVALUATE: it must be from 1 to 32", k)
	}
	if code, msg := f.gatedReady(r, gatedTabFM, "AI.EVALUATE with TabFM (label_col)"); code != 0 {
		return "", code, msg
	}
	tcols, trows, code, msg := f.queryAllRows(r, q, withCTEs(ctes, c.inputs[0]))
	if code != 0 {
		return "", code, msg
	}
	pcols, prows, code, msg := f.queryAllRows(r, q, withCTEs(ctes, c.inputs[1]))
	if code != 0 {
		return "", code, msg
	}
	li := -1
	for i, col := range tcols {
		if strings.EqualFold(col.Name, label) {
			li = i
		}
	}
	if li < 0 {
		if !a.has("label_col") {
			return "", 400, "AI.EVALUATE: the training data has no column named label; name its label column with label_col"
		}
		return "", 400, fmt.Sprintf("AI.EVALUATE: the label_col '%s' is not a column of the training data", label)
	}
	typeOf := func(col mlColumn) string {
		if strings.Contains(strings.ToUpper(col.Type), "<") || strings.EqualFold(col.Type, "RECORD") || strings.EqualFold(col.Type, "STRUCT") {
			return ""
		}
		return mlTypeOf(col.Type)
	}
	labelType := typeOf(tcols[li])
	task := ""
	switch labelType {
	case "STRING", "BOOL":
		task = "classification"
	case "INT64", "FLOAT64", "NUMERIC", "BIGNUMERIC":
		task = "regression"
	default:
		return "", 400, fmt.Sprintf("AI.EVALUATE: the label column %s must be of type STRING, BOOL, INT64, FLOAT64, NUMERIC or BIGNUMERIC, not %s", tcols[li].Name, tcols[li].Type)
	}
	var feats, types []string
	var fi []int
	for i, col := range tcols {
		if i == li {
			continue
		}
		t := typeOf(col)
		if t == "" {
			return "", 400, fmt.Sprintf("AI.EVALUATE: the feature column %s must be of type STRING, BOOL, INT64, FLOAT64, NUMERIC or BIGNUMERIC, not %s", col.Name, col.Type)
		}
		feats, types, fi = append(feats, col.Name), append(types, t), append(fi, i)
	}
	if len(feats) == 0 {
		return "", 400, "AI.EVALUATE: the training data has no feature column beside its label"
	}
	if len(feats) > tabfmMaxFeatures {
		return "", 400, fmt.Sprintf("AI.EVALUATE: the training data has %d feature columns; TabFM takes at most 128", len(feats))
	}
	// The prediction data: every feature, of the same type, and the label.
	pidx := map[string]int{}
	for i, col := range pcols {
		pidx[strings.ToLower(col.Name)] = i
	}
	pf := make([]int, len(feats))
	for j, n := range feats {
		i, ok := pidx[strings.ToLower(n)]
		if !ok {
			return "", 400, fmt.Sprintf("AI.EVALUATE: the prediction data has no feature column %s, which the training data has", n)
		}
		if typeOf(pcols[i]) != types[j] {
			return "", 400, fmt.Sprintf("AI.EVALUATE: the prediction data's column %s is %s; the training data's is %s", n, pcols[i].Type, tcols[fi[j]].Type)
		}
		pf[j] = i
	}
	pl, ok := pidx[strings.ToLower(tcols[li].Name)]
	if !ok {
		return "", 400, fmt.Sprintf("AI.EVALUATE: the prediction data has no label column %s to evaluate the predictions against", tcols[li].Name)
	}
	if typeOf(pcols[pl]) != labelType {
		return "", 400, fmt.Sprintf("AI.EVALUATE: the prediction data's label column %s is %s; the training data's is %s", tcols[li].Name, pcols[pl].Type, tcols[li].Type)
	}
	value := func(v *string, t string) (any, bool) {
		if v == nil {
			return nil, true
		}
		switch t {
		case "STRING":
			return *v, true
		case "BOOL":
			return strings.ToLower(*v), true
		}
		x, err := strconv.ParseFloat(*v, 64)
		return x, err == nil
	}
	featureRow := func(row []*string, idx []int) ([]any, bool) {
		out := make([]any, len(idx))
		for j, i := range idx {
			v, ok := value(row[i], types[j])
			if !ok {
				return nil, false
			}
			out[j] = v
		}
		return out, true
	}
	// Training rows with a label, at most 80,000 of them, sampled.
	var keep []int
	for i, row := range trows {
		if row[li] != nil {
			keep = append(keep, i)
		}
	}
	if len(keep) == 0 {
		return "", 400, "AI.EVALUATE: the training data has no row with a label"
	}
	if len(keep) > tabfmMaxTrainRows {
		rng := rand.New(rand.NewSource(1))
		rng.Shuffle(len(keep), func(a, b int) { keep[a], keep[b] = keep[b], keep[a] })
		keep = keep[:tabfmMaxTrainRows]
		sort.Ints(keep)
	}
	req := tabfmRequest{Task: task, Columns: feats, Types: types, NEstimators: int(k)}
	classes := map[string]bool{}
	for _, i := range keep {
		x, ok := featureRow(trows[i], fi)
		y, ok2 := value(trows[i][li], labelType)
		if !ok || !ok2 {
			return "", 500, "cloudburrow: could not read a training row's values"
		}
		req.Train, req.Label = append(req.Train, x), append(req.Label, y)
		if task == "classification" {
			classes[y.(string)] = true
		}
	}
	if len(classes) > tabfmMaxClasses {
		return "", 400, fmt.Sprintf("AI.EVALUATE: the label column %s has %d classes; TabFM classifies into at most 10", tcols[li].Name, len(classes))
	}
	var truth []any
	for _, row := range prows {
		x, ok := featureRow(row, pf)
		y, ok2 := value(row[pl], labelType)
		if !ok || !ok2 {
			return "", 500, "cloudburrow: could not read a prediction row's values"
		}
		req.Test, truth = append(req.Test, x), append(truth, y)
	}
	var preds []any
	if len(req.Test) > 0 {
		got, code, msg := f.gatedPost(r, gatedTabFMPath, req)
		if code != 0 {
			return "", code, msg
		}
		var p struct {
			Predictions []any `json:"predictions"`
		}
		if json.Unmarshal(got, &p) != nil || len(p.Predictions) != len(req.Test) {
			return "", 500, "cloudburrow: TabFM answered no prediction for every row"
		}
		preds = p.Predictions
	}
	if task == "regression" {
		var ys, ps []float64
		for i, t := range truth {
			y, ok := t.(float64)
			p, ok2 := preds[i].(float64)
			if ok && ok2 {
				ys, ps = append(ys, y), append(ps, p)
			}
		}
		var lits []string
		if len(ys) == 0 {
			lits = append(lits, "("+strings.Repeat("CAST(NULL AS FLOAT64), ", 5)+"CAST(NULL AS FLOAT64))")
		} else {
			m := regressionMetrics(ys, ps)
			var vals []string
			for _, n := range regressionMetricNames {
				vals = append(vals, sqlFloat(m[n]))
			}
			lits = append(lits, "("+strings.Join(vals, ", ")+")")
		}
		return literalRows("STRUCT<mean_absolute_error FLOAT64, mean_squared_error FLOAT64, mean_squared_log_error FLOAT64, "+
			"median_absolute_error FLOAT64, r2_score FLOAT64, explained_variance FLOAT64>", lits), 0, ""
	}
	var ys, ps []string
	for i, t := range truth {
		if y, ok := t.(string); ok {
			ys, ps = append(ys, y), append(ps, fmt.Sprint(preds[i]))
		}
	}
	m := tabfmClassMetrics(ys, ps)
	return literalRows("STRUCT<precision FLOAT64, recall FLOAT64, accuracy FLOAT64, f1_score FLOAT64>",
		[]string{fmt.Sprintf("(%s, %s, %s, %s)", sqlFloat(m["precision"]), sqlFloat(m["recall"]), sqlFloat(m["accuracy"]), sqlFloat(m["f1_score"]))}), 0, ""
}

// tabfmRequest is the call sent to TabFM (internal/modelgarden's
// TabFMRequest).
type tabfmRequest struct {
	Task        string   `json:"task"`
	Columns     []string `json:"columns"`
	Types       []string `json:"types"`
	Train       [][]any  `json:"train"`
	Label       []any    `json:"label"`
	Test        [][]any  `json:"test"`
	NEstimators int      `json:"n_estimators"`
}

// tabfmClassMetrics are classification's metrics of predictions p of
// labels y: accuracy, and precision, recall and f1 macro-averaged over
// the classes of y and p (a class never predicted scores precision 0, one
// never present recall 0); NULL when there is no row.
func tabfmClassMetrics(y, p []string) map[string]*float64 {
	if len(y) == 0 {
		return map[string]*float64{}
	}
	classes := map[string]bool{}
	correct := 0
	for i := range y {
		classes[y[i]], classes[p[i]] = true, true
		if y[i] == p[i] {
			correct++
		}
	}
	var prec, rec, f1 float64
	for c := range classes {
		var tp, fp, fn float64
		for i := range y {
			switch {
			case p[i] == c && y[i] == c:
				tp++
			case p[i] == c:
				fp++
			case y[i] == c:
				fn++
			}
		}
		var pc, rc, fc float64
		if tp+fp > 0 {
			pc = tp / (tp + fp)
		}
		if tp+fn > 0 {
			rc = tp / (tp + fn)
		}
		if pc+rc > 0 {
			fc = 2 * pc * rc / (pc + rc)
		}
		prec, rec, f1 = prec+pc, rec+rc, f1+fc
	}
	n := float64(len(classes))
	return map[string]*float64{"precision": f64(prec / n), "recall": f64(rec / n), "accuracy": f64(float64(correct) / float64(len(y))),
		"f1_score": f64(f1 / n)}
}
