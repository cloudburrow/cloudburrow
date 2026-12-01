package bigqueryfront

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
)

// fakeQueries is a BigQuery engine whose every query answers schema and
// rows, as jobs.query does.
func fakeQueries(t *testing.T, answer func(sql string) (fields []map[string]string, rows [][]any)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Query string `json:"query"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &q)
		fields, rows := answer(q.Query)
		var rs []map[string]any
		for _, row := range rows {
			var f []map[string]any
			for _, v := range row {
				f = append(f, map[string]any{"v": v})
			}
			rs = append(rs, map[string]any{"f": f})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"schema": map[string]any{"fields": fields}, "rows": rs, "jobComplete": true})
	})
}

// fakeGatedBroker is the instance's broker serving the gated models, with
// accepted naming the licences accepted; it records the calls.
type fakeGatedBroker struct {
	mu       sync.Mutex
	accepted map[string]bool
	calls    []string
	headers  []http.Header
	bodies   []map[string]any
}

func (b *fakeGatedBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, r.Method+" "+r.URL.Path)
	b.headers = append(b.headers, r.Header.Clone())
	if r.Method == http.MethodGet && r.URL.Path == gatedStatusPath {
		models := map[string]any{}
		for _, k := range []string{gatedTimesFM, gatedTabFM} {
			m := map[string]any{"title": k, "model": "google/" + k, "licence": k + " Non-Commercial License v1.0",
				"licenceUrl": "https://example.invalid/" + k, "flag": "--accept-" + k + "-noncommercial-terms",
				"env": "CLOUDBURROW_ACCEPT_" + strings.ToUpper(k) + "_NONCOMMERCIAL_TERMS"}
			if b.accepted[k] {
				m["accepted"] = map[string]any{"acceptedBy": "someone"}
			}
			models[k] = m
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
		return
	}
	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	b.bodies = append(b.bodies, body)
	switch r.URL.Path {
	case gatedTimesFM3Path:
		var preds []map[string]any
		for _, in := range body["instances"].([]any) {
			m := in.(map[string]any)
			h := int(m["horizon"].(float64))
			nT := len(m["targets"].([]any))
			p := map[string]any{}
			for _, k := range []string{"point_forecast", "p10", "p20", "p30", "p40", "p50", "p60", "p70", "p80", "p90"} {
				rows := make([][]float64, nT)
				for t := range rows {
					rows[t] = make([]float64, h)
					for j := range rows[t] {
						rows[t][j] = float64(100*t + j)
					}
				}
				p[k] = rows
			}
			preds = append(preds, p)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"predictions": preds})
	case gatedTabFMPath:
		var preds []any
		for range body["test"].([]any) {
			if body["task"] == "classification" {
				preds = append(preds, "MALE")
			} else {
				preds = append(preds, 4000.0)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"predictions": preds})
	default:
		http.NotFound(w, r)
	}
}

func gatedRun(t *testing.T, f front, sql string, header http.Header) (string, int, string) {
	t.Helper()
	calls, code, msg := findTimesFMCalls(sql)
	if code != 0 || len(calls) != 1 {
		t.Fatalf("%s: %d %s", sql, code, msg)
	}
	r := httptest.NewRequest(http.MethodPost, "/bigquery/v2/projects/p/queries", nil)
	for k, v := range header {
		r.Header[k] = v
	}
	return f.timesFMSubquery(r, queryOptions{}, calls[0], nil)
}

// TestGatedFormsRefuseWithoutAcceptance (#2295): TimesFM 3.0, multivariate
// AI.FORECAST and AI.EVALUATE's TabFM form answer 501 naming the licence,
// the flag, the variable and the console's checkbox, read no input and
// call no model, until the licence is accepted.
func TestGatedFormsRefuseWithoutAcceptance(t *testing.T) {
	queried := false
	broker := &fakeGatedBroker{accepted: map[string]bool{}}
	srv := httptest.NewServer(broker)
	defer srv.Close()
	f := front{timesfm: srv.URL, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { queried = true })}
	for _, sql := range []string{
		"SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', model => 'TimesFM 3.0')",
		"SELECT * FROM AI.DETECT_ANOMALIES(TABLE t, TABLE u, data_col => 'v', timestamp_col => 't', model => 'TimesFM 3.0')",
		"SELECT * FROM AI.EVALUATE(TABLE t, TABLE u, data_col => 'v', timestamp_col => 't', model => 'TimesFM 3.0')",
		"SELECT * FROM AI.FORECAST(TABLE t, target_cols => ['a', 'b'], timestamp_col => 't', model => 'TimesFM 3.0')",
		"SELECT * FROM AI.EVALUATE(TABLE a, TABLE b, label_col => 'y')",
	} {
		_, code, msg := gatedRun(t, f, sql, nil)
		key := gatedTimesFM
		if strings.Contains(sql, "label_col") {
			key = gatedTabFM
		}
		for _, want := range []string{key + " Non-Commercial License v1.0", "forbids production and commercial use",
			"--accept-" + key + "-noncommercial-terms", "_NONCOMMERCIAL_TERMS=Y", "Query settings", "Nothing was run or downloaded"} {
			if code != 501 || !strings.Contains(msg, want) {
				t.Errorf("%s = %d %q, want 501 with %q", sql, code, msg, want)
			}
		}
	}
	if queried {
		t.Error("a refused form read its input")
	}
	for _, c := range broker.calls {
		if c != "GET "+gatedStatusPath {
			t.Errorf("a refused form called %s", c)
		}
	}
	// The argument checks come first, as BigQuery's do.
	for sql, want := range map[string]string{
		"SELECT * FROM AI.FORECAST(TABLE t, target_cols => ['a'], timestamp_col => 't')":                                                          "requires the model argument",
		"SELECT * FROM AI.FORECAST(TABLE t, target_cols => ['a'], timestamp_col => 't', model => 'TimesFM 2.5')":                                  "TimesFM 3.0 only",
		"SELECT * FROM AI.FORECAST(TABLE t, target_cols => ['a'], data_col => 'a', timestamp_col => 't', model => 'TimesFM 3.0')":                 "not both",
		"SELECT * FROM AI.FORECAST(TABLE t, target_cols => ['a'], timestamp_col => 't', model => 'TimesFM 3.0', horizon => 1025)":                 "from 1 to 1,024",
		"SELECT * FROM AI.FORECAST(TABLE t, target_cols => ['a'], timestamp_col => 't', model => 'TimesFM 3.0', context_window => 100)":           "n * 32",
		"SELECT * FROM AI.FORECAST(TABLE t, past_covariate_cols => ['a'], timestamp_col => 't', model => 'TimesFM 3.0')":                          "requires the target_cols",
		"SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', model => 'TimesFM 3.0', horizon => 1025)":                      "from 1 to 1,024",
		"SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', model => 'TimesFM 3.0', context_window => 4096)":               "n * 32",
		"SELECT * FROM AI.DETECT_ANOMALIES(TABLE t, data_col => 'v', timestamp_col => 't', model => 'TimesFM 3.0', target_last_n_points => 2049)": "from 1 to 2,048",
		"SELECT * FROM AI.EVALUATE(TABLE a, TABLE b, label_col => 'y', n_ensembles => 33)":                                                        "from 1 to 32",
		"SELECT * FROM AI.EVALUATE(TABLE a, TABLE b, label_col => 'y', horizon => 3)":                                                             "takes no horizon",
		"SELECT * FROM AI.EVALUATE(TABLE a, label_col => 'y')":                                                                                    "the training data and the prediction data",
	} {
		if _, code, msg := gatedRun(t, f, sql, nil); code != 400 || !strings.Contains(msg, want) {
			t.Errorf("%s = %d %q, want 400 %q", sql, code, msg, want)
		}
	}
}

// TestGatedFormsPassTheAcceptanceOn: the console's header (and a test
// fixture's) skips the status check and reaches the broker, which records
// it; the broker's own refusal is the 501.
func TestGatedFormsPassTheAcceptanceOn(t *testing.T) {
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"TimesFM 3.0 runs on google/timesfm-3.0-pytorch, ... Nothing was run or downloaded.","code":"terms-not-accepted"}`)
	}))
	defer refuse.Close()
	h := http.Header{}
	h.Set(gatedTermsHeader(gatedTimesFM), "Y")
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header = h
	if code, msg := (front{timesfm: refuse.URL}).gatedReady(r, gatedTimesFM, "x"); code != 0 {
		t.Fatalf("console header = %d %s", code, msg)
	}
	if _, code, msg := (front{timesfm: refuse.URL}).gatedPost(r, gatedTimesFM3Path, map[string]any{}); code != 501 || !strings.Contains(msg, "until you accept its licence") {
		t.Errorf("broker refusal = %d %s", code, msg)
	}
	// A checkpoint that failed its pin is a failure no retry mends; any
	// other start failure is retryable.
	for code, want := range map[string]int{gatedPinFailedCode: tfFailJob, "": 503} {
		pin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "config.json failed its pin", "code": code})
		}))
		if _, got, msg := (front{timesfm: pin.URL}).gatedPost(r, gatedTimesFM3Path, map[string]any{}); got != want || !strings.Contains(msg, "failed its pin") {
			t.Errorf("start failure %q = %d %s, want %d", code, got, msg, want)
		}
		pin.Close()
	}
	r.Header.Set("Authorization", "Bearer secret")
	r.Header.Set(gatedFixtureAccept, "timesfm")
	got := gatedHeaders(r)
	if got.Get("Authorization") != "" || got.Get(gatedTermsHeader(gatedTimesFM)) != "Y" || got.Get(gatedFixtureAccept) != "timesfm" {
		t.Errorf("headers passed on = %v", got)
	}
}

// TestMultivariateForecast: the targets and covariates are sent over the
// context (the future covariates over the rows to forecast too), the
// horizon is clamped to those rows, and the answer is Google's columns: a
// STRUCT a target, under its name.
func TestMultivariateForecast(t *testing.T) {
	broker := &fakeGatedBroker{accepted: map[string]bool{gatedTimesFM: true}}
	srv := httptest.NewServer(broker)
	defer srv.Close()
	const day = 86400
	engine := fakeQueries(t, func(string) ([]map[string]string, [][]any) {
		fields := []map[string]string{{"name": "station", "type": "STRING"}, {"name": "d", "type": "TIMESTAMP"},
			{"name": "num_trips", "type": "INTEGER"}, {"name": "subscriber_trips", "type": "FLOAT"},
			{"name": "temp", "type": "FLOAT"}, {"name": "holiday", "type": "INTEGER"}}
		var rows [][]any
		for _, st := range []string{"a", "b"} {
			for i := 0; i < 40; i++ {
				var n, s, temp any = fmt.Sprint(i), fmt.Sprint(i / 2), fmt.Sprint(20 + i%5)
				if i >= 33 { // the seven dates to forecast
					n, s, temp = nil, nil, nil
				}
				rows = append(rows, []any{st, fmt.Sprintf("%d", 1700000000+i*day), n, s, temp, fmt.Sprint(i % 7 / 6)})
			}
		}
		return fields, rows
	})
	f := front{timesfm: srv.URL, next: engine}
	sql, code, msg := gatedRun(t, f, "SELECT * FROM AI.FORECAST(TABLE ds.t, target_cols => ['num_trips', 'subscriber_trips'], timestamp_col => 'd', "+
		"model => 'TimesFM 3.0', id_cols => ['station'], past_covariate_cols => ['temp'], future_covariate_cols => ['holiday'], "+
		"context_window => 64)", nil)
	if code != 0 {
		t.Fatalf("= %d %s", code, msg)
	}
	var fc map[string]any
	for _, b := range broker.bodies {
		if b["instances"] != nil {
			fc = b
		}
	}
	if fc == nil {
		t.Fatalf("no forecast call: %v", broker.calls)
	}
	ins := fc["instances"].([]any)
	if len(ins) != 2 {
		t.Fatalf("instances = %d", len(ins))
	}
	in := ins[0].(map[string]any)
	if in["horizon"] != float64(7) || len(in["targets"].([]any)) != 2 || len(in["targets"].([]any)[0].([]any)) != 33 ||
		len(in["past_covariates"].([]any)[0].([]any)) != 33 || len(in["future_covariates"].([]any)[0].([]any)) != 40 {
		t.Errorf("instance = horizon %v, targets %d", in["horizon"], len(in["targets"].([]any)))
	}
	for _, want := range []string{"`station` STRING, __cb_ts TIMESTAMP, __cb_v0 FLOAT64",
		"__cb_ts AS `d`", "STRUCT(__cb_v0 AS value, __cb_lo0 AS prediction_interval_lower_bound, __cb_hi0 AS prediction_interval_upper_bound) AS `num_trips`",
		"AS `subscriber_trips`, time_series_type, confidence_level, ai_forecast_status"} {
		if !strings.Contains(sql, want) {
			t.Errorf("SQL has no %q:\n%s", want, sql)
		}
	}
	if n := strings.Count(sql, "'forecast'"); n != 14 {
		t.Errorf("%d forecast rows, want 7 a station", n)
	}
	// With the history, and with no future covariates: the horizon's
	// timestamps step from the history's last.
	sql, code, msg = gatedRun(t, f, "SELECT * FROM AI.FORECAST(TABLE ds.t, target_cols => ['num_trips'], timestamp_col => 'd', "+
		"model => 'TimesFM 3.0', id_cols => ['station'], horizon => 3, output_historical_time_series => TRUE)", nil)
	if code != 0 || strings.Count(sql, "'forecast'") != 6 || strings.Count(sql, "'history'") != 66 {
		t.Errorf("= %d %s: %d forecast, %d history rows", code, msg, strings.Count(sql, "'forecast'"), strings.Count(sql, "'history'"))
	}
}

// TestTabFMEvaluate: the training rows and the prediction rows' features
// go to TabFM with the task its label's type gives; the answer is
// regression's or classification's metrics.
func TestTabFMEvaluate(t *testing.T) {
	broker := &fakeGatedBroker{accepted: map[string]bool{gatedTabFM: true}}
	srv := httptest.NewServer(broker)
	defer srv.Close()
	engine := fakeQueries(t, func(sql string) ([]map[string]string, [][]any) {
		fields := []map[string]string{{"name": "species", "type": "STRING"}, {"name": "flipper", "type": "FLOAT"},
			{"name": "body_mass_g", "type": "FLOAT"}, {"name": "sex", "type": "STRING"}}
		rows := [][]any{{"Adelie", "181", "3750", "MALE"}, {"Gentoo", "217", "5200", "FEMALE"}, {"Adelie", "190", nil, "MALE"}}
		if strings.Contains(sql, "pred") {
			fields = append(fields, map[string]string{"name": "extra", "type": "STRING"})
			rows = [][]any{{"Adelie", "185", "4000", "MALE", "x"}, {"Gentoo", "210", "5000", "FEMALE", "y"}}
		}
		return fields, rows
	})
	f := front{timesfm: srv.URL, next: engine}
	sql, code, msg := gatedRun(t, f, "SELECT * FROM AI.EVALUATE(TABLE ds.train, TABLE ds.pred, label_col => 'body_mass_g')", nil)
	if code != 0 || !strings.Contains(sql, "STRUCT<mean_absolute_error FLOAT64, mean_squared_error FLOAT64, mean_squared_log_error FLOAT64, "+
		"median_absolute_error FLOAT64, r2_score FLOAT64, explained_variance FLOAT64>") || !strings.Contains(sql, "(500.0, 500000.0, ") {
		t.Errorf("regression = %d %s\n%s", code, msg, sql)
	}
	body := broker.bodies[len(broker.bodies)-1]
	if body["task"] != "regression" || len(body["train"].([]any)) != 2 || body["n_estimators"] != float64(4) ||
		fmt.Sprint(body["columns"]) != "[species flipper sex]" || fmt.Sprint(body["types"]) != "[STRING FLOAT64 STRING]" {
		t.Errorf("regression request = %v", body)
	}
	sql, code, msg = gatedRun(t, f, "SELECT * FROM AI.EVALUATE(TABLE ds.train, TABLE ds.pred, label_col => 'sex', n_ensembles => 8)", nil)
	if code != 0 || !strings.Contains(sql, "STRUCT<precision FLOAT64, recall FLOAT64, accuracy FLOAT64, f1_score FLOAT64>") || !strings.Contains(sql, "(0.25, 0.5, 0.5, ") {
		t.Errorf("classification = %d %s\n%s", code, msg, sql)
	}
	if body := broker.bodies[len(broker.bodies)-1]; body["task"] != "classification" || body["n_estimators"] != float64(8) {
		t.Errorf("classification request = %v", body)
	}
	// No label column named label, and no label_col.
	if _, code, msg := gatedRun(t, f, "SELECT * FROM AI.EVALUATE(TABLE ds.train, TABLE ds.pred, n_ensembles => 2)", nil); code != 400 || !strings.Contains(msg, "no column named label") {
		t.Errorf("no label = %d %s", code, msg)
	}
}

// TestTabFMClassMetrics: macro precision, recall and f1.
func TestTabFMClassMetrics(t *testing.T) {
	m := tabfmClassMetrics([]string{"a", "a", "b", "c"}, []string{"a", "b", "b", "b"})
	// a: p 1, r .5; b: p 1/3, r 1; c: p 0, r 0.
	want := map[string]float64{"precision": (1 + 1.0/3) / 3, "recall": 1.5 / 3, "accuracy": 0.5,
		"f1_score": (2*0.5/1.5 + 2*(1.0/3)/(4.0/3)) / 3}
	for k, v := range want {
		if m[k] == nil || math.Abs(*m[k]-v) > 1e-12 {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
	if len(tabfmClassMetrics(nil, nil)) != 0 {
		t.Error("no rows has metrics")
	}
}

// TestGatedNamesMatchTheBroker: the front's routes, keys and headers are
// the broker's.
func TestGatedNamesMatchTheBroker(t *testing.T) {
	for got, want := range map[string]string{
		gatedTimesFM: modelgarden.TermsTimesFM, gatedTabFM: modelgarden.TermsTabFM,
		gatedStatusPath: modelgarden.GatedTermsPath, gatedTimesFM3Path: modelgarden.TimesFM3ForecastPath,
		gatedTabFMPath: modelgarden.TabFMPredictPath, gatedFixtureAccept: modelgarden.FixtureAcceptHeader,
		gatedFixtureModel: modelgarden.FixtureModelHeader, gatedRefusedErrorCode: modelgarden.TermsRefusedErrorCode,
		gatedPinFailedCode:             modelgarden.TermsPinFailedCode,
		gatedTermsHeader(gatedTimesFM): modelgarden.TermsHeader(modelgarden.TermsTimesFM),
		gatedTermsHeader(gatedTabFM):   modelgarden.TermsHeader(modelgarden.TermsTabFM),
	} {
		if got != want {
			t.Errorf("front %q, broker %q", got, want)
		}
	}
}
