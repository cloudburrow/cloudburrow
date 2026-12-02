package modelgarden

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/hfmodels"
	"google.golang.org/grpc/codes"
)

func TestResolvePublisherModel(t *testing.T) {
	for name, want := range map[string]string{
		"publishers/google/models/timesfm":                    "google/timesfm-2.0-500m-pytorch",
		"publishers/google/models/timesfm@001":                "google/timesfm-2.0-500m-pytorch",
		"publishers/google/models/timesfm2":                   "google/timesfm-2.0-500m-pytorch",
		"publishers/google/models/timesfm2@timesfm-2.0-500m":  "google/timesfm-2.0-500m-pytorch",
		"publishers/google/models/timesfm@timesfm-1.0-200m":   "google/timesfm-1.0-200m-pytorch",
		"publishers/google/models/timesfm@google/timesfm-1.0": "google/timesfm-1.0-200m-pytorch",
		"publishers/google/models/timesfm@timesfm-2.5":        "google/timesfm-2.5-200m-pytorch",
	} {
		c, hf, err := ResolvePublisherModel(name)
		if err != nil || hf != "" || c.HFModelID != want || len(c.Revision) != 40 || !strings.HasPrefix(c.Name(), c.Model+"@") {
			t.Errorf("%s = %+v, %q, %v; want %s", name, c, hf, err, want)
		}
	}
	if _, hf, err := ResolvePublisherModel("publishers/hf-google/models/timesfm-2.0-500m-pytorch@001"); err != nil || hf != "google/timesfm-2.0-500m-pytorch" {
		t.Errorf("Model Garden's Hugging Face name = %q, %v", hf, err)
	}
	for name, code := range map[string]codes.Code{
		"publishers/google/models/gemma3":                    codes.NotFound,
		"publishers/google/models/timesfm2@timesfm-1.0-200m": codes.NotFound,
		"publishers/google/models/timesfm@timesfm-3.0":       codes.NotFound, // license:other (#2295)
		"publishers/hf-google/models/x@002":                  codes.NotFound,
		"google/timesfm":                                     codes.InvalidArgument,
		"projects/p/publishers/google/models/timesfm":        codes.InvalidArgument,
	} {
		if _, _, err := ResolvePublisherModel(name); apierror.From(err).Code != code {
			t.Errorf("%s: %v; want code %d", name, err, code)
		}
	}
	if v := TimesFMVersionOf("google/timesfm-1.0-200m-pytorch"); v != "1.0" {
		t.Errorf("TimesFMVersionOf = %q", v)
	}
}

// timesFMHub answers the Hub's API for TimesFM 1.0's and 2.0's PyTorch
// repositories at their pinned commits only, and a JAX-only one.
func timesFMHub(t *testing.T) *httptest.Server {
	t.Helper()
	card := func(id, sha string, files ...string) any {
		var sib []any
		for _, f := range files {
			sib = append(sib, map[string]any{"rfilename": f, "size": 100})
		}
		return map[string]any{"id": id, "sha": sha, "pipeline_tag": "time-series-forecasting", "library_name": "timesfm",
			"tags": []string{"timesfm", "time-series-forecasting"}, "gated": false, "cardData": map[string]any{"license": "apache-2.0"},
			"siblings": sib}
	}
	cards := map[string]any{
		"/api/models/google/timesfm-2.0-500m-pytorch/revision/" + timesFM20.Revision: card(timesFM20.HFModelID, timesFM20.Revision,
			"config.json", "model.safetensors", "torch_model.ckpt"),
		"/api/models/google/timesfm-1.0-200m-pytorch/revision/" + timesFM10.Revision: card(timesFM10.HFModelID, timesFM10.Revision,
			"torch_model.ckpt"),
		"/api/models/google/timesfm-1.0-200m": card("google/timesfm-1.0-200m", strings.Repeat("ab", 20),
			"checkpoints/checkpoint_1100000/state/checkpoint"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("%s was read with a token", r.URL.Path)
		}
		c, ok := cards[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(c)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A publisher model deploys its pinned checkpoint on the timesfm-v1
// runtime, named as Model Garden's one-click deployments are, and records
// the version it was deployed as.
func TestDeployPublisherTimesFM(t *testing.T) {
	hub := timesFMHub(t)
	var seen []string
	c := &fakeCluster{engine: fakePipeline(t, &seen)}
	dir := t.TempDir()
	m := &Manager{Instance: "t", StateFile: filepath.Join(dir, "deployments.json"), Cluster: c, ReadyTimeout: 20 * time.Second,
		Models: &hfmodels.Manager{Dir: filepath.Join(dir, "hf"), Base: hub.URL, Token: func() string { return "" }}}
	ctx := context.Background()
	for _, tc := range []struct{ name, horizon, display string }{
		{"publishers/google/models/timesfm2", "128", "google_timesfm-2.0-one-click-deploy"},
		{"publishers/google/models/timesfm@timesfm-1.0-200m", "256", "google_timesfm-1.0-one-click-deploy"},
	} {
		v, _, err := ResolvePublisherModel(tc.name)
		if err != nil {
			t.Fatal(err)
		}
		p, err := m.Prepare(ctx, Request{Project: "p", Location: "us-central1", Publisher: v})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if err := m.Run(ctx, "p", "us-central1", p); err != nil {
			t.Fatal(err)
		}
		w := c.applied[workloadName(p.Endpoint)]
		model, _ := m.Model("p", "us-central1", p.Model)
		ep, _ := m.Endpoint("p", "us-central1", p.Endpoint)
		if p.PublisherModel != v.Name() || model.Publisher != v.Name() || model.Engine != EngineTimesFMV1 || model.Revision != v.Revision ||
			model.DisplayName != tc.display || ep.DisplayName != tc.display || model.HFModelID != v.HFModelID {
			t.Errorf("%s: prepared %+v, model %+v, endpoint %q", tc.name, p, model, ep.DisplayName)
		}
		if w.Env["RUNTIME"] != EngineTimesFMV1 || w.Env["HF_REVISION"] != v.Revision || w.Env["MODEL_FILES"] != "torch_model.ckpt" ||
			w.Env["TIMESFM_HORIZON"] != tc.horizon || w.Env["HF_HUB_DISABLE_IMPLICIT_TOKEN"] != "1" || w.Env["HF_TOKEN"] != "" ||
			!strings.Contains(w.Files["requirements.txt"], "jax==0.7.1") || !strings.Contains(w.Files["requirements-nodeps.txt"], "timesfm==1.3.0") ||
			!strings.Contains(w.Files["constraints.txt"], "timesfm==1.3.0") || !strings.Contains(w.Files["timesfm_server.py"], "TimesFMV1") {
			t.Errorf("%s: workload env %+v", tc.name, w.Env)
		}
	}
	// A JAX-only TimesFM repository has no PyTorch checkpoint to serve.
	if _, _, _, err := m.Choose(ctx, "google/timesfm-1.0-200m"); err == nil || !strings.Contains(err.Error(), "torch_model.ckpt") {
		t.Errorf("a JAX checkpoint: %v", err)
	}
	// Without a cluster a publisher model is refused before anything is
	// created.
	docker := &Manager{StateFile: filepath.Join(dir, "d.json"), Models: m.Models}
	v20, _, _ := ResolvePublisherModel("publishers/google/models/timesfm2")
	if _, err := docker.Prepare(ctx, Request{Project: "p", Location: "us-central1", Publisher: v20}); apierror.From(err).Code != codes.FailedPrecondition {
		t.Errorf("no cluster: %v", err)
	}
	// TimesFM 2.5's repository stays on the timesfm 3.0.2 runtime, with
	// XReg's packages.
	if r := runtimeConfig(EngineTimesFM)["requirements.txt"]; !strings.Contains(r, "timesfm==3.0.2") || !strings.Contains(r, "jax==0.10.2") ||
		!strings.Contains(r, "scikit-learn==1.9.1") {
		t.Errorf("timesfm requirements = %s", r)
	}
}
