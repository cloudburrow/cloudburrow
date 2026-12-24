//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

// EnvGatedModelFixture, set for `up` and for the test, runs
// TestBigQueryGatedModels2295's fixture subtests: the instance's broker
// serves a fake hub of bytes that are not the checkpoints and answers the
// fixture's headers (internal/modelgarden's FixtureEnv). It accepts no
// licence: no test ever sets --accept-timesfm-noncommercial-terms,
// --accept-tabfm-noncommercial-terms or their variables, nor sends the
// console's acceptance header (test/repo's gatedterms2295_test.go), and
// nothing downloads google/timesfm-3.0-pytorch or google/tabfm-*-pytorch.
const EnvGatedModelFixture = "CLOUDBURROW_TEST_GATED_MODEL_FIXTURE"

// The fixture's request headers (internal/modelgarden's gatedmodels.go).
const (
	gatedFixtureAcceptHeader = "X-CloudBurrow-Test-Fixture-Accept"
	gatedFixtureModelHeader  = "X-CloudBurrow-Test-Fixture-Model"
)

// headerTransport adds its headers to every request.
type headerTransport struct {
	base http.RoundTripper
	h    map[string]string
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.h {
		r.Header.Set(k, v)
	}
	return t.base.RoundTrip(r)
}

// bigqueryClientWith is bigqueryClient sending headers with every call.
func bigqueryClientWith(t *testing.T, h *Harness, project string, headers map[string]string) *bigquery.Client {
	t.Helper()
	c, err := bigquery.NewClient(h.Context(), project, option.WithEndpoint(h.Endpoint(EnvBigQuery)),
		option.WithHTTPClient(&http.Client{Transport: headerTransport{base: instanceRoundTripper{}, h: headers}}))
	if err != nil {
		t.Fatalf("bigquery.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// gatedQuery runs sql and returns its schema and rows, or its error.
func gatedQuery(ctx context.Context, c *bigquery.Client, sql string) (bigquery.Schema, []map[string]bigquery.Value, error) {
	it, err := c.Query(sql).Read(ctx)
	if err != nil {
		return nil, nil, err
	}
	var rows []map[string]bigquery.Value
	for {
		row := map[string]bigquery.Value{}
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			return it.Schema, rows, nil
		}
		if err != nil {
			return nil, nil, err
		}
		rows = append(rows, row)
	}
}

// schemaOf is a schema as "name TYPE" and a RECORD's fields in brackets.
func schemaOf(s bigquery.Schema) string {
	var parts []string
	for _, f := range s {
		p := f.Name + " " + string(f.Type)
		if f.Type == bigquery.RecordFieldType {
			p += "<" + schemaOf(f.Schema) + ">"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

// TestBigQueryGatedModels2295 (#2295): BigQuery's forms that run on models
// published under non-commercial licences only the end user may accept —
// model => 'TimesFM 3.0', multivariate AI.FORECAST (target_cols,
// past_covariate_cols, future_covariate_cols) and AI.EVALUATE's TabFM
// form (label_col, n_ensembles) — through the official Go client
// (cloud.google.com/go/bigquery):
//
//   - without the user's acceptance each answers HTTP 501 naming its
//     licence, that it forbids production and commercial use, the `up`
//     flag, its variable and the console's checkbox, before anything
//     runs, while TimesFM 2.5's argument checks still answer 400;
//   - on the fixture instance (EnvGatedModelFixture), the fixture's
//     acceptance is recorded (`cloudburrow status --format json`'s
//     bigquery_model_terms) and the model's download is attempted, from
//     the fake hub, and refused by the pinned hash: the query's job fails
//     naming the file that failed its pin; a query without the fixture's
//     header is refused still;
//   - with the fixture's stub model (never the real files), multivariate
//     AI.FORECAST over Google's example's shape (two targets, a past and a
//     future covariate, NULL targets on the dates to forecast) answers
//     Google's columns — the id, the timestamp under its own name, a
//     STRUCT<value, prediction_interval_lower_bound,
//     prediction_interval_upper_bound> a target, time_series_type,
//     confidence_level, ai_forecast_status — a row per date to forecast;
//     univariate AI.FORECAST and AI.DETECT_ANOMALIES with model =>
//     'TimesFM 3.0' answer their documented columns; and AI.EVALUATE's
//     TabFM form answers regression's six metrics for a numeric label and
//     classification's four for a STRING one.
//
// The real models' values are UNVERIFIED (docs/gaps.md; re-read 2026-12-01).
//
// covers: bigquery.jobs.query, bigquery.jobs.insert
func TestBigQueryGatedModels2295(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	ds := mlDataset(t, h, c, map[string]string{
		// Google's covariate example's shape: two stations, 33 days of
		// trips and temperature, 7 more days of holidays only.
		"trips": "SELECT TIMESTAMP_ADD(TIMESTAMP '2024-01-01', INTERVAL n DAY) AS d, s AS station, " +
			"IF(n < 33, 100 + 10 * MOD(n, 7) + IF(s = 'b', 50, 0), NULL) AS num_trips, " +
			"IF(n < 33, CAST(60 + 5 * MOD(n, 7) AS FLOAT64), NULL) AS subscriber_trips, " +
			"IF(n < 33, CAST(15 + MOD(n, 5) AS FLOAT64), NULL) AS temp, IF(MOD(n, 7) = 6, 1, 0) AS holiday " +
			"FROM UNNEST(GENERATE_ARRAY(0, 39)) AS n, UNNEST(['a', 'b']) AS s",
		"penguins": "SELECT ['Adelie', 'Gentoo', 'Chinstrap'][OFFSET(MOD(n, 3))] AS species, CAST(180 + MOD(n * 7, 40) AS FLOAT64) AS flipper_length_mm, " +
			"CAST(3000 + 50 * MOD(n * 11, 60) AS FLOAT64) AS body_mass_g, IF(MOD(n, 2) = 0, 'MALE', 'FEMALE') AS sex " +
			"FROM UNNEST(GENERATE_ARRAY(0, 59)) AS n",
	})
	trips, penguins := "`"+ds+".trips`", "`"+ds+".penguins`"
	multivariate := "SELECT * FROM AI.FORECAST(TABLE " + trips + ", target_cols => ['num_trips', 'subscriber_trips'], timestamp_col => 'd', " +
		"model => 'TimesFM 3.0', id_cols => ['station'], past_covariate_cols => ['temp'], future_covariate_cols => ['holiday']) " +
		"ORDER BY station, d"
	univariate := "SELECT * FROM AI.FORECAST((SELECT d, station, num_trips FROM " + trips + " WHERE num_trips IS NOT NULL), " +
		"data_col => 'num_trips', timestamp_col => 'd', id_cols => ['station'], model => 'TimesFM 3.0', horizon => 4) ORDER BY station, forecast_timestamp"
	anomalies := "SELECT * FROM AI.DETECT_ANOMALIES((SELECT d, station, num_trips FROM " + trips + " WHERE num_trips IS NOT NULL), " +
		"data_col => 'num_trips', timestamp_col => 'd', id_cols => ['station'], model => 'TimesFM 3.0', target_last_n_points => 3)"
	tabReg := "SELECT * FROM AI.EVALUATE((SELECT * FROM " + penguins + " WHERE MOD(CAST(flipper_length_mm AS INT64), 4) != 0), " +
		"(SELECT * FROM " + penguins + " WHERE MOD(CAST(flipper_length_mm AS INT64), 4) = 0), label_col => 'body_mass_g')"
	tabCls := "SELECT * FROM AI.EVALUATE((SELECT * FROM " + penguins + " WHERE MOD(CAST(flipper_length_mm AS INT64), 4) != 0), " +
		"(SELECT * FROM " + penguins + " WHERE MOD(CAST(flipper_length_mm AS INT64), 4) = 0), label_col => 'sex', n_ensembles => 2)"

	refused := func(t *testing.T, c *bigquery.Client, sql, key string) {
		t.Helper()
		_, _, err := gatedQuery(ctx, c, sql)
		var ge *googleapi.Error
		if !errors.As(err, &ge) || ge.Code != http.StatusNotImplemented {
			t.Errorf("%s: %v, want HTTP 501", sql, err)
			return
		}
		licence := map[string]string{"timesfm": "TimesFM Non-Commercial License v1.0", "tabfm": "TabFM Non-Commercial License v1.0"}[key]
		for _, want := range []string{licence, "forbids production and commercial use", "--accept-" + key + "-noncommercial-terms",
			"CLOUDBURROW_ACCEPT_" + strings.ToUpper(key) + "_NONCOMMERCIAL_TERMS", "Query settings", "Nothing was run or downloaded"} {
			if !strings.Contains(ge.Message, want) {
				t.Errorf("%s: %q does not name %q", sql, ge.Message, want)
			}
		}
	}
	t.Run("refused", func(t *testing.T) {
		for sql, key := range map[string]string{multivariate: "timesfm", univariate: "timesfm", anomalies: "timesfm", tabReg: "tabfm", tabCls: "tabfm"} {
			refused(t, c, sql, key)
		}
		// The arguments are checked first, as BigQuery's are.
		_, _, err := gatedQuery(ctx, c, "SELECT * FROM AI.FORECAST(TABLE "+trips+", target_cols => ['num_trips'], timestamp_col => 'd', "+
			"model => 'TimesFM 3.0', horizon => 1025)")
		var ge *googleapi.Error
		if err == nil || (errors.As(err, &ge) && ge.Code == http.StatusNotImplemented) || !strings.Contains(err.Error(), "1,024") {
			t.Errorf("horizon 1025: %v, want an invalid query naming 1,024", err)
		}
	})

	if os.Getenv(EnvGatedModelFixture) != "1" {
		t.Logf("%s is not set: the fixture's acceptance, download attempt and stub model are not checked", EnvGatedModelFixture)
		return
	}

	t.Run("fixture acceptance attempts the download", func(t *testing.T) {
		h := h.For(t)
		// The pod pulls the runtime's image and fails at its first file.
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		fc := bigqueryClientWith(t, h, project, map[string]string{gatedFixtureAcceptHeader: "timesfm"})
		_, _, err := gatedQuery(ctx, fc, univariate)
		var ge *googleapi.Error
		if !errors.As(err, &ge) || ge.Code != http.StatusBadRequest || !strings.Contains(err.Error(), "failed its pin") ||
			!strings.Contains(err.Error(), "nothing is served") {
			t.Errorf("the fixture's acceptance: %v, want HTTP 400 (no retry) for the fake hub's bytes failing their pin", err)
		}
		// Asked again, the broker does not start it (nor download) again.
		if _, _, err := gatedQuery(ctx, fc, univariate); err == nil || !strings.Contains(err.Error(), "not started again") {
			t.Errorf("again: %v, want the kept pin failure", err)
		}
		// The fixture's acceptance holds for its own query only.
		refused(t, c, univariate, "timesfm")
		cli := os.Getenv(EnvCLI)
		if cli == "" {
			t.Logf("%s is not set: the recorded acceptance is not read", EnvCLI)
			return
		}
		out, err := exec.Command(cli, append([]string{"status", "--format", "json"}, cliArgs()...)...).Output()
		var st struct {
			Terms map[string]struct {
				Licence    string `json:"licence"`
				AcceptedBy string `json:"acceptedBy"`
				AcceptedAt string `json:"acceptedAt"`
				Via        string `json:"via"`
			} `json:"bigquery_model_terms"`
		}
		if jerr := json.Unmarshal(out, &st); jerr != nil {
			t.Fatalf("cloudburrow status --format json: %v %v", err, jerr)
		}
		a := st.Terms["timesfm"]
		if a.Via != "test-fixture" || a.Licence != "TimesFM Non-Commercial License v1.0" || a.AcceptedAt == "" || a.AcceptedBy == "" {
			t.Errorf("the recorded acceptance: %+v, want the fixture's, with its time", a)
		}
	})

	t.Run("stub schemas", func(t *testing.T) {
		h := h.For(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		sc := bigqueryClientWith(t, h, project, map[string]string{gatedFixtureModelHeader: "stub"})
		bounds := "<value FLOAT, prediction_interval_lower_bound FLOAT, prediction_interval_upper_bound FLOAT>"
		schema, rows, err := gatedQuery(ctx, sc, multivariate)
		want := "station STRING, d TIMESTAMP, num_trips RECORD" + bounds + ", subscriber_trips RECORD" + bounds +
			", time_series_type STRING, confidence_level FLOAT, ai_forecast_status STRING"
		if err != nil || schemaOf(schema) != want || len(rows) != 14 {
			t.Fatalf("multivariate: %v, %d rows, schema %s; want 7 a station of %s", err, len(rows), schemaOf(schema), want)
		}
		first := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 33)
		for i, r := range rows {
			nt, _ := r["num_trips"].(map[string]bigquery.Value)
			ts, _ := r["d"].(time.Time)
			v, _ := nt["value"].(float64)
			lo, _ := nt["prediction_interval_lower_bound"].(float64)
			hi, _ := nt["prediction_interval_upper_bound"].(float64)
			if r["station"] != []string{"a", "b"}[i/7] || !ts.Equal(first.AddDate(0, 0, i%7)) || r["time_series_type"] != "forecast" ||
				!near(r["confidence_level"], 0.95, 1e-12) || r["ai_forecast_status"] != "" || !(lo <= v && v <= hi) {
				t.Errorf("multivariate row %d: %v", i, r)
			}
		}
		schema, rows, err = gatedQuery(ctx, sc, univariate)
		if want := "station STRING, forecast_timestamp TIMESTAMP, forecast_value FLOAT, confidence_level FLOAT, prediction_interval_lower_bound FLOAT, " +
			"prediction_interval_upper_bound FLOAT, ai_forecast_status STRING"; err != nil || schemaOf(schema) != want || len(rows) != 8 {
			t.Errorf("univariate TimesFM 3.0: %v, %d rows, schema %s; want %s", err, len(rows), schemaOf(schema), want)
		}
		if _, rows, err = gatedQuery(ctx, sc, anomalies); err != nil || len(rows) != 6 {
			t.Errorf("AI.DETECT_ANOMALIES TimesFM 3.0: %v, %d rows, want 3 a station", err, len(rows))
		}
		schema, rows, err = gatedQuery(ctx, sc, tabReg)
		if want := "mean_absolute_error FLOAT, mean_squared_error FLOAT, mean_squared_log_error FLOAT, median_absolute_error FLOAT, " +
			"r2_score FLOAT, explained_variance FLOAT"; err != nil || schemaOf(schema) != want || len(rows) != 1 || rows[0]["mean_absolute_error"] == nil {
			t.Errorf("TabFM regression: %v, %v, schema %s; want %s", err, rows, schemaOf(schema), want)
		}
		schema, rows, err = gatedQuery(ctx, sc, tabCls)
		if want := "precision FLOAT, recall FLOAT, accuracy FLOAT, f1_score FLOAT"; err != nil || schemaOf(schema) != want || len(rows) != 1 || rows[0]["accuracy"] == nil {
			t.Errorf("TabFM classification: %v, %v, schema %s; want %s", err, rows, schemaOf(schema), want)
		}
	})
}
