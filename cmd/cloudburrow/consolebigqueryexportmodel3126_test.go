package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestBigQueryExportModelLeavesALongJobRunning (#3126): Export model starts
// the model's extract job and closes once the job has run exportModelWait,
// as Google's console leaves an export running in Job history; it no
// longer waits for the job's end, which outlasted the console's minute for
// an action when the export built the TensorFlow converter first (main run
// 50141835589). A job that ends within the wait still reports its error.
func TestBigQueryExportModelLeavesALongJobRunning(t *testing.T) {
	if exportModelWait >= bigqueryJobTimeout {
		t.Fatalf("exportModelWait %s must be inside bigqueryJobTimeout %s, inside the console's minute", exportModelWait, bigqueryJobTimeout)
	}
	defer func(w time.Duration) { exportModelWait = w }(exportModelWait)
	exportModelWait = 300 * time.Millisecond

	var state atomic.Value // the job's jobs.get answer
	var inserts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/datasets/d/models/m"):
			fmt.Fprint(w, testModel)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			inserts.Add(1)
			if !strings.Contains(string(b), `"sourceModel"`) || !strings.Contains(string(b), `gs://b/m`) ||
				!strings.Contains(string(b), `"destinationFormat":"ML_TF_SAVED_MODEL"`) {
				t.Errorf("jobs.insert body %s", b)
			}
			fmt.Fprint(w, `{"jobReference":{"projectId":"p","jobId":"j1","location":"US"},"status":{"state":"RUNNING"},
"configuration":{"jobType":"EXTRACT","extract":{}}}`)
		case strings.Contains(r.URL.Path, "/jobs/j1"):
			fmt.Fprint(w, state.Load().(string))
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	p := bigqueryProvider{endpoint: strings.TrimPrefix(api.URL, "http://"), project: "p"}

	// A job still running when the wait is over: the dialog closes.
	state.Store(`{"jobReference":{"projectId":"p","jobId":"j1","location":"US"},"status":{"state":"RUNNING"},"configuration":{"jobType":"EXTRACT","extract":{}}}`)
	began := time.Now()
	if err := p.exportModel(context.Background(), "d", "m", map[string]string{"uri": "gs://b/m"}); err != nil {
		t.Errorf("Export model of a job still running = %v, want nil (it goes on in Job history)", err)
	}
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("Export model waited %s for a running job, want about exportModelWait", d)
	}

	// A job that fails within the wait: its error is the dialog's.
	state.Store(`{"jobReference":{"projectId":"p","jobId":"j1","location":"US"},"configuration":{"jobType":"EXTRACT","extract":{}},
"status":{"state":"DONE","errorResult":{"reason":"invalid","message":"Cannot export model to bucket b"},"errors":[{"reason":"invalid","message":"Cannot export model to bucket b"}]}}`)
	if err := p.exportModel(context.Background(), "d", "m", map[string]string{"uri": "gs://b/m"}); err == nil || !strings.Contains(err.Error(), "Cannot export model to bucket b") {
		t.Errorf("Export model of a failed job = %v, want its error", err)
	}

	// A job that succeeds within the wait.
	state.Store(`{"jobReference":{"projectId":"p","jobId":"j1","location":"US"},"status":{"state":"DONE"},"configuration":{"jobType":"EXTRACT","extract":{}}}`)
	if err := p.exportModel(context.Background(), "d", "m", map[string]string{"uri": "gs://b/m"}); err != nil {
		t.Errorf("Export model of a job done = %v", err)
	}
	if n := inserts.Load(); n != 3 {
		t.Errorf("jobs.insert called %d times, want 3", n)
	}
}
