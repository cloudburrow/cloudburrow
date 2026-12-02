package modelgarden

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// BigQuery's TimesFM (#2293). AI.FORECAST, AI.DETECT_ANOMALIES and
// AI.EVALUATE run on "the TimesFM model built into BigQuery ML"
// (https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/bigqueryml-syntax-ai-forecast,
// read 2026-11-29), which the user never deploys. CloudBurrow's is the
// timesfm runtime of #2288 as an instance-managed workload on the
// instance's cluster, started the first time one of those functions
// runs and kept after: one Deployment, TimesFMServiceName, in no project's
// Endpoints, serving TimesFM 2.5 (google/timesfm-2.5-200m-pytorch at
// TimesFMRevision, Apache-2.0, public, downloaded anonymously in the pod)
// in its dynamic mode (runtime/timesfm_server.py): a context window per
// series and horizons up to TimesFMServiceHorizon, as BigQuery's
// arguments allow.
//
// TimesFMService is its broker on the host, which the BigQuery front
// reaches through cloudburrow-host: POST TimesFMForecastPath takes the
// runtime's {"instances": [...]} and answers its {"predictions": [...]},
// starting the workload first when it is not running.

// TimesFMServiceName is the workload, TimesFMModel the checkpoint and
// TimesFMRevision its pinned commit (read 2026-11-29 from the Hub's API,
// anonymously: library timesfm, license apache-2.0, not gated; files
// config.json and model.safetensors).
const (
	TimesFMServiceName = "bigquery-timesfm"
	TimesFMModel       = "google/timesfm-2.5-200m-pytorch"
	TimesFMRevision    = "1d952420fba87f3c6dee4f240de0f1a0fbc790e3"
	// TimesFMServiceHorizon is AI.FORECAST's most steps for TimesFM 2.5,
	// and TimesFMServiceContext its largest context window.
	TimesFMServiceHorizon = 10000
	TimesFMServiceContext = 15360
	// TimesFMForecastPath is the broker's one route.
	TimesFMForecastPath = "/v1/timesfm:forecast"
)

// TimesFMService runs BigQuery's TimesFM on the instance's cluster.
type TimesFMService struct {
	Cluster Cluster
	Client  *http.Client
	// ReadyTimeout bounds the workload's first start (the image pull,
	// PyTorch's CPU build, timesfm and the 925 MB checkpoint); 30 minutes
	// when zero.
	ReadyTimeout time.Duration
	// Logf, when set, is told of the workload's start.
	Logf func(format string, args ...any)

	start sync.Mutex // one start at a time
	mu    sync.Mutex
	port  int
}

// TimesFMWorkload is the workload: the timesfm engine's pod in its dynamic
// mode.
func TimesFMWorkload() Workload {
	eng := engines[EngineTimesFM]
	pod := eng.Pod(Plan{HFID: TimesFMModel, Revision: TimesFMRevision, Task: "time-series-forecasting"})
	pod.Env["TIMESFM_DYNAMIC"] = "1"
	pod.Env["TIMESFM_HORIZON"] = strconv.Itoa(TimesFMServiceHorizon)
	pod.Env["TIMESFM_CONTEXT"] = strconv.Itoa(TimesFMServiceContext)
	// Anonymous downloads only: no token is looked for.
	pod.Env["HF_HUB_DISABLE_IMPLICIT_TOKEN"] = "1"
	return Workload{Name: TimesFMServiceName, Image: eng.Image, Command: pod.Command, Args: pod.Args, Env: pod.Env,
		Files: pod.Files, HealthRoute: eng.HealthRoute, Labels: map[string]string{k8s.ServiceLabel: "bigquery"}}
}

func (s *TimesFMService) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return &http.Client{}
}

func (s *TimesFMService) timeout() time.Duration {
	if s.ReadyTimeout > 0 {
		return s.ReadyTimeout
	}
	return 30 * time.Minute
}

func (s *TimesFMService) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// healthy reports whether the runtime answers its health route on port.
func (s *TimesFMService) healthy(ctx context.Context, port int) bool {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(c, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", port), nil)
	resp, err := s.client().Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// Ensure starts the workload when it is not running, waits until it is
// ready and returns the host port of its tunnel.
func (s *TimesFMService) Ensure(ctx context.Context) (int, error) {
	if s.Cluster == nil {
		return 0, fmt.Errorf("this instance has no cluster to run TimesFM on")
	}
	s.mu.Lock()
	port := s.port
	s.mu.Unlock()
	if port > 0 && s.healthy(ctx, port) {
		return port, nil
	}
	s.start.Lock()
	defer s.start.Unlock()
	s.mu.Lock()
	port = s.port
	s.mu.Unlock()
	if port > 0 && s.healthy(ctx, port) {
		return port, nil
	}
	o, err := s.Cluster.Observe(ctx, TimesFMServiceName)
	if err != nil {
		return 0, fmt.Errorf("read the TimesFM workload: %w", err)
	}
	if o.Phase == PhaseMissing || o.Phase == PhaseFailed {
		if o.Phase == PhaseFailed {
			_ = s.Cluster.Remove(ctx, TimesFMServiceName)
		}
		s.logf("starting BigQuery's TimesFM (%s @ %s, Apache-2.0) on the instance's cluster: the first run installs "+
			"PyTorch's CPU build and timesfm and downloads the 925 MB checkpoint", TimesFMModel, TimesFMRevision[:12])
		if err := s.Cluster.Apply(ctx, TimesFMWorkload(), ""); err != nil {
			return 0, err
		}
	}
	deadline := time.Now().Add(s.timeout())
	for {
		o, err := s.Cluster.Observe(ctx, TimesFMServiceName)
		if err == nil {
			switch o.Phase {
			case PhaseFailed:
				return 0, fmt.Errorf("TimesFM did not start: %s", o.Message)
			case PhaseMissing:
				return 0, fmt.Errorf("the TimesFM workload was deleted while it started")
			case PhaseReady:
				if p, ferr := s.Cluster.Forward(ctx, TimesFMServiceName); ferr == nil && s.healthy(ctx, p) {
					s.mu.Lock()
					s.port = p
					s.mu.Unlock()
					s.logf("BigQuery's TimesFM is ready")
					return p, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("TimesFM did not become ready within %s: %s", s.timeout(),
				s.Cluster.Logs(context.Background(), TimesFMServiceName, 12))
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Close closes the tunnel; the workload stays, as the cluster keeps it.
func (s *TimesFMService) Close() {
	if s.Cluster != nil {
		s.Cluster.Unforward(TimesFMServiceName)
	}
	s.mu.Lock()
	s.port = 0
	s.mu.Unlock()
}

// ServeHTTP serves POST TimesFMForecastPath.
func (s *TimesFMService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != TimesFMForecastPath {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	port, err := s.Ensure(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/predict", port), bytes.NewReader(body))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client().Do(req)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "TimesFM did not answer: "+err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
