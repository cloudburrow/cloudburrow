package main

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// TestGcloudSetupLocalAIEmbeddingsWithoutRun2454 (#2454): an instance of
// Cloud SQL and AlloyDB with --local-ai-embeddings and no Cloud Run (the
// alloydbai shard's) has gcloud-setup point aiplatform at the local AI
// endpoint, the harness's PREDICTION, not at a refusal, so the compat
// harness's restrictGcloudConfig accepts the configuration.
func TestGcloudSetupLocalAIEmbeddingsWithoutRun2454(t *testing.T) {
	cfg := config.Default()
	cfg.BindAddress = "127.0.0.1"
	cfg.Services = []config.Service{config.ServiceCloudSQL, config.ServiceCloudSQLMySQL, config.ServiceAlloyDB, config.ServiceMonitoring}
	cfg.LocalAI.Embeddings = true
	cfg.Endpoints.LocalAI = 24567
	if serviceEnabled(cfg, config.ServiceRun) {
		t.Fatal("Cloud Run is served")
	}
	if g := gcloudConfiguration(cfg, ""); !strings.Contains(g, "\naiplatform = http://127.0.0.1:24567/\n") {
		t.Errorf("gcloud-setup's aiplatform is not the local AI endpoint:\n%s", g)
	}
	cfg.LocalAI.Embeddings = false
	if g := gcloudConfiguration(cfg, ""); strings.Contains(g, "aiplatform = http://127.0.0.1:24567/") {
		t.Errorf("without the local AI endpoint, aiplatform still names it:\n%s", g)
	}
}

// TestRuntimeFileRecordsLocalAI2454 (#2454): the runtime file records
// whether the local AI endpoint serves a model or embeddings, and
// servedConfig gives a command without up's --local-ai-* flags (the compat
// harness's gcloud-setup --name x) that configuration, so its aiplatform
// override names the endpoint: before, it was written as unserved and the
// harness refused every gcloud test of an instance started with
// --local-ai-embeddings and without Cloud Run.
func TestRuntimeFileRecordsLocalAI2454(t *testing.T) {
	cfg := config.Default()
	cfg.LocalAI.Embeddings = true
	cfg.LocalAI.ModelPath = "/models/gemma.litertlm"
	info := runtimeInfo{Services: []config.Service{config.ServiceCloudSQL}, Settings: settingsOf(cfg)}
	plain := config.Default()
	if localAIServed(servedConfig(plain, runtimeInfo{Services: []config.Service{config.ServiceCloudSQL}}, true)) {
		t.Fatal("served without the endpoint")
	}
	served := servedConfig(plain, info, true)
	if !localAIServed(served) || !served.LocalAI.Embeddings || served.LocalAI.ModelPath != "/models/gemma.litertlm" {
		t.Errorf("servedConfig did not take the local AI settings: %+v", served.LocalAI)
	}
	if notLive := servedConfig(plain, info, false); notLive.LocalAI.Embeddings {
		t.Error("servedConfig applied the local AI settings of an instance that is not running")
	}
}
