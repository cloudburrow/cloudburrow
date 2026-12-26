//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/googleapi"
)

// EnvTimesFM, when set, runs TestBigQueryAIForecast2293: its instance
// starts BigQuery's TimesFM on its cluster the first time, whose pod
// installs PyTorch's CPU build and timesfm and downloads TimesFM 2.5's
// 925 MB checkpoint (google/timesfm-2.5-200m-pytorch, Apache-2.0, public)
// anonymously from Hugging Face.
const EnvTimesFM = "CLOUDBURROW_TEST_TIMESFM"

// TestBigQueryAIForecast2293 (#2293): BigQuery's AI.FORECAST,
// AI.DETECT_ANOMALIES and AI.EVALUATE through the official Go client
// (cloud.google.com/go/bigquery), with no model or endpoint of the
// user's: the instance's own TimesFM 2.5 answers them, started on the
// first call. Two daily series of a weekly pattern, a (10 + day mod 7)
// and b (100 + 5 · day mod 7), in a table:
//
//   - AI.FORECAST over Google's example's shape (TABLE of a WITH clause's
//     query, id_cols, horizon 14) answers the documented columns, a row a
//     day after each series' last, near the pattern, inside its 95%
//     interval, with an empty status; a confidence_level of 0.5 narrows
//     the interval around the same values; output_historical_time_series
//     gives the history rows (their data, NULL bounds) and then the
//     forecast's; forecast_end_timestamp gives each series its own
//     horizon; a horizon of 2,000 (past the quantile head's 1,024) gives
//     2,000 rows; a series of two points answers "The time series data is
//     too short.";
//   - AI.DETECT_ANOMALIES flags a spike of the target's, and answers the
//     same with target_last_n_points, target_start_timestamp and a target
//     query;
//   - AI.EVALUATE's metrics are the errors of AI.FORECAST's forecast of the
//     same history against the actual points;
//   - TimesFM 3.0 is 501 (its licence is not accepted: #2295,
//     TestBigQueryGatedModels2295) and a horizon of 10,001 400, before
//     anything runs;
//   - the console's BigQuery Studio query editor runs AI.FORECAST, and so
//     does bq query, when the pinned tools are there.
//
// covers: bigquery.jobs.query, bigquery.jobs.insert
func TestBigQueryAIForecast2293(t *testing.T) {
	if os.Getenv(EnvTimesFM) == "" {
		t.Skipf("%s is not set: the instance would start TimesFM and download its 925 MB checkpoint", EnvTimesFM)
	}
	h := New(t)
	c, project := bigqueryClient(t, h)
	// The first call starts TimesFM on the cluster.
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	ds := mlDataset(t, h, c, map[string]string{
		"daily": "SELECT DATE_ADD(DATE '2024-01-01', INTERVAL n DAY) AS d, id, " +
			"CAST(IF(id = 'a', 10 + MOD(n, 7), 100 + 5 * MOD(n, 7)) AS FLOAT64) AS v " +
			"FROM UNNEST(GENERATE_ARRAY(0, 83)) AS n, UNNEST(['a', 'b']) AS id",
	})
	table := "`" + ds + ".daily`"
	pattern := func(id string, day int) float64 {
		if id == "a" {
			return float64(10 + day%7)
		}
		return float64(100 + 5*(day%7))
	}
	last := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 83)

	// Google's example's shape: TABLE of a common table expression.
	fc := mlQueryIn(t, ctx, c, "WITH series AS (SELECT d, id, v FROM "+table+") "+
		"SELECT * FROM AI.FORECAST(TABLE series, data_col => 'v', timestamp_col => 'd', id_cols => ['id'], horizon => 14) "+
		"ORDER BY id, forecast_timestamp")
	if len(fc) != 28 {
		t.Fatalf("AI.FORECAST answered %d rows, want 14 a series: %v", len(fc), fc)
	}
	values := map[string]float64{}
	for i, r := range fc {
		id, k := []string{"a", "b"}[i/14], i%14
		ts, _ := r["forecast_timestamp"].(time.Time)
		v, _ := r["forecast_value"].(float64)
		lo, _ := r["prediction_interval_lower_bound"].(float64)
		hi, _ := r["prediction_interval_upper_bound"].(float64)
		want := pattern(id, 84+k)
		tol := 1.5
		if id == "b" {
			tol = 7.5
		}
		if r["id"] != id || !ts.Equal(last.AddDate(0, 0, k+1)) || math.Abs(v-want) > tol || !(lo <= v && v <= hi) ||
			!near(r["confidence_level"], 0.95, 1e-12) || r["ai_forecast_status"] != "" || len(r) != 7 {
			t.Errorf("AI.FORECAST row %d: %v; want %s's day %d near %v", i, r, id, 84+k, want)
		}
		values[fmt.Sprint(id, k)] = v
	}
	narrow := mlQueryIn(t, ctx, c, "SELECT * FROM AI.FORECAST(TABLE "+table+", data_col => 'v', timestamp_col => 'd', id_cols => ['id'], "+
		"horizon => 14, confidence_level => 0.5) ORDER BY id, forecast_timestamp")
	if len(narrow) != 28 {
		t.Fatalf("confidence_level 0.5: %d rows", len(narrow))
	}
	for i, r := range narrow {
		id, k := []string{"a", "b"}[i/14], i%14
		w95 := fc[i]["prediction_interval_upper_bound"].(float64) - fc[i]["prediction_interval_lower_bound"].(float64)
		w50 := r["prediction_interval_upper_bound"].(float64) - r["prediction_interval_lower_bound"].(float64)
		if !near(r["forecast_value"], values[fmt.Sprint(id, k)], 1e-9) || !(w50 < w95) || !near(r["confidence_level"], 0.5, 1e-12) {
			t.Errorf("confidence_level 0.5 row %d: %v; want the same value %v, an interval narrower than %v", i, r, values[fmt.Sprint(id, k)], w95)
		}
	}

	hist := mlQueryIn(t, ctx, c, "SELECT * FROM AI.FORECAST((SELECT d, v FROM "+table+" WHERE id = 'a'), data_col => 'v', timestamp_col => 'd', "+
		"horizon => 3, output_historical_time_series => TRUE) ORDER BY time_series_timestamp")
	if len(hist) != 87 {
		t.Fatalf("output_historical_time_series: %d rows, want 84 history and 3 forecast", len(hist))
	}
	for i, r := range hist {
		typ := "history"
		if i >= 84 {
			typ = "forecast"
		}
		ts, _ := r["time_series_timestamp"].(time.Time)
		if r["time_series_type"] != typ || !ts.Equal(time.Date(2024, 1, 1+i, 0, 0, 0, 0, time.UTC)) || r["ai_forecast_status"] != "" {
			t.Errorf("history row %d: %v", i, r)
			continue
		}
		if typ == "history" && (!near(r["time_series_data"], pattern("a", i), 1e-12) || r["prediction_interval_lower_bound"] != nil ||
			r["prediction_interval_upper_bound"] != nil) {
			t.Errorf("history row %d: %v; want its data and no interval", i, r)
		}
		if typ == "forecast" && (!near(r["time_series_data"], values[fmt.Sprint("a", i-84)], 1e-9) || r["prediction_interval_lower_bound"] == nil) {
			t.Errorf("forecast row %d: %v; want %v", i, r, values[fmt.Sprint("a", i-84)])
		}
	}

	// forecast_end_timestamp: a's history ends 7 days before b's.
	end := mlQueryIn(t, ctx, c, "SELECT id, COUNT(*) AS n, MAX(forecast_timestamp) AS m FROM AI.FORECAST("+
		"(SELECT * FROM "+table+" WHERE id = 'b' OR d <= DATE '2024-03-17'), data_col => 'v', timestamp_col => 'd', id_cols => ['id'], "+
		"forecast_end_timestamp => TIMESTAMP '2024-03-30') GROUP BY id ORDER BY id")
	if len(end) != 2 || end[0]["n"] != int64(13) || end[1]["n"] != int64(6) {
		t.Errorf("forecast_end_timestamp: %v; want 13 days for a and 6 for b", end)
	}
	long := mlQueryIn(t, ctx, c, "SELECT COUNT(*) AS n, COUNTIF(prediction_interval_lower_bound <= forecast_value AND "+
		"forecast_value <= prediction_interval_upper_bound) AS inside FROM AI.FORECAST((SELECT d, v FROM "+table+" WHERE id = 'a'), "+
		"data_col => 'v', timestamp_col => 'd', horizon => 2000)")
	if len(long) != 1 || long[0]["n"] != int64(2000) || long[0]["inside"] != int64(2000) {
		t.Errorf("horizon 2000: %v", long)
	}
	short := mlQueryIn(t, ctx, c, "SELECT * FROM AI.FORECAST((SELECT 'z' AS id, DATE '2024-01-01' AS d, 1.0 AS v UNION ALL "+
		"SELECT 'z', DATE '2024-01-02', 2.0), data_col => 'v', timestamp_col => 'd', id_cols => ['id'])")
	if len(short) != 1 || short[0]["ai_forecast_status"] != "The time series data is too short." || short[0]["forecast_value"] != nil {
		t.Errorf("a series of two points: %v", short)
	}

	// AI.DETECT_ANOMALIES: a spike on the series' 80th day.
	spiked := "(SELECT d, IF(d = DATE '2024-03-21', v + 40, v) AS v FROM " + table + " WHERE id = 'a')"
	cols := "SELECT time_series_timestamp, time_series_data, is_anomaly, lower_bound, upper_bound, anomaly_probability, ai_detect_anomalies_status FROM "
	byN := mlQueryIn(t, ctx, c, cols+"AI.DETECT_ANOMALIES("+spiked+", data_col => 'v', timestamp_col => 'd', target_last_n_points => 8, "+
		"anomaly_prob_threshold => 0.99) ORDER BY time_series_timestamp")
	if len(byN) != 8 {
		t.Fatalf("AI.DETECT_ANOMALIES: %d rows, want the 8 target points: %v", len(byN), byN)
	}
	for i, r := range byN {
		ts, _ := r["time_series_timestamp"].(time.Time)
		spike := ts.Equal(time.Date(2024, 3, 21, 0, 0, 0, 0, time.UTC))
		p, _ := r["anomaly_probability"].(float64)
		if !ts.Equal(time.Date(2024, 3, 17+i, 0, 0, 0, 0, time.UTC)) || r["ai_detect_anomalies_status"] != "" || r["lower_bound"] == nil ||
			r["lower_bound"].(float64) > r["upper_bound"].(float64) || p < 0 || p > 1 || (spike && (r["is_anomaly"] != true || p < 0.999)) ||
			r["is_anomaly"] != (p > 0.99) {
			t.Errorf("AI.DETECT_ANOMALIES row %d: %v", i, r)
		}
	}
	byStart := mlQueryIn(t, ctx, c, cols+"AI.DETECT_ANOMALIES("+spiked+", data_col => 'v', timestamp_col => 'd', "+
		"target_start_timestamp => TIMESTAMP '2024-03-17', anomaly_prob_threshold => 0.99) ORDER BY time_series_timestamp")
	byTarget := mlQueryIn(t, ctx, c, cols+"AI.DETECT_ANOMALIES((SELECT * FROM "+spiked+" WHERE d < DATE '2024-03-17'), "+
		"(SELECT * FROM "+spiked+" WHERE d >= DATE '2024-03-17'), data_col => 'v', timestamp_col => 'd', anomaly_prob_threshold => 0.99) "+
		"ORDER BY time_series_timestamp")
	for name, rows := range map[string][]map[string]bigquery.Value{"target_start_timestamp": byStart, "a target query": byTarget} {
		if len(rows) != len(byN) {
			t.Errorf("%s: %d rows, want %d", name, len(rows), len(byN))
			continue
		}
		for i := range rows {
			if !near(rows[i]["anomaly_probability"], byN[i]["anomaly_probability"].(float64), 1e-9) || rows[i]["is_anomaly"] != byN[i]["is_anomaly"] {
				t.Errorf("%s row %d: %v; want %v", name, i, rows[i], byN[i])
			}
		}
	}

	// AI.EVALUATE: the errors of the same forecast against the actual.
	split := "DATE '2024-03-11'"
	ev := mlQueryIn(t, ctx, c, "SELECT * FROM AI.EVALUATE((SELECT * FROM "+table+" WHERE d < "+split+"), (SELECT * FROM "+table+" WHERE d >= "+split+"), "+
		"data_col => 'v', timestamp_col => 'd', id_cols => ['id']) ORDER BY id")
	ref := mlQueryIn(t, ctx, c, "SELECT id, forecast_value FROM AI.FORECAST((SELECT * FROM "+table+" WHERE d < "+split+"), data_col => 'v', "+
		"timestamp_col => 'd', id_cols => ['id'], horizon => 14) ORDER BY id, forecast_timestamp")
	if len(ev) != 2 || len(ref) != 28 {
		t.Fatalf("AI.EVALUATE: %v; AI.FORECAST: %d rows", ev, len(ref))
	}
	for s, r := range ev {
		id := []string{"a", "b"}[s]
		var ae, se float64
		for k := 0; k < 14; k++ {
			e := pattern(id, 70+k) - ref[s*14+k]["forecast_value"].(float64)
			ae, se = ae+math.Abs(e), se+e*e
		}
		if r["id"] != id || !near(r["mean_absolute_error"], ae/14, 1e-9) || !near(r["mean_squared_error"], se/14, 1e-9) ||
			!near(r["root_mean_squared_error"], math.Sqrt(se/14), 1e-9) || r["mean_absolute_percentage_error"] == nil ||
			r["symmetric_mean_absolute_percentage_error"] == nil || r["mean_absolute_scaled_error"] == nil || r["ai_evaluate_status"] != "" {
			t.Errorf("AI.EVALUATE %s: %v; want MAE %v, MSE %v", id, r, ae/14, se/14)
		}
	}

	// Refused before anything runs.
	for sql, want := range map[string]int{
		"SELECT * FROM AI.FORECAST(TABLE " + table + ", data_col => 'v', timestamp_col => 'd', model => 'TimesFM 3.0')": http.StatusNotImplemented,
		"SELECT * FROM AI.FORECAST(TABLE " + table + ", data_col => 'v', timestamp_col => 'd', horizon => 10001)":       http.StatusBadRequest,
	} {
		it, err := c.Query(sql).Read(ctx)
		if err == nil {
			var row []bigquery.Value
			err = it.Next(&row)
		}
		var ge *googleapi.Error
		if !errors.As(err, &ge) || ge.Code != want {
			t.Errorf("%s: %v, want HTTP %d", sql, err, want)
		}
	}

	sql := "SELECT id, forecast_timestamp, forecast_value FROM AI.FORECAST(TABLE " + table + ", data_col => 'v', timestamp_col => 'd', " +
		"id_cols => ['id'], horizon => 2) ORDER BY id, forecast_timestamp"
	t.Run("console", func(t *testing.T) {
		h := h.For(t)
		if strings.TrimSpace(os.Getenv(EnvConsole)) == "" {
			t.Skipf("%s is not set", EnvConsole)
		}
		body, _ := json.Marshal(map[string]any{"Path": []string{ds}, "Statement": sql})
		var result struct{ Listing consoleListing }
		consoleJSON(t, consoleAddr(t, h), http.MethodPost, "/api/query/bigquery?project="+url.QueryEscape(project), string(body), &result)
		var got []string
		for _, r := range result.Listing.Items {
			got = append(got, r.Name)
		}
		if strings.Join(got, ",") != "a,a,b,b" || len(result.Listing.Items) != 4 || result.Listing.Items[0].Fields["forecast_value"] == "" {
			t.Errorf("the console's query editor answered %+v", result.Listing)
		}
	})
	t.Run("bq", func(t *testing.T) {
		h := h.For(t)
		endpoint := strings.TrimSuffix(h.Endpoint(EnvBigQuery), "/")
		b := newBqSession(t, nil, "--api", endpoint, "--project_id", project, bqToken(t))
		out := b.must("query", "--nouse_legacy_sql", "--format=json", sql)
		var rows []map[string]string
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil || len(rows) != 4 || rows[0]["id"] != "a" || rows[3]["id"] != "b" ||
			rows[0]["forecast_value"] == "" {
			t.Errorf("bq query printed %v (%v): %s", rows, err, out)
		}
	})
}
