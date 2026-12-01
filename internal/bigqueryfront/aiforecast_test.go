package bigqueryfront

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestFindTimesFMCalls (#2293): the TimesFM functions' inputs and named
// arguments, and the refusals of a malformed call.
func TestFindTimesFMCalls(t *testing.T) {
	text := "SELECT * FROM AI.FORECAST(TABLE `p.d.t`, data_col => 'v', TIMESTAMP_COL => 'ts', id_cols => ['a', 'b'], horizon => 30) " +
		"JOIN AI.DETECT_ANOMALIES((SELECT * FROM d.h), (SELECT * FROM d.t), data_col => 'v', timestamp_col => 'ts') USING (ts)"
	calls, code, msg := findTimesFMCalls(text)
	if code != 0 || len(calls) != 2 {
		t.Fatalf("= %v %d %s", calls, code, msg)
	}
	c := calls[0]
	if c.fn != "FORECAST" || len(c.inputs) != 1 || c.inputs[0] != "SELECT * FROM `p`.`d`.`t`" ||
		c.named["data_col"] != "'v'" || c.named["timestamp_col"] != "'ts'" || c.named["id_cols"] != "['a', 'b']" || c.named["horizon"] != "30" {
		t.Errorf("AI.FORECAST = %+v", c)
	}
	if text[c.start:c.end] != text[strings.Index(text, "AI.FORECAST"):strings.Index(text, " JOIN")] {
		t.Errorf("the call's span is %q", text[c.start:c.end])
	}
	d := calls[1]
	if d.fn != "DETECT_ANOMALIES" || len(d.inputs) != 2 || d.inputs[0] != "SELECT * FROM d.h" || d.inputs[1] != "SELECT * FROM d.t" {
		t.Errorf("AI.DETECT_ANOMALIES = %+v", d)
	}
	// ML.FORECAST and AI.GENERATE are not TimesFM's.
	if calls, _, _ := findTimesFMCalls("SELECT * FROM ML.FORECAST(MODEL d.m), AI.GENERATE('x')"); len(calls) != 0 {
		t.Errorf("found %v", calls)
	}
	for in, want := range map[string]string{
		"SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', colour => 'red')":                   "Unknown argument colour of AI.FORECAST",
		"SELECT * FROM AI.FORECAST(TABLE t, horizon => 1, horizon => 2)":                         "given its horizon argument twice",
		"SELECT * FROM AI.FORECAST(data_col => 'v', TABLE t)":                                    "takes its input data first",
		"SELECT * FROM AI.FORECAST(t, data_col => 'v')":                                          "must be TABLE table_name or a query in parentheses",
		"SELECT * FROM AI.EVALUATE(TABLE h, TABLE a, label_col => 'y', n_ensembles => 4)":        "",
		"SELECT * FROM AI.DETECT_ANOMALIES(TABLE h, data_col => 'v', target_last_n_points => 3)": "",
	} {
		_, code, msg := findTimesFMCalls(in)
		if want == "" && code != 0 || want != "" && (code != 400 || !strings.Contains(msg, want)) {
			t.Errorf("%s = %d %q, want %q", in, code, msg, want)
		}
	}
}

// TestTimesFMInputCTEs: an input that names one of the statement's common
// table expressions reads it, as Google's examples' TABLE citibike_trips.
func TestTimesFMInputCTEs(t *testing.T) {
	text := "WITH a AS (SELECT 1 AS x), `b` AS (SELECT * FROM a) SELECT * FROM AI.FORECAST(TABLE b, data_col => 'x', timestamp_col => 't')"
	ctes := ctePrefix(text, strings.Index(text, "AI.FORECAST"))
	if len(ctes) != 2 || ctes[0] != "a AS (SELECT 1 AS x)" || ctes[1] != "`b` AS (SELECT * FROM a)" {
		t.Fatalf("ctes = %q", ctes)
	}
	if got := withCTEs(ctes, "SELECT * FROM `b`"); got != "WITH a AS (SELECT 1 AS x), `b` AS (SELECT * FROM a) SELECT * FROM `b`" {
		t.Errorf("= %s", got)
	}
	if got := withCTEs(ctes[:1], "WITH c AS (SELECT 2) SELECT * FROM c"); got != "WITH a AS (SELECT 1 AS x), c AS (SELECT 2) SELECT * FROM c" {
		t.Errorf("merged = %s", got)
	}
	// A call inside a CTE sees only those before it.
	text = "WITH a AS (SELECT 1), f AS (SELECT * FROM AI.FORECAST(TABLE a, data_col => 'x', timestamp_col => 't')) SELECT * FROM f"
	if ctes := ctePrefix(text, strings.Index(text, "AI.FORECAST")); len(ctes) != 1 {
		t.Errorf("ctes = %q", ctes)
	}
	if ctes := ctePrefix("SELECT 1", 0); ctes != nil || withCTEs(nil, "SELECT 1") != "SELECT 1" {
		t.Errorf("no WITH: %q", ctes)
	}
}

// TestTimesFMFrequency: calendar months when every interval is a whole
// number of them, else the median interval; the step of a later point.
func TestTimesFMFrequency(t *testing.T) {
	at := func(s string) int64 {
		tm, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return tm.UnixMicro()
	}
	monthly := frequencyOf([]int64{at("2024-01-15 00:00"), at("2024-02-15 00:00"), at("2024-03-15 00:00"), at("2024-04-15 00:00")})
	if monthly.months != 1 || time.UnixMicro(monthly.at(at("2024-04-15 00:00"), 2)).UTC().Format("2006-01-02") != "2024-06-15" {
		t.Errorf("monthly = %+v", monthly)
	}
	if k := monthly.stepOf(at("2024-04-15 00:00"), at("2024-07-15 00:00")); k != 3 {
		t.Errorf("stepOf = %d", k)
	}
	hourly := frequencyOf([]int64{at("2024-01-01 00:00"), at("2024-01-01 01:00"), at("2024-01-01 03:00"), at("2024-01-01 04:00")})
	if hourly.months != 0 || hourly.step != int64(time.Hour/time.Microsecond) {
		t.Errorf("hourly = %+v", hourly)
	}
	if k := hourly.stepOf(at("2024-01-01 04:00"), at("2024-01-01 09:00")); k != 5 {
		t.Errorf("stepOf = %d", k)
	}
	// Month ends are not calendar-monthly: the 31st has no AddDate image.
	if f := frequencyOf([]int64{at("2024-01-31 00:00"), at("2024-03-02 00:00")}); f.months != 0 {
		t.Errorf("month ends = %+v", f)
	}
	if f := frequencyOf([]int64{at("2024-01-01 00:00")}); f.step != int64(24*time.Hour/time.Microsecond) {
		t.Errorf("one point = %+v", f)
	}
}

// TestTimesFMInterval: the deciles interpolated inside p10 … p90, the
// normal's quantiles past them; a normal forecast's 95% interval is
// median ± 1.96σ.
func TestTimesFMInterval(t *testing.T) {
	sd := 2.0
	fc := tfForecast{point: []float64{10}}
	for i := range fc.deciles {
		p := float64(i+1) / 10
		fc.deciles[i] = []float64{10 + math.Sqrt2*math.Erfinv(2*p-1)*sd}
	}
	lo, hi := fc.interval(0, 0.95)
	if math.Abs(lo-(10-1.959964*sd)) > 1e-4 || math.Abs(hi-(10+1.959964*sd)) > 1e-4 {
		t.Errorf("95%% = [%v, %v]", lo, hi)
	}
	lo, hi = fc.interval(0, 0.8)
	if lo != fc.deciles[0][0] || hi != fc.deciles[8][0] {
		t.Errorf("80%% = [%v, %v], want p10 and p90", lo, hi)
	}
	if lo, hi := fc.interval(0, 0); lo != 10 || hi != 10 {
		t.Errorf("0%% = [%v, %v]", lo, hi)
	}
	lo, _ = fc.interval(0, 0.5)
	if want := fc.deciles[1][0] + 0.5*(fc.deciles[2][0]-fc.deciles[1][0]); math.Abs(lo-want) > 1e-12 {
		t.Errorf("p25 = %v, want %v", lo, want)
	}
	if s := fc.spread(0, 20); math.Abs(s-sd) > 1e-9 {
		t.Errorf("spread = %v", s)
	}
}

// TestTimesFMIDLiterals: the id columns' values as literals of their
// types, arrays from TO_JSON_STRING.
func TestTimesFMIDLiterals(t *testing.T) {
	str := func(s string) *string { return &s }
	ids := []tfIDCol{{"s", "STRING"}, {"n", "INT64"}, {"as", "ARRAY<STRING>"}, {"an", "ARRAY<INT64>"}, {"z", "STRING"}}
	s := &tfSeries{id: []*string{str("o'k"), str("7"), str(`["a","b"]`), str(`[1,"9007199254740993"]`), nil}}
	if got, want := tfIDSQL(ids, s), `'o\'k', 7, ARRAY<STRING>['a', 'b'], ARRAY<INT64>[1, 9007199254740993], CAST(NULL AS STRING), `; got != want {
		t.Errorf("= %s\nwant %s", got, want)
	}
	if got := tfIDDecl(ids[:2]); got != "`s` STRING, `n` INT64, " {
		t.Errorf("decl = %s", got)
	}
	a := &tfSeries{id: []*string{str("10")}}
	b := &tfSeries{id: []*string{str("9")}}
	if !tfKeyLess(b, a, []tfIDCol{{"n", "INT64"}}) || tfKeyLess(b, a, []tfIDCol{{"s", "STRING"}}) {
		t.Error("INT64 ids are not ordered as numbers")
	}
}

// TestTimesFMClient: the series go to the broker as the runtime's
// instances, with a context only when context_window named one, and its
// answer is read back; without a broker, 501.
func TestTimesFMClient(t *testing.T) {
	if _, code, msg := (front{}).timesFM(context.Background(), []tfRequest{{input: []float64{1}, horizon: 1}}); code != 501 || !strings.Contains(msg, "TimesFM") {
		t.Errorf("no broker = %d %s", code, msg)
	}
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/timesfm:forecast" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Instances []map[string]any `json:"instances"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		got = append(got, body.Instances...)
		var preds []map[string][]float64
		for _, in := range body.Instances {
			h := int(in["horizon"].(float64))
			p := map[string][]float64{"point_forecast": make([]float64, h)}
			for j := 1; j <= 9; j++ {
				p["p"+string(rune('0'+j))+"0"] = make([]float64, h)
			}
			preds = append(preds, p)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"predictions": preds})
	}))
	defer srv.Close()
	f := front{timesfm: srv.URL}
	var reqs []tfRequest
	for i := 0; i < 70; i++ {
		reqs = append(reqs, tfRequest{input: []float64{1, math.NaN(), 3}, horizon: 2 + i%3})
	}
	reqs[0].context = 128
	out, code, msg := f.timesFM(context.Background(), reqs)
	if code != 0 || len(out) != 70 || len(out[1].point) != 3 || len(out[1].deciles[8]) != 3 {
		t.Fatalf("= %d %s %d", code, msg, len(out))
	}
	if len(got) != 70 || got[0]["context"] != float64(128) || got[1]["context"] != nil {
		t.Errorf("instances = %v", got[:2])
	}
	if in := got[0]["input"].([]any); in[1] != nil || in[2] != float64(3) {
		t.Errorf("input = %v, want NULL as null", in)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"TimesFM did not become ready"}`)
	}))
	defer bad.Close()
	if _, code, msg := (front{timesfm: bad.URL}).timesFM(context.Background(), reqs[:1]); code != 503 || !strings.Contains(msg, "did not become ready") {
		t.Errorf("unready = %d %s", code, msg)
	}
}

// TestTimesFMHistory: at most the context window's latest points, 15,360
// with none.
func TestTimesFMHistory(t *testing.T) {
	data := make([]float64, 20000)
	for i := range data {
		data[i] = float64(i)
	}
	if h := tfHistory(data, 0); len(h) != 15360 || h[0] != 20000-15360 {
		t.Errorf("default = %d", len(h))
	}
	if h := tfHistory(data, 64); len(h) != 64 || h[63] != 19999 {
		t.Errorf("64 = %d", len(h))
	}
	if h := tfHistory(data[:10], 64); len(h) != 10 {
		t.Errorf("short = %d", len(h))
	}
}

// TestTimesFMArguments: the model and context_window checks, the
// gated forms' 501 on a front with no broker (#2295, aiforecast3_test.go
// has the rest), and the documented ranges.
func TestTimesFMArguments(t *testing.T) {
	check := func(sql string, wantCode int, want string) {
		t.Helper()
		calls, code, msg := findTimesFMCalls(sql)
		if code != 0 || len(calls) != 1 {
			t.Fatalf("%s: %d %s", sql, code, msg)
		}
		_, code, msg = (front{}).timesFMSubquery(httptest.NewRequest(http.MethodPost, "/", nil), queryOptions{}, calls[0], nil)
		if code != wantCode || !strings.Contains(msg, want) {
			t.Errorf("%s = %d %q, want %d %q", sql, code, msg, wantCode, want)
		}
	}
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', model => 'TimesFM 3.0')", 501, "has no --timesfm")
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', model => 'TimesFM 9')", 400, "Invalid model")
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', context_window => 100)", 400, "Invalid context_window 100")
	check("SELECT * FROM AI.FORECAST(TABLE t, target_cols => ['a'], timestamp_col => 't', model => 'TimesFM 3.0')", 501, "multivariate AI.FORECAST runs on a model")
	check("SELECT * FROM AI.EVALUATE(TABLE a, TABLE b, label_col => 'y')", 501, "AI.EVALUATE with TabFM (label_col) runs on a model")
	check("SELECT * FROM AI.FORECAST(TABLE t, timestamp_col => 't')", 400, "requires the data_col argument")
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => v, timestamp_col => 't')", 400, "must be a STRING literal")
	check("SELECT * FROM AI.FORECAST(TABLE t, TABLE u, data_col => 'v', timestamp_col => 't')", 400, "takes one input")
	check("SELECT * FROM AI.EVALUATE(TABLE t, data_col => 'v', timestamp_col => 't')", 400, "the history data and the actual data")
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', horizon => 0)", 400, "from 1 to 10,000")
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', horizon => 10001)", 400, "from 1 to 10,000")
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', confidence_level => 1.0)", 400, "less than 1")
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', horizon => 3, forecast_end_timestamp => TIMESTAMP '2030-01-01')", 400, "both horizon and forecast_end_timestamp")
	check("SELECT * FROM AI.FORECAST(TABLE t, data_col => 'v', timestamp_col => 't', output_historical_time_series => 1)", 400, "TRUE or FALSE")
	check("SELECT * FROM AI.DETECT_ANOMALIES(TABLE t, data_col => 'v', timestamp_col => 't')", 400, "requires target data")
	check("SELECT * FROM AI.DETECT_ANOMALIES(TABLE t, TABLE u, data_col => 'v', timestamp_col => 't', target_last_n_points => 2)", 400, "with target data")
	check("SELECT * FROM AI.DETECT_ANOMALIES(TABLE t, data_col => 'v', timestamp_col => 't', target_last_n_points => 10001)", 400, "from 1 to 10,000")
	check("SELECT * FROM AI.DETECT_ANOMALIES(TABLE t, data_col => 'v', timestamp_col => 't', target_last_n_points => 2, anomaly_prob_threshold => -0.1)", 400, "at least 0")
	check("SELECT * FROM AI.EVALUATE(TABLE t, TABLE u, data_col => 'v', timestamp_col => 't', horizon => 10001)", 400, "from 1 to 10,000")
}
