//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/hfmodels"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai"
)

// timesFMCluster stands in for the instance's cluster: each workload is
// the TimesFM container's routes, answering a forecast, and records its
// environment.
type timesFMCluster struct {
	browserCluster
	mu  sync.Mutex
	env map[string]map[string]string
}

func (c *timesFMCluster) Apply(ctx context.Context, w modelgarden.Workload, token string) error {
	c.mu.Lock()
	if c.env == nil {
		c.env = map[string]map[string]string{}
	}
	c.env[w.Name] = w.Env
	c.mu.Unlock()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /predict", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Instances []struct {
				Input   []float64 `json:"input"`
				Horizon int       `json:"horizon"`
			} `json:"instances"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f := make([]float64, req.Instances[0].Horizon)
		for i := range f {
			f[i] = req.Instances[0].Input[len(req.Instances[0].Input)-1] + float64(i+1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"predictions": []any{map[string]any{"point_forecast": f, "p10": f, "p90": f}}})
	})
	c.browserCluster.mu.Lock()
	defer c.browserCluster.mu.Unlock()
	if c.servers == nil {
		c.servers, c.tokens, c.seen = map[string]*httptest.Server{}, map[string]string{}, map[string]int{}
	}
	c.servers[w.Name] = httptest.NewServer(mux)
	return nil
}

// TestModelGardenDeploysTimesFM (#2292): TimesFM's card opens Deploy on
// Agent Platform with its resource IDs; choosing google/timesfm-1.0 names
// the model and endpoint as Model Garden does, Public (Shared endpoint)
// is a shared endpoint, and Deploy runs ModelGardenService.Deploy with the
// publisher model, opening the endpoint, which forecasts from its test
// panel.
func TestModelGardenDeploysTimesFM(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/models/google/timesfm-1.0-200m-pytorch/revision/0581e2c56cb06feb51cfd98fc2b4005b74f7187b",
		func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Error("the checkpoint's card was read with a token")
			}
			fmt.Fprint(w, `{"id":"google/timesfm-1.0-200m-pytorch","sha":"0581e2c56cb06feb51cfd98fc2b4005b74f7187b","gated":false,
				"pipeline_tag":"time-series-forecasting","library_name":"timesfm","tags":["timesfm","time-series-forecasting"],
				"cardData":{"license":"apache-2.0"},"siblings":[{"rfilename":"torch_model.ckpt","size":814370168}]}`)
		})
	hub := httptest.NewServer(mux)
	t.Cleanup(hub.Close)
	dir := t.TempDir()
	hf := &hfmodels.Manager{Dir: filepath.Join(dir, "hf"), Base: hub.URL, Token: func() string { return "" }}
	cluster := &timesFMCluster{}
	state := filepath.Join(dir, "deployments.json")
	garden := &modelgarden.Manager{Instance: "b", StateFile: state, Models: hf, Docker: &engineDocker{}, Cluster: cluster}
	ai := vertexai.NewServer(nil)
	ai.SetModelGarden(garden)
	s := console.New("", func(context.Context) console.Status { return console.Status{} })
	s.SetHFModels(hf)
	s.SetModelGarden(garden, ai, "browser-project")
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	p := openAt(t, strings.TrimPrefix(srv.URL, "http://"))
	t.Cleanup(p.forgive)

	p.navigate("/agent-platform/model-garden?q=timesfm")
	p.waitFor(`document.querySelector('[data-model="timesfm"] [data-action="deploy"]') !== null`)
	var card struct {
		Deployable string
		Disabled   bool
		Text       string
	}
	p.eval(`(() => { const c = document.querySelector('[data-model="timesfm"]');
		return { Deployable: c.dataset.deployable, Disabled: c.querySelector('[data-action="deploy"]').disabled, Text: c.textContent }; })()`, &card)
	if card.Deployable != "true" || card.Disabled || !strings.Contains(card.Text, "Apache 2.0") || !strings.Contains(card.Text, "Forecasting") {
		t.Fatalf("TimesFM's card = %+v", card)
	}
	p.clickText(`[data-model="timesfm"] button`, "Deploy")
	p.waitFor(`document.querySelector("#garden-deploy-form") !== null && !document.querySelector("#garden-deploy").hidden`)
	var pane struct {
		Options, Model, Endpoint, Checkpoint, Access string
	}
	read := func() {
		p.eval(`({ Options: [...document.querySelectorAll("#garden-resource-id option")].map((o) => o.textContent).join(","),
			Model: document.querySelector("#garden-model-name").value, Endpoint: document.querySelector("#garden-endpoint-name").value,
			Checkpoint: document.querySelector("#garden-checkpoint").textContent, Access: document.querySelector("#garden-endpoint-access").value })`, &pane)
	}
	read()
	if pane.Options != "google/timesfm-2.0,google/timesfm-1.0,google/timesfm-2.5" || pane.Model != "google_timesfm-2.0-one-click-deploy" ||
		pane.Endpoint != pane.Model || !strings.Contains(pane.Checkpoint, "google/timesfm-2.0-500m-pytorch") || pane.Access != "dedicated" {
		t.Errorf("the Deploy pane = %+v", pane)
	}
	p.setField("#garden-resource-id", "publishers/google/models/timesfm@timesfm-1.0-200m")
	read()
	if pane.Model != "google_timesfm-1.0-one-click-deploy" || !strings.Contains(pane.Checkpoint, "google/timesfm-1.0-200m-pytorch") {
		t.Errorf("after choosing google/timesfm-1.0 the pane = %+v", pane)
	}
	p.setField("#garden-endpoint-access", "shared")
	p.clickText(`#garden-deploy-form button`, "Deploy")
	p.waitFor(`location.pathname === "/agent-platform/endpoints" && document.querySelector("#hf-endpoint") !== null`)
	p.waitForWithin(`document.querySelector("#hf-endpoint-state") && document.querySelector("#hf-endpoint-state").textContent === "Ready"`, time.Minute)
	var ep struct{ Title, Publisher string }
	p.eval(`({ Title: document.querySelector("#hf-endpoint h2").textContent, Publisher: document.querySelector("#hf-endpoint-publisher").textContent })`, &ep)
	if ep.Title != "google_timesfm-1.0-one-click-deploy" || ep.Publisher != "publishers/google/models/timesfm@timesfm-1.0-200m" {
		t.Errorf("the endpoint = %+v", ep)
	}
	p.clickText("#hf-test button", "Predict")
	p.waitFor(`document.querySelector("#hf-test-output").textContent.startsWith("point_forecast (7 steps): [17.00, 18.00")`)

	var deployments struct {
		Endpoints []modelgarden.Endpoint
		Models    []modelgarden.Model
	}
	b, _ := os.ReadFile(state)
	if err := json.Unmarshal(b, &deployments); err != nil || len(deployments.Endpoints) != 1 || len(deployments.Models) != 1 {
		t.Fatalf("deployments = %s", b)
	}
	if e, m := deployments.Endpoints[0], deployments.Models[0]; e.Dedicated || m.Engine != modelgarden.EngineTimesFMV1 ||
		m.Revision != "0581e2c56cb06feb51cfd98fc2b4005b74f7187b" {
		t.Errorf("endpoint %+v, model %+v; want a shared endpoint serving TimesFM 1.0's pinned checkpoint", e, m)
	}
	cluster.mu.Lock()
	defer cluster.mu.Unlock()
	for _, env := range cluster.env {
		if env["RUNTIME"] != modelgarden.EngineTimesFMV1 || env["TIMESFM_HORIZON"] != "256" || env["HF_TOKEN"] != "" {
			t.Errorf("the workload's environment = %v", env)
		}
	}
}
