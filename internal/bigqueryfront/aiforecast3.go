package bigqueryfront

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// TimesFM 3.0 and multivariate AI.FORECAST (#2295), the forms of
// https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/bigqueryml-syntax-ai-forecast
// (and …-ai-detect-anomalies, …-ai-evaluate; read 2026-12-01) that run on
// TimesFM 3.0 (Preview):
//
//	AI.FORECAST({TABLE t | (query)}, target_cols => ['a', …],
//	  timestamp_col => 'ts', model => 'TimesFM 3.0' [, id_cols => […]]
//	  [, horizon => 10] [, confidence_level => 0.95]
//	  [, context_window => 2048] [, past_covariate_cols => […]]
//	  [, future_covariate_cols => […]]
//	  [, output_historical_time_series => FALSE])
//
// and model => 'TimesFM 3.0' on the univariate AI.FORECAST,
// AI.DETECT_ANOMALIES and AI.EVALUATE (aiforecast.go): a horizon of 1 to
// 1,024, target_last_n_points of 1 to 2,048, a context window of n × 32
// for n from 2 to 64, 2,048 when not given and the most points the model
// reads.
//
// TimesFM 3.0's checkpoint, google/timesfm-3.0-pytorch, is published under
// the TimesFM Non-Commercial License v1.0, which forbids production and
// commercial use and which only the end user may accept. The instance's
// broker (internal/modelgarden's GatedService, through --timesfm) serves
// it only after they did (`cloudburrow up
// --accept-timesfm-noncommercial-terms`, its variable, or the console's
// Query settings checkbox, whose request header the front passes on);
// until then gatedReady answers 501 naming the licence and the opt-in,
// before any input is read.
//
// Multivariate AI.FORECAST reads each series (each id_cols value) in time
// order: its history is its rows up to the last one with a target value,
// its context the latest context_window of those. The targets and the
// past covariates are sent over the context; the future covariates over
// the context and the rows after the history, whose timestamps the
// forecast takes, as Google's example sets the targets NULL on the dates
// to forecast: the horizon is then the smaller of horizon and those rows
// (the example's seven, where horizon defaults to 10). Without future
// covariates the forecast's timestamps step from the history's last by
// its frequency, as univariate AI.FORECAST's do. The answer is the
// documented columns: id_cols, the timestamp column under its own name,
// one STRUCT<value, prediction_interval_lower_bound,
// prediction_interval_upper_bound> a target, named after it,
// time_series_type, confidence_level and ai_forecast_status.
//
// UNVERIFIED (re-read 2026-12-01; no Google project was run, and the real checkpoint never
// was): the values themselves; the horizon a future covariate's rows give
// when horizon is named too; the refusals' words; a series whose targets
// have fewer than 3 points answering "The time series data is too short."
// with NULL values; time_series_type 'forecast' on such a row; a series
// with future covariates and no rows after its history answering an
// error status.

// The gated models' keys, the broker's routes and the headers the front
// passes on to it (internal/modelgarden's gatedmodels.go, which
// TestGatedNamesMatchTheBroker holds these to).
const (
	gatedTimesFM          = "timesfm"
	gatedTabFM            = "tabfm"
	gatedStatusPath       = "/v1/gated-models"
	gatedTimesFM3Path     = "/v1/timesfm3:forecast"
	gatedTabFMPath        = "/v1/tabfm:predict"
	gatedFixtureAccept    = "X-CloudBurrow-Test-Fixture-Accept"
	gatedFixtureModel     = "X-CloudBurrow-Test-Fixture-Model"
	gatedRefusedErrorCode = "terms-not-accepted"
	gatedPinFailedCode    = "checkpoint-pin-failed"
)

// tfFailJob is the code of a model whose checkpoint failed its pinned
// hash: the query fails with 400 invalid, a failure no retry mends, where
// a 5xx answer would have the client libraries retry it. (The broker does
// not download it again either, until `up`.) A model that failed to start
// otherwise is 503, retryable, as #2293's TimesFM 2.5.
const tfFailJob = 599

// gatedTermsHeader is the request header the console's checkbox sends to
// accept key's licence.
func gatedTermsHeader(key string) string {
	if key == gatedTabFM {
		return "X-CloudBurrow-Accept-TabFM-NonCommercial-Terms"
	}
	return "X-CloudBurrow-Accept-TimesFM-NonCommercial-Terms"
}

// gatedHeaders are the headers of r the broker is given.
func gatedHeaders(r *http.Request) http.Header {
	h := http.Header{}
	for _, k := range []string{gatedTermsHeader(gatedTimesFM), gatedTermsHeader(gatedTabFM), gatedFixtureAccept, gatedFixtureModel} {
		if v := r.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	return h
}

// gatedStatus is the broker's GET gatedStatusPath.
type gatedStatus struct {
	Models map[string]struct {
		Title      string `json:"title"`
		Model      string `json:"model"`
		Licence    string `json:"licence"`
		LicenceURL string `json:"licenceUrl"`
		Flag       string `json:"flag"`
		Env        string `json:"env"`
		Accepted   *struct {
			AcceptedBy string `json:"acceptedBy"`
		} `json:"accepted"`
	} `json:"models"`
	Fixture bool `json:"fixture"`
}

// gatedReady checks, before any input is read, that form may run on key's
// model: the instance serves it, and its licence was accepted or the
// request accepts it (the console's header, or a fixture's). Otherwise
// it answers 501 naming the licence and how to accept it.
func (f front) gatedReady(r *http.Request, key, form string) (int, string) {
	if f.timesfm == "" {
		return 501, "Not implemented here: " + form + " runs on a model the instance's broker serves, and this BigQuery front has no " +
			"--timesfm. Nothing was run."
	}
	if r.Header.Get(gatedTermsHeader(key)) == "Y" || r.Header.Get(gatedFixtureModel) != "" || strings.EqualFold(r.Header.Get(gatedFixtureAccept), key) {
		return 0, ""
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(f.timesfm, "/")+gatedStatusPath, nil)
	if err != nil {
		return 500, err.Error()
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 503, "A retryable error occurred: the instance's model broker did not answer: " + err.Error()
	}
	defer resp.Body.Close()
	var st gatedStatus
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&st) != nil {
		return 501, "Not implemented here: " + form + ": the instance's model broker serves no gated models. Nothing was run."
	}
	m, ok := st.Models[key]
	if !ok {
		return 501, "Not implemented here: " + form + ": the instance's model broker serves no " + key + ". Nothing was run."
	}
	if m.Accepted != nil && m.Accepted.AcceptedBy != "" {
		return 0, ""
	}
	return 501, gatedRefusal(form, key, m.Model, m.Licence, m.LicenceURL, m.Flag, m.Env)
}

// gatedRefusal is the 501 of a form whose licence was not accepted.
func gatedRefusal(form, key, model, licence, url, flag, env string) string {
	return fmt.Sprintf("Not implemented here until you accept its licence: %s runs on %s, published under the %s (%s), which "+
		"forbids production and commercial use and which only you can accept, for your instance; CloudBurrow never accepts it "+
		"nor downloads the model for you. To accept it, start the instance with `cloudburrow up %s` (or %s=Y), or check "+
		"\"I accept the %s\" in the console's BigQuery Studio, Edit > Query settings, and run the query again. Nothing was run "+
		"or downloaded.", form, model, licence, url, flag, env, licence)
}

// gatedPost sends body to the broker's path for key and returns its
// answer.
func (f front) gatedPost(r *http.Request, path string, body any) ([]byte, int, string) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, 500, err.Error()
	}
	// The first call starts the model on the cluster: the image pull,
	// PyTorch, the runtime and the pinned checkpoint's download.
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(f.timesfm, "/")+path, bytes.NewReader(b))
	if err != nil {
		return nil, 500, err.Error()
	}
	req.Header = gatedHeaders(r)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 503, "A retryable error occurred: the instance's model broker did not answer: " + err.Error()
	}
	got, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	resp.Body.Close()
	if err != nil {
		return nil, 503, "A retryable error occurred: reading the model's answer: " + err.Error()
	}
	if resp.StatusCode == http.StatusOK {
		return got, 0, ""
	}
	var e struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(got, &e)
	if e.Error == "" {
		e.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	switch {
	case e.Code == gatedRefusedErrorCode:
		return nil, 501, "Not implemented here until you accept its licence: " + e.Error
	case e.Code == gatedPinFailedCode:
		return nil, tfFailJob, "cloudburrow: the instance's model failed to start: " + e.Error
	case resp.StatusCode == http.StatusServiceUnavailable:
		return nil, 503, "cloudburrow: the instance's model failed to start: " + e.Error
	case resp.StatusCode == http.StatusBadRequest:
		return nil, 400, "cloudburrow: the model refused the request: " + e.Error
	}
	return nil, 500, "cloudburrow: the instance's model failed: " + e.Error
}

// forecastOn forecasts reqs on the call's model: TimesFM 2.5 (timesFM),
// or TimesFM 3.0 through the gated broker, one target a series.
func (f front) forecastOn(r *http.Request, a *tfArgs, reqs []tfRequest) ([]tfForecast, int, string) {
	if !a.v3() {
		return f.timesFM(r.Context(), reqs)
	}
	ins := make([]tf3Instance, len(reqs))
	for i, rq := range reqs {
		ins[i] = tf3Instance{Targets: [][]*float64{tfNulls(rq.input)}, Horizon: rq.horizon}
	}
	preds, code, msg := f.timesFM3(r, ins)
	if code != 0 {
		return nil, code, msg
	}
	out := make([]tfForecast, len(preds))
	for i, p := range preds {
		out[i] = p[0]
	}
	return out, 0, ""
}

// tf3Instance is one series sent to TimesFM 3.0 (internal/modelgarden's
// TimesFM3Instance).
type tf3Instance struct {
	Targets          [][]*float64 `json:"targets"`
	PastCovariates   [][]*float64 `json:"past_covariates,omitempty"`
	FutureCovariates [][]*float64 `json:"future_covariates,omitempty"`
	Horizon          int          `json:"horizon"`
}

// tfNulls is v with NaN as null.
func tfNulls(v []float64) []*float64 {
	out := make([]*float64, len(v))
	for i := range v {
		if !math.IsNaN(v[i]) {
			x := v[i]
			out[i] = &x
		}
	}
	return out
}

// timesFM3 forecasts ins on TimesFM 3.0: each instance's forecast of each
// of its targets.
func (f front) timesFM3(r *http.Request, ins []tf3Instance) ([][]tfForecast, int, string) {
	var out [][]tfForecast
	for start := 0; start < len(ins); start += 64 {
		end := min(start+64, len(ins))
		got, code, msg := f.gatedPost(r, gatedTimesFM3Path, map[string]any{"instances": ins[start:end]})
		if code != 0 {
			return nil, code, msg
		}
		var p struct {
			Predictions []map[string][][]float64 `json:"predictions"`
		}
		if json.Unmarshal(got, &p) != nil || len(p.Predictions) != end-start {
			return nil, 500, "cloudburrow: TimesFM 3.0 answered no forecast for every series"
		}
		for i, pr := range p.Predictions {
			in := ins[start+i]
			fcs := make([]tfForecast, len(in.Targets))
			ok := len(pr["point_forecast"]) == len(in.Targets)
			for t := range fcs {
				if !ok {
					break
				}
				fcs[t].point = pr["point_forecast"][t]
				ok = len(fcs[t].point) == in.Horizon
				for j := range fcs[t].deciles {
					d := pr["p"+strconv.Itoa((j+1)*10)]
					if len(d) != len(in.Targets) {
						ok = false
						break
					}
					fcs[t].deciles[j] = d[t]
					ok = ok && len(d[t]) == in.Horizon
				}
			}
			if !ok {
				return nil, 500, "cloudburrow: TimesFM 3.0 answered a forecast of the wrong shape"
			}
			out = append(out, fcs)
		}
	}
	return out, 0, ""
}

// aiForecastMultivariate is AI.FORECAST's multivariate form.
func (f front) aiForecastMultivariate(r *http.Request, q queryOptions, a *tfArgs, ctes []string) (string, int, string) {
	c := a.c
	switch {
	case len(c.inputs) != 1:
		return "", 400, "AI.FORECAST takes one input: TABLE table_name or a query in parentheses"
	case a.has("data_col"):
		return "", 400, "AI.FORECAST takes data_col (univariate) or target_cols (multivariate), not both"
	case !a.has("target_cols"):
		return "", 400, "Multivariate AI.FORECAST (past_covariate_cols, future_covariate_cols) requires the target_cols argument"
	case a.has("forecast_end_timestamp"):
		return "", 400, "forecast_end_timestamp is not an argument of multivariate AI.FORECAST: give horizon"
	case !a.has("model"):
		return "", 400, "Multivariate AI.FORECAST requires the model argument: model => 'TimesFM 3.0'"
	}
	targets, past, future := a.strings("target_cols"), a.strings("past_covariate_cols"), a.strings("future_covariate_cols")
	tsCol, idNames := a.str("timestamp_col", true), a.strings("id_cols")
	cw, code, msg := a.modelAndContext()
	if code != 0 {
		return "", code, msg
	}
	horizon := a.integer("horizon", 10)
	level := a.float("confidence_level", 0.95)
	history := a.boolean("output_historical_time_series")
	if a.msg != "" {
		return "", 400, a.msg
	}
	switch {
	case !a.v3():
		return "", 400, "Multivariate AI.FORECAST runs on TimesFM 3.0 only: give model => 'TimesFM 3.0'"
	case len(targets) == 0:
		return "", 400, "The target_cols argument of AI.FORECAST must name at least one column"
	case horizon < 1 || horizon > tf3MaxHorizon:
		return "", 400, fmt.Sprintf("Invalid horizon %d of AI.FORECAST: for TimesFM 3.0 it must be from 1 to 1,024", horizon)
	case level < 0 || level >= 1 || math.IsNaN(level):
		return "", 400, fmt.Sprintf("Invalid confidence_level %v of AI.FORECAST: it must be at least 0 and less than 1", level)
	}
	seen := map[string]string{strings.ToLower(tsCol): "timestamp_col"}
	for _, n := range idNames {
		seen[strings.ToLower(n)] = "id_cols"
	}
	for arg, names := range map[string][]string{"target_cols": targets, "past_covariate_cols": past, "future_covariate_cols": future} {
		for _, n := range names {
			if other, dup := seen[strings.ToLower(n)]; dup {
				return "", 400, fmt.Sprintf("AI.FORECAST: the column %s is named by both %s and %s", n, other, arg)
			}
			seen[strings.ToLower(n)] = arg
		}
	}
	if code, msg := f.gatedReady(r, gatedTimesFM, "multivariate AI.FORECAST"); code != 0 {
		return "", code, msg
	}
	nT, nP, nF := len(targets), len(past), len(future)
	var extra, extraArgs []string
	for _, l := range []struct {
		arg   string
		names []string
	}{{"target_cols", targets[1:]}, {"past_covariate_cols", past}, {"future_covariate_cols", future}} {
		for _, n := range l.names {
			extra, extraArgs = append(extra, n), append(extraArgs, l.arg)
		}
	}
	in, ids, code, msg := f.readTimesFMColumns(r, q, "AI.FORECAST", withCTEs(ctes, c.inputs[0]), targets[0], "target_cols", tsCol, idNames, extra, extraArgs)
	if code != 0 {
		return "", code, msg
	}
	target := func(s *tfSeries, j int) []float64 {
		if j == 0 {
			return s.data
		}
		return s.extra[j-1]
	}
	type plan struct {
		histN, start, h int
		times           []int64 // the forecast's timestamps
		status          string
	}
	plans := make([]plan, len(in.series))
	var ins []tf3Instance
	var served []int
	for i, s := range in.series {
		p := plan{histN: -1}
		points := 0
		for k := range s.times {
			for j := 0; j < nT; j++ {
				if !math.IsNaN(target(s, j)[k]) {
					p.histN = k
					points++
					break
				}
			}
		}
		p.histN++
		if points < tfMinPoints {
			p.status = tfTooShort
			plans[i] = p
			continue
		}
		p.start = max(0, p.histN-cw)
		p.h = int(horizon)
		if nF > 0 {
			ahead := len(s.times) - p.histN
			if ahead == 0 {
				p.status = "The future covariates have no rows after the time series' last target value: give the rows to forecast, " +
					"their targets NULL and their future covariates set."
				plans[i] = p
				continue
			}
			p.h = min(p.h, ahead)
			p.times = s.times[p.histN : p.histN+p.h]
		} else {
			fq, last := frequencyOf(s.times[:p.histN]), s.times[p.histN-1]
			for k := 1; k <= p.h; k++ {
				p.times = append(p.times, fq.at(last, k))
			}
		}
		inst := tf3Instance{Horizon: p.h}
		for j := 0; j < nT; j++ {
			inst.Targets = append(inst.Targets, tfNulls(target(s, j)[p.start:p.histN]))
		}
		for j := 0; j < nP; j++ {
			inst.PastCovariates = append(inst.PastCovariates, tfNulls(s.extra[nT-1+j][p.start:p.histN]))
		}
		for j := 0; j < nF; j++ {
			inst.FutureCovariates = append(inst.FutureCovariates, tfNulls(s.extra[nT-1+nP+j][p.start:p.histN+p.h]))
		}
		plans[i] = p
		ins = append(ins, inst)
		served = append(served, i)
	}
	fcs := map[int][]tfForecast{}
	if len(ins) > 0 {
		out, code, msg := f.timesFM3(r, ins)
		if code != 0 {
			return "", code, msg
		}
		for k, i := range served {
			fcs[i] = out[k]
		}
	}
	null := "CAST(NULL AS FLOAT64)"
	var rows []string
	for i, s := range in.series {
		p, idv := plans[i], tfIDSQL(ids, s)
		row := func(ts, typ, status string, vals []string) {
			rows = append(rows, fmt.Sprintf("(%s%s, %s, %s, %s, %s)", idv, ts, strings.Join(vals, ", "), sqlString(typ), sqlF(level), sqlString(status)))
		}
		if history {
			for k := 0; k < max(p.histN, 0); k++ {
				var vals []string
				for j := 0; j < nT; j++ {
					vals = append(vals, sqlNaN(target(s, j)[k]), null, null)
				}
				row(sqlTS(s.times[k]), "history", p.status, vals)
			}
		}
		fc, ok := fcs[i]
		if !ok {
			if !history || p.histN <= 0 {
				vals := make([]string, 3*nT)
				for k := range vals {
					vals[k] = null
				}
				row("CAST(NULL AS TIMESTAMP)", "forecast", p.status, vals)
			}
			continue
		}
		for k := 0; k < p.h; k++ {
			var vals []string
			for j := 0; j < nT; j++ {
				lo, hi := fc[j].interval(k, level)
				vals = append(vals, sqlF(fc[j].point[k]), sqlF(lo), sqlF(hi))
			}
			row(sqlTS(p.times[k]), "forecast", "", vals)
		}
	}
	// Flat rows, then each target's STRUCT under the target's name.
	var decl, sel strings.Builder
	decl.WriteString(tfIDDecl(ids) + "__cb_ts TIMESTAMP, ")
	for _, id := range ids {
		sel.WriteString(sqlIdent(id.name) + ", ")
	}
	sel.WriteString("__cb_ts AS " + sqlIdent(tsCol) + ", ")
	for j, t := range targets {
		fmt.Fprintf(&decl, "__cb_v%d FLOAT64, __cb_lo%d FLOAT64, __cb_hi%d FLOAT64, ", j, j, j)
		fmt.Fprintf(&sel, "STRUCT(__cb_v%d AS value, __cb_lo%d AS prediction_interval_lower_bound, __cb_hi%d AS prediction_interval_upper_bound) AS %s, ",
			j, j, j, sqlIdent(t))
	}
	decl.WriteString("time_series_type STRING, confidence_level FLOAT64, ai_forecast_status STRING")
	sel.WriteString("time_series_type, confidence_level, ai_forecast_status")
	return "(SELECT " + sel.String() + " FROM " + literalRows("STRUCT<"+decl.String()+">", rows) + ")", 0, ""
}
