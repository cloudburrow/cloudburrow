//go:build compat

package compat

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	"google.golang.org/protobuf/types/known/structpb"
)

// timesFMModel is TimesFM 2.5 (200M parameters), Google's public
// Apache-2.0 checkpoint on Hugging Face (not gated), 925 MB.
const timesFMModel = "google/timesfm-2.5-200m-pytorch"

// TestAlloyDBAIForecast2288 (#2288): AlloyDB AI's ai.forecast
// (perform-time-series-forecasting) with Google's TimesFM, deployed as
// Google's page deploys it: from Model Garden to a Vertex AI endpoint,
// whose :predict URL is registered as a ts_forecasting model. The official
// aiplatform ModelGardenClient deploys TimesFM 2.5 on the local Agent
// Platform endpoint (Google's timesfm package on the instance's cluster)
// while the official AlloyDB client creates a cluster and a primary with
// google_ml_integration.enable_forecasting; through the official Go
// connector:
//
//   - ai.forecast over a source_query and over a source_table answers one
//     row a step of the horizon: forecast_timestamp a day on from the last
//     day, forecast_value the point_forecast, and at conf_level 0.8 the
//     p10 and p90 the official PredictionClient's Predict answers for the
//     same series on the same endpoint;
//   - a wider conf_level widens the interval around the same value;
//   - google_ml.forecast answers as ai.forecast;
//   - a model that is not ts_forecasting, an integer timestamp_col and a
//     horizon past 128 are refused, and an endpoint with no deployment
//     fails with the local endpoint's answer.
//
// covers: google.cloud.aiplatform.v1.ModelGardenService/Deploy, google.cloud.aiplatform.v1.PredictionService/Predict, google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance
func TestAlloyDBAIForecast2288(t *testing.T) {
	h := New(t)
	// The local Agent Platform endpoint, which serves Model Garden.
	h.Endpoint(EnvLocalAI)
	c := alloyDBClients(t, h)["grpc"]
	pc := predictionClientAt(t, h, EnvLocalAI)
	project := h.Project()
	// The deployment's pod installs PyTorch's CPU build and timesfm and
	// downloads the checkpoint; the cluster's primary starts meanwhile.
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	loc := "projects/" + project + "/locations/us-central1"

	opts := gardenOpts(h, EnvLocalAI)
	mg, err := aiplatform.NewModelGardenClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mg.Close() })
	ec, err := aiplatform.NewEndpointClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ec.Close() })
	mc, err := aiplatform.NewModelClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mc.Close() })
	dop, err := mg.Deploy(ctx, &aiplatformpb.DeployRequest{Destination: loc,
		Artifacts: &aiplatformpb.DeployRequest_HuggingFaceModelId{HuggingFaceModelId: timesFMModel}})
	if err != nil {
		t.Fatalf("Deploy %s: %v", timesFMModel, err)
	}
	md, err := dop.Metadata()
	if err != nil || md.GetModelId() == "" {
		t.Fatalf("Deploy metadata = %v, %v", md, err)
	}
	var endpoint string
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer ccancel()
		if endpoint != "" {
			if e, err := ec.GetEndpoint(cctx, &aiplatformpb.GetEndpointRequest{Name: endpoint}); err == nil {
				for _, d := range e.GetDeployedModels() {
					if op, err := ec.UndeployModel(cctx, &aiplatformpb.UndeployModelRequest{Endpoint: endpoint, DeployedModelId: d.GetId()}); err == nil {
						_, _ = op.Wait(cctx)
					}
				}
				if op, err := ec.DeleteEndpoint(cctx, &aiplatformpb.DeleteEndpointRequest{Name: endpoint}); err == nil {
					_ = op.Wait(cctx)
				}
			}
		}
		if op, err := mc.DeleteModel(cctx, &aiplatformpb.DeleteModelRequest{Name: loc + "/models/" + md.GetModelId()}); err == nil {
			_ = op.Wait(cctx)
		}
	})

	id := fmt.Sprintf("fc-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		PscConfig:   &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
		DatabaseFlags: map[string]string{"google_ml_integration.enable_forecasting": "on"}}})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pg.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	refused := func(q, want string) {
		t.Helper()
		if _, err := pg.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", q, err, want)
		}
	}
	exec("CREATE EXTENSION IF NOT EXISTS google_ml_integration")

	// Daily sales over six weeks: a rising trend with a weekly cycle.
	exec("CREATE TABLE sales (day date PRIMARY KEY, units double precision)")
	series := make([]float64, 42)
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for i := range series {
		series[i] = 100 + 2*float64(i) + 15*math.Sin(2*math.Pi*float64(i)/7)
		exec("INSERT INTO sales VALUES ($1, $2)", start.AddDate(0, 0, i), series[i])
	}

	resp, err := dop.Wait(ctx)
	if err != nil {
		t.Fatalf("Deploy %s: waiting: %v", timesFMModel, err)
	}
	endpoint = resp.GetEndpoint()
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'vertex_timesfm', model_qualified_name => 'timesfm_v2_5',
		model_type => 'ts_forecasting', model_provider => 'google',
		model_request_url => 'https://us-central1-aiplatform.googleapis.com/v1/%s:predict')`, endpoint))

	// The official client's forecast of the same series.
	const horizon = 7
	vals := make([]any, len(series))
	for i, v := range series {
		vals[i] = v
	}
	in, _ := structpb.NewValue(map[string]any{"input": vals, "horizon": horizon})
	pr, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: endpoint, Instances: []*structpb.Value{in}})
	if err != nil || len(pr.GetPredictions()) != 1 {
		t.Fatalf("Predict = %v, %v", pr, err)
	}
	f := pr.GetPredictions()[0].GetStructValue().GetFields()
	list := func(k string) []float64 {
		var out []float64
		for _, v := range f[k].GetListValue().GetValues() {
			out = append(out, v.GetNumberValue())
		}
		return out
	}
	point, p10, p90 := list("point_forecast"), list("p10"), list("p90")
	if len(point) != horizon || len(p10) != horizon || len(p90) != horizon || len(list("mean")) != horizon || len(list("p50")) != horizon {
		t.Fatalf("Predict's prediction = %v; want point_forecast, mean and p10 to p90 of %d steps", f, horizon)
	}
	// TimesFM follows the trend: next week's mean is above the last
	// week's.
	var last, next float64
	for i := 0; i < 7; i++ {
		last += series[len(series)-7+i] / 7
		next += point[i] / 7
	}
	if next <= last {
		t.Errorf("point_forecast %v: its mean %.1f is not above the last week's %.1f", point, next, last)
	}

	type row struct {
		ts                time.Time
		value, conf, l, u float64
	}
	forecast := func(q string) []row {
		t.Helper()
		rows, err := pg.Query(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		var out []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.ts, &r.value, &r.conf, &r.l, &r.u); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return out
	}
	near := func(a, b float64) bool { return math.Abs(a-b) <= 1e-6*math.Max(1, math.Abs(b)) }
	cols := "forecast_timestamp, forecast_value, confidence_level, prediction_interval_lower_bound, prediction_interval_upper_bound"
	byQuery := forecast(`SELECT ` + cols + ` FROM ai.forecast(model_id => 'vertex_timesfm',
		source_query => 'SELECT * FROM sales ORDER BY day', data_col => 'units', timestamp_col => 'day', horizon => 7, conf_level => 0.8)`)
	if len(byQuery) != horizon {
		t.Fatalf("ai.forecast answered %d rows; want %d", len(byQuery), horizon)
	}
	lastDay := start.AddDate(0, 0, len(series)-1)
	for i, r := range byQuery {
		if !r.ts.Equal(lastDay.AddDate(0, 0, i+1)) || !near(r.value, point[i]) || r.conf != 0.8 || !near(r.l, p10[i]) || !near(r.u, p90[i]) {
			t.Errorf("row %d = %+v; want %s, %v in [%v, %v] at 0.8", i, r, lastDay.AddDate(0, 0, i+1).Format(time.DateOnly), point[i], p10[i], p90[i])
		}
	}
	byTable := forecast(`SELECT ` + cols + ` FROM ai.forecast(model_id => 'vertex_timesfm', source_table => 'sales',
		data_col => 'units', timestamp_col => 'day', horizon => 7, conf_level => 0.95)`)
	if len(byTable) != horizon {
		t.Fatalf("ai.forecast over source_table answered %d rows", len(byTable))
	}
	for i, r := range byTable {
		if !near(r.value, point[i]) || r.conf != 0.95 || r.l > p10[i] || r.u < p90[i] || r.l > r.value || r.u < r.value {
			t.Errorf("row %d at 0.95 = %+v; want %v in an interval wider than [%v, %v]", i, r, point[i], p10[i], p90[i])
		}
	}
	alias := forecast(`SELECT ` + cols + ` FROM google_ml.forecast(model_id => 'vertex_timesfm', source_table => 'sales',
		data_col => 'units', timestamp_col => 'day', horizon => 3, conf_level => 0.8)`)
	if len(alias) != 3 || !near(alias[0].value, point[0]) || !alias[2].ts.Equal(byQuery[2].ts) {
		t.Errorf("google_ml.forecast = %+v", alias)
	}

	exec(`CALL google_ml.create_model(model_id => 'not-timesfm', model_request_url => 'https://127.0.0.1:1/embed',
		model_provider => 'custom', model_type => 'generic')`)
	refused(`SELECT * FROM ai.forecast(model_id => 'not-timesfm', source_table => 'sales', data_col => 'units',
		timestamp_col => 'day', horizon => 2, conf_level => 0.8)`, "not a ts_forecasting model")
	refused(`SELECT * FROM ai.forecast(model_id => 'vertex_timesfm', source_query => 'SELECT d, v FROM (VALUES (1, 10.0), (2, 12.0)) x(d, v)',
		data_col => 'v', timestamp_col => 'd', horizon => 2, conf_level => 0.8)`, "must be a date or timestamp column")
	refused(`SELECT * FROM ai.forecast(model_id => 'vertex_timesfm', source_table => 'sales', data_col => 'units',
		timestamp_col => 'day', horizon => 129, conf_level => 0.8)`, "horizon must be from 1 to 128")
	// An endpoint nothing is deployed on: the local endpoint's answer, as
	// the official client gets it.
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'no-endpoint', model_qualified_name => 'timesfm_v2_5',
		model_type => 'ts_forecasting', model_provider => 'google',
		model_request_url => 'https://us-central1-aiplatform.googleapis.com/v1/%s/endpoints/2288:predict')`, loc))
	refused(`SELECT * FROM ai.forecast(model_id => 'no-endpoint', source_table => 'sales', data_col => 'units',
		timestamp_col => 'day', horizon => 2, conf_level => 0.8)`, `model "no-endpoint" request failed with status`)
}
