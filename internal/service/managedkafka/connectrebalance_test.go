package managedkafka

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

const (
	rebalanceCluster   = "projects/p/locations/us-central1/connectClusters/cc"
	rebalanceConnector = rebalanceCluster + "/connectors/ps-sink"
	staleConfig        = `{"error_code":409,"message":"Cannot complete request momentarily due to stale configuration (typically caused by a concurrent config change)"}`
)

// rebalanceServer is a Server with one ACTIVE Connect cluster whose
// workers answer with h, and one connector on it.
func rebalanceServer(t *testing.T, h http.HandlerFunc) *Server {
	t.Helper()
	ws := httptest.NewServer(h)
	t.Cleanup(ws.Close)
	s := &Server{}
	s.connect = map[string]*connectClusterRecord{rebalanceCluster: {
		C:        &mkpb.ConnectCluster{Name: rebalanceCluster, State: mkpb.ConnectCluster_ACTIVE},
		restAddr: strings.TrimPrefix(ws.URL, "http://"),
	}}
	s.connectors = map[string]*connectorRecord{rebalanceConnector: {C: &mkpb.Connector{Name: rebalanceConnector}}}
	return s
}

// The workers' momentary 409 during a rebalance (main's run 47571039571:
// RestartConnector right after an update failed with a 500 carrying it) is
// waited through: the restart is tried again and succeeds.
func TestConnectRESTWaitsThroughARebalance(t *testing.T) {
	var calls atomic.Int32
	s := rebalanceServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Write([]byte(`{"name":"ps-sink","connector":{"state":"RUNNING"},"tasks":[]}`))
			return
		}
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(staleConfig))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/connectors/ps-sink/restart" || r.URL.Query().Get("includeTasks") != "true" {
			t.Errorf("the workers got %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusAccepted)
	})
	if _, err := s.Connect().RestartConnector(context.Background(), &mkpb.RestartConnectorRequest{Name: rebalanceConnector}); err != nil {
		t.Fatalf("RestartConnector through a rebalance: %v", err)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("the restart was sent %d times, want 3 (two 409s, then the restart)", n)
	}
}

// A rebalance that outlasts the wait is UNAVAILABLE (503, retryable), not
// an internal error; a 409 that is no rebalance is not retried.
func TestConnectRESTRebalanceOutlastingTheWaitIsUnavailable(t *testing.T) {
	old := connectRebalanceWait
	connectRebalanceWait = time.Second
	t.Cleanup(func() { connectRebalanceWait = old })
	s := rebalanceServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(staleConfig))
	})
	_, err := s.Connect().RestartConnector(context.Background(), &mkpb.RestartConnectorRequest{Name: rebalanceConnector})
	if e := apierror.From(err); e.Code != codes.Unavailable || !strings.Contains(e.Message, "rebalancing") {
		t.Errorf("a lasting rebalance = %v; want UNAVAILABLE naming the rebalance", err)
	}

	var calls atomic.Int32
	s = rebalanceServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error_code":409,"message":"Connector ps-sink already exists"}`))
	})
	_, err = s.Connect().PauseConnector(context.Background(), &mkpb.PauseConnectorRequest{Name: rebalanceConnector})
	if e := apierror.From(err); e.Code != codes.Aborted || calls.Load() != 1 {
		t.Errorf("another 409 = %v after %d calls; want ABORTED after 1", err, calls.Load())
	}
}

// A worker forwarding a write to a leader that is moving answers 500 "IO
// Error trying to forward REST request" (#2680's run: CreateConnector
// right after the Connect cluster was ACTIVE): waited through as well.
func TestConnectRESTWaitsThroughALeaderForward2680(t *testing.T) {
	var calls atomic.Int32
	s := rebalanceServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Write([]byte(`{"name":"ps-sink","connector":{"state":"RUNNING"},"tasks":[]}`))
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error_code":500,"message":"IO Error trying to forward REST request: java.net.ConnectException: Connection refused"}`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	if _, err := s.Connect().RestartConnector(context.Background(), &mkpb.RestartConnectorRequest{Name: rebalanceConnector}); err != nil {
		t.Fatalf("RestartConnector through a leader's move: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("the restart was sent %d times, want 2", n)
	}
	if rebalancing([]byte(`{"error_code":500,"message":"Failed to create connector"}`), 500) {
		t.Error("another 500 is taken for a rebalance")
	}
}
