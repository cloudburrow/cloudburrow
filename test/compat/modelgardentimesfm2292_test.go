//go:build compat

package compat

import (
	"context"
	"math"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// The TimesFM checkpoints Model Garden's publisher models deploy (#2292):
// Google's PyTorch releases on Hugging Face, Apache-2.0 and not gated,
// downloaded anonymously in the pod.
const (
	timesFM2Model = "google/timesfm-2.0-500m-pytorch" // 2.0 GB torch_model.ckpt
	timesFM1Model = "google/timesfm-1.0-200m-pytorch" // 814 MB torch_model.ckpt
)

// timesFMClients are the official aiplatform clients on the local Agent
// Platform endpoint.
type timesFMClients struct {
	mg *aiplatform.ModelGardenClient
	ec *aiplatform.EndpointClient
	mc *aiplatform.ModelClient
	pc *aiplatform.PredictionClient
}

func newTimesFMClients(t *testing.T, h *Harness, ctx context.Context) timesFMClients {
	t.Helper()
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
	return timesFMClients{mg: mg, ec: ec, mc: mc, pc: predictionClientAt(t, h, EnvLocalAI)}
}

// timesFMSkip skips where the instance may not start TimesFM: the
// switch the bqforecast and mgtimesfm shards set, as the checkpoints are
// gigabytes.
func timesFMSkip(t *testing.T, h *Harness) {
	t.Helper()
	if os.Getenv(EnvTimesFM) == "" {
		t.Skipf("%s is not set: the TimesFM deployments download Google's checkpoints", EnvTimesFM)
	}
	h.Endpoint(EnvLocalAI)
}

// deployPublisher deploys a publisher model through Deploy, returning the
// operation's metadata and its finished response, and undeploys and
// deletes it all when the test ends.
func (c timesFMClients) deployPublisher(t *testing.T, ctx context.Context, parent string, req *aiplatformpb.DeployRequest) (*aiplatformpb.DeployOperationMetadata, *aiplatformpb.DeployResponse) {
	t.Helper()
	req.Destination = parent
	op, err := c.mg.Deploy(ctx, req)
	if err != nil {
		t.Fatalf("Deploy %v: %v", req.GetArtifacts(), err)
	}
	md, err := op.Metadata()
	if err != nil || md.GetModelId() == "" {
		t.Fatalf("Deploy metadata = %v, %v", md, err)
	}
	var endpoint string
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if endpoint != "" {
			if e, err := c.ec.GetEndpoint(cctx, &aiplatformpb.GetEndpointRequest{Name: endpoint}); err == nil {
				for _, d := range e.GetDeployedModels() {
					if op, err := c.ec.UndeployModel(cctx, &aiplatformpb.UndeployModelRequest{Endpoint: endpoint, DeployedModelId: d.GetId()}); err == nil {
						_, _ = op.Wait(cctx)
					}
				}
				if op, err := c.ec.DeleteEndpoint(cctx, &aiplatformpb.DeleteEndpointRequest{Name: endpoint}); err == nil {
					_ = op.Wait(cctx)
				}
			}
		}
		if op, err := c.mc.DeleteModel(cctx, &aiplatformpb.DeleteModelRequest{Name: parent + "/models/" + md.GetModelId()}); err == nil {
			_ = op.Wait(cctx)
		}
	})
	resp, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("Deploy %v: waiting: %v", req.GetArtifacts(), err)
	}
	endpoint = resp.GetEndpoint()
	return md, resp
}

// tfPredict sends instances to endpoint, returning each prediction's
// fields as lists of numbers or strings.
func (c timesFMClients) tfPredict(ctx context.Context, endpoint string, instances ...map[string]any) ([]map[string][]any, error) {
	var in []*structpb.Value
	for _, i := range instances {
		v, err := structpb.NewValue(i)
		if err != nil {
			return nil, err
		}
		in = append(in, v)
	}
	pr, err := c.pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: endpoint, Instances: in})
	if err != nil {
		return nil, err
	}
	var out []map[string][]any
	for _, p := range pr.GetPredictions() {
		m := map[string][]any{}
		for k, v := range p.GetStructValue().GetFields() {
			m[k] = v.GetListValue().AsSlice()
		}
		out = append(out, m)
	}
	return out, nil
}

func floats(v []any) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i], _ = x.(float64)
	}
	return out
}

func anys(v []float64) []any {
	out := make([]any, len(v))
	for i, x := range v {
		out[i] = x
	}
	return out
}

// weeklySales is six weeks of daily sales: a rising trend with a weekly
// cycle.
func weeklySales(n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = 100 + 2*float64(i) + 15*math.Sin(2*math.Pi*float64(i)/7)
	}
	return out
}

// covariateTasks are the TimesFM notebook's covariate example: a sine
// with a numerical and a categorical dynamic covariate and two static
// ones, each dynamic covariate covering the context and a 20-step horizon.
// truth is each task's horizon.
func covariateTasks() (tasks []map[string]any, plain []map[string]any, truth [][]float64) {
	r := rand.New(rand.NewSource(2292))
	const n, h = 160, 20
	dyn := make([]float64, n+h)
	cat := make([]float64, n+h)
	y := make([]float64, n+h)
	for i := range y {
		dyn[i] = r.Float64()
		cat[i] = float64(r.Intn(2))
		y[i] = math.Sin(float64(i)/5) + 3*dyn[i] + 2*cat[i]
	}
	for k, start := range []int{0, 20} {
		tasks = append(tasks, map[string]any{"input": anys(y[start:n]),
			"dynamic_numerical_covariates":   map[string]any{"temperature_forecast": anys(dyn[start:])},
			"dynamic_categorical_covariates": map[string]any{"will_it_rain": anys(cat[start:])},
			"static_numerical_covariates":    map[string]any{"not_useful_cov1": 0.1 * float64(k+1)},
			"static_categorical_covariates":  map[string]any{"take_vitamin_c": []string{"yes", "no"}[k]}})
		plain = append(plain, map[string]any{"input": anys(y[start:n]), "horizon": h})
		truth = append(truth, y[n:])
	}
	return tasks, plain, truth
}

func meanAbsError(a, b []float64) float64 {
	var s float64
	for i := range b {
		s += math.Abs(a[i] - b[i])
	}
	return s / float64(len(b))
}

// checkTimesFMEndpoint runs the Model Garden container's documented
// requests (model_garden_timesfm_*_deployment_on_vertex) on a TimesFM
// endpoint: a forecast's point_forecast, mean and deciles; timestamps with
// a missing day (interpolated) giving the forecast's own, formatted; freq;
// covariates fitted with XReg answering point_forecast only and closer to
// the truth than without; and the container's refusals. maxHorizon is the
// deployment's TIMESFM_HORIZON; meanIsPoint is set where the point
// forecast is the mean (TimesFM 1.0 and 2.0), and usesFreq where freq
// changes the forecast (not TimesFM 2.5).
func checkTimesFMEndpoint(t *testing.T, ctx context.Context, c timesFMClients, endpoint string, maxHorizon int, meanIsPoint, usesFreq bool) {
	t.Helper()
	sales := weeklySales(42)
	got, err := c.tfPredict(ctx, endpoint, map[string]any{"input": anys(sales), "horizon": 7})
	if err != nil || len(got) != 1 {
		t.Fatalf("Predict = %v, %v", got, err)
	}
	f := got[0]
	point := floats(f["point_forecast"])
	for _, k := range []string{"point_forecast", "mean", "p10", "p20", "p30", "p40", "p50", "p60", "p70", "p80", "p90"} {
		if len(f[k]) != 7 {
			t.Fatalf("prediction %s has %d steps; want 7: %v", k, len(f[k]), f)
		}
	}
	if meanIsPoint && floats(f["mean"])[0] != point[0] {
		t.Errorf("mean %v is not point_forecast %v", f["mean"], point)
	}
	if p10, p90 := floats(f["p10"]), floats(f["p90"]); p10[3] > point[3] || p90[3] < point[3] {
		t.Errorf("step 4's [p10, p90] = [%v, %v] does not hold the point forecast %v", p10[3], p90[3], point[3])
	}
	var last, next float64
	for i := 0; i < 7; i++ {
		last += sales[len(sales)-7+i] / 7
		next += point[i] / 7
	}
	if next <= last {
		t.Errorf("point_forecast %v: its mean %.1f is not above the last week's %.1f", point, next, last)
	}

	// Timestamps, one day missing: the forecast's days follow the last.
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	var days []any
	var vals []any
	for i := range sales {
		if i == 20 {
			continue
		}
		days = append(days, start.AddDate(0, 0, i).Format(time.DateOnly))
		vals = append(vals, sales[i])
	}
	got, err = c.tfPredict(ctx, endpoint, map[string]any{"input": vals, "timestamp": days, "timestamp_format": "%d/%m/%Y", "horizon": 3})
	if err != nil {
		t.Fatalf("Predict with timestamps: %v", err)
	}
	if ts := got[0]["timestamp"]; len(ts) != 3 || ts[0] != "12/11/2026" || ts[2] != "14/11/2026" || len(got[0]["point_forecast"]) != 3 {
		t.Errorf("the forecast's timestamps = %v", ts)
	}

	// freq: 0 (up to daily) and 2 (quarterly and yearly).
	got, err = c.tfPredict(ctx, endpoint, map[string]any{"input": anys(sales), "freq": 0, "horizon": 3},
		map[string]any{"input": anys(sales), "freq": 2, "horizon": 3})
	if err != nil || len(got) != 2 {
		t.Fatalf("Predict with freq: %v, %v", got, err)
	}
	if same := floats(got[0]["point_forecast"])[0] == floats(got[1]["point_forecast"])[0]; same == usesFreq {
		t.Errorf("freq 0 and 2 forecast %v and %v; the model uses freq: %v", got[0]["point_forecast"], got[1]["point_forecast"], usesFreq)
	}

	// Covariates.
	tasks, plain, truth := covariateTasks()
	withCov, err := c.tfPredict(ctx, endpoint, tasks...)
	if err != nil || len(withCov) != 2 {
		t.Fatalf("Predict with covariates: %v, %v", withCov, err)
	}
	if len(withCov[0]) != 1 || len(withCov[0]["point_forecast"]) != 20 {
		t.Errorf("a covariate forecast = %v; want point_forecast alone, 20 steps (the covariates' horizon)", withCov[0])
	}
	without, err := c.tfPredict(ctx, endpoint, plain...)
	if err != nil {
		t.Fatal(err)
	}
	for i := range truth {
		a, b := meanAbsError(floats(withCov[i]["point_forecast"]), truth[i]), meanAbsError(floats(without[i]["point_forecast"]), truth[i])
		if a >= b/2 {
			t.Errorf("task %d: mean absolute error %.3f with covariates, %.3f without; want the covariates to halve it", i, a, b)
		}
	}
	kw := map[string]any{"xreg_mode": "timesfm + xreg", "ridge": 0.5}
	tasks[0]["xreg_kwargs"], tasks[1]["xreg_kwargs"] = kw, kw
	if got, err := c.tfPredict(ctx, endpoint, tasks...); err != nil || len(got[1]["point_forecast"]) != 20 {
		t.Errorf("Predict with xreg_kwargs = %v, %v", got, err)
	}

	for _, bad := range []struct {
		name      string
		instances []map[string]any
		want      string
	}{
		{"one point", []map[string]any{{"input": []any{1.0}}}, "length > 1"},
		{"past the horizon", []map[string]any{{"input": anys(sales), "horizon": maxHorizon + 1}}, "maximum horizon"},
		{"covariates differ", []map[string]any{tasks[0], {"input": anys(sales)}}, "same set of covariates"},
		{"xreg_kwargs differ", []map[string]any{tasks[0], func() map[string]any {
			m := map[string]any{}
			for k, v := range tasks[1] {
				m[k] = v
			}
			m["xreg_kwargs"] = map[string]any{"ridge": 1.0}
			return m
		}()}, "same xreg_kwargs"},
		{"freq", []map[string]any{{"input": anys(sales), "freq": 3}}, "freq"},
	} {
		if _, err := c.tfPredict(ctx, endpoint, bad.instances...); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: %v; want INVALID_ARGUMENT saying %q", bad.name, err, bad.want)
		}
	}
}

// covers: google.cloud.aiplatform.v1.ModelGardenService/Deploy, google.cloud.aiplatform.v1.ModelGardenService/GetPublisherModel, google.cloud.aiplatform.v1.PredictionService/Predict, google.cloud.aiplatform.v1.EndpointService/GetEndpoint, google.cloud.aiplatform.v1.ModelService/GetModel
//
// TestModelGardenTimesFM2Publisher2292 (#2292): through the official
// aiplatform Go clients, Model Garden's TimesFM 2.0
// (publishers/google/models/timesfm2, Google's TimesFM 2.0 notebook's
// model) is described by GetPublisherModel and deployed by Deploy's
// publisher_model_name on a shared endpoint, as AlloyDB's
// perform-time-series-forecasting page has it: the operation and the
// Model name the publisher model's version, the endpoint and model are
// google_timesfm-2.0-one-click-deploy, and Predict answers the TimesFM
// container's requests (checkTimesFMEndpoint), on google/timesfm-2.0-500m-
// pytorch at its pinned commit. Versions Model Garden does not serve here
// (TimesFM 3.0, #2295) and other publisher models are NOT_FOUND.
func TestModelGardenTimesFM2Publisher2292(t *testing.T) {
	h := New(t)
	timesFMSkip(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	c := newTimesFMClients(t, h, ctx)
	parent := "projects/" + h.Project() + "/locations/us-central1"

	pm, err := c.mg.GetPublisherModel(ctx, &aiplatformpb.GetPublisherModelRequest{Name: "publishers/google/models/timesfm2"})
	if err != nil || pm.GetName() != "publishers/google/models/timesfm2" || pm.GetVersionId() != "timesfm-2.0-500m" ||
		pm.GetSupportedActions().GetDeploy().GetModelDisplayName() != "google_timesfm-2.0-one-click-deploy" {
		t.Errorf("GetPublisherModel = %v, %v", pm, err)
	}
	for _, name := range []string{"publishers/google/models/timesfm@timesfm-3.0", "publishers/google/models/gemma3@gemma-3-1b-it"} {
		if _, err := c.mg.Deploy(ctx, &aiplatformpb.DeployRequest{Destination: parent,
			Artifacts: &aiplatformpb.DeployRequest_PublisherModelName{PublisherModelName: name}}); status.Code(err) != codes.NotFound {
			t.Errorf("Deploy %s: %v; want NOT_FOUND", name, err)
		}
	}

	md, resp := c.deployPublisher(t, ctx, parent, &aiplatformpb.DeployRequest{
		Artifacts:      &aiplatformpb.DeployRequest_PublisherModelName{PublisherModelName: "publishers/google/models/timesfm2"},
		EndpointConfig: &aiplatformpb.DeployRequest_EndpointConfig{DedicatedEndpointDisabled: true}})
	const version = "publishers/google/models/timesfm2@timesfm-2.0-500m"
	if md.GetPublisherModel() != version || resp.GetPublisherModel() != version {
		t.Errorf("Deploy's publisher model = %q, %q; want %s", md.GetPublisherModel(), resp.GetPublisherModel(), version)
	}
	ep, err := c.ec.GetEndpoint(ctx, &aiplatformpb.GetEndpointRequest{Name: resp.GetEndpoint()})
	if err != nil || ep.GetDisplayName() != "google_timesfm-2.0-one-click-deploy" || ep.GetDedicatedEndpointEnabled() || len(ep.GetDeployedModels()) != 1 {
		t.Errorf("GetEndpoint = %v, %v; want google_timesfm-2.0-one-click-deploy, shared, one deployed model", ep, err)
	}
	m, err := c.mc.GetModel(ctx, &aiplatformpb.GetModelRequest{Name: resp.GetModel()})
	src := m.GetBaseModelSource().GetModelGardenSource()
	if err != nil || m.GetDisplayName() != "google_timesfm-2.0-one-click-deploy" || src.GetPublicModelName() != "publishers/google/models/timesfm2" ||
		src.GetVersionId() != "timesfm-2.0-500m" || m.GetContainerSpec().GetPredictRoute() != "/predict" {
		t.Errorf("GetModel = %v, %v", m, err)
	}
	env := map[string]string{}
	for _, e := range m.GetContainerSpec().GetEnv() {
		env[e.GetName()] = e.GetValue()
	}
	if env["MODEL_ID"] != timesFM2Model || env["HF_REVISION"] != "dc2443792ce5516872b89b37cf1bc058c3bf0c10" || env["TIMESFM_HORIZON"] != "128" ||
		env["TIMESFM_CONTEXT"] != "512" || env["HF_TOKEN"] != "" {
		t.Errorf("the model's container env = %v", env)
	}
	checkTimesFMEndpoint(t, ctx, c, resp.GetEndpoint(), 128, true, true)
}

// covers: google.cloud.aiplatform.v1.ModelGardenService/Deploy, google.cloud.aiplatform.v1.PredictionService/Predict
//
// TestModelGardenTimesFM1Publisher2292 (#2292): Model Garden's TimesFM
// 1.0, publishers/google/models/timesfm at version timesfm-1.0-200m (the
// TimesFM notebook's checkpoint), deploys by publisher_model_name with the
// notebook's 256-step horizon, on google/timesfm-1.0-200m-pytorch at its
// pinned commit, and answers the container's requests.
func TestModelGardenTimesFM1Publisher2292(t *testing.T) {
	h := New(t)
	timesFMSkip(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	c := newTimesFMClients(t, h, ctx)
	parent := "projects/" + h.Project() + "/locations/us-central1"
	_, resp := c.deployPublisher(t, ctx, parent, &aiplatformpb.DeployRequest{
		Artifacts: &aiplatformpb.DeployRequest_PublisherModelName{PublisherModelName: "publishers/google/models/timesfm@timesfm-1.0-200m"}})
	if resp.GetPublisherModel() != "publishers/google/models/timesfm@timesfm-1.0-200m" {
		t.Errorf("Deploy's publisher model = %q", resp.GetPublisherModel())
	}
	m, err := c.mc.GetModel(ctx, &aiplatformpb.GetModelRequest{Name: resp.GetModel()})
	if err != nil || m.GetDisplayName() != "google_timesfm-1.0-one-click-deploy" {
		t.Errorf("GetModel = %v, %v", m, err)
	}
	got, err := c.tfPredict(ctx, resp.GetEndpoint(), map[string]any{"input": anys(weeklySales(42))})
	if err != nil || len(got[0]["point_forecast"]) != 256 {
		t.Errorf("a forecast with no horizon = %v, %v; want the deployment's 256 steps", got, err)
	}
	checkTimesFMEndpoint(t, ctx, c, resp.GetEndpoint(), 256, true, true)
}

// covers: google.cloud.aiplatform.v1.ModelGardenService/Deploy, google.cloud.aiplatform.v1.PredictionService/Predict
//
// TestModelGardenTimesFM25Covariates2292 (#2292): TimesFM 2.5 deployed by
// Model Garden's name for its Hugging Face repository,
// publishers/hf-google/models/timesfm-2.5-200m-pytorch@001, takes the
// container's covariates (timesfm 3.0.2's XReg) and timestamps, and reads
// freq without using it: TimesFM 2.5 has no frequency input.
func TestModelGardenTimesFM25Covariates2292(t *testing.T) {
	h := New(t)
	timesFMSkip(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	c := newTimesFMClients(t, h, ctx)
	parent := "projects/" + h.Project() + "/locations/us-central1"
	_, resp := c.deployPublisher(t, ctx, parent, &aiplatformpb.DeployRequest{
		Artifacts: &aiplatformpb.DeployRequest_PublisherModelName{PublisherModelName: "publishers/hf-google/models/timesfm-2.5-200m-pytorch@001"}})
	if resp.GetPublisherModel() != "publishers/hf-google/models/timesfm-2.5-200m-pytorch@001" {
		t.Errorf("Deploy's publisher model = %q", resp.GetPublisherModel())
	}
	checkTimesFMEndpoint(t, ctx, c, resp.GetEndpoint(), 128, false, false)
}
