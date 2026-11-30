package bigqueryfront

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A read whose dial is refused, as the storage Service refuses one while
// its pod is not ready, is sent again until Cloud Storage answers: the
// CREATE MODEL of TestBigQueryMLImportedONNXModelOverImages in main's run
// 46370230558 was refused once and failed.
func TestStorageReadRetriesARefusedDial(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // refused until the server below starts
	served := make(chan *httptest.Server, 1)
	go func() {
		time.Sleep(400 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			served <- nil
			return
		}
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"m.onnx","size":"4"}`))
		}))
		srv.Listener.Close()
		srv.Listener = l
		srv.Start()
		served <- srv
	}()
	defer func() {
		if srv := <-served; srv != nil {
			srv.Close()
		}
	}()
	s := newStorageReader("http://" + addr)
	var obj struct {
		Name string `json:"name"`
	}
	start := time.Now()
	status, err := s.do(context.Background(), "/storage/v1/b/b/o/m.onnx", &obj)
	if err != nil || status != http.StatusOK || obj.Name != "m.onnx" {
		t.Fatalf("read after %s: %d %v %q; want the object once Cloud Storage answers", time.Since(start), status, err, obj.Name)
	}
	if took := time.Since(start); took < 300*time.Millisecond {
		t.Fatalf("answered after %s, before the server started: the dial was not refused", took)
	}
}

// Cloud Storage that never answers fails the read once storageRetryFor
// is spent, or the request's context ends, and a statement that read a
// model from it is answered 503 backendError, BigQuery's temporary
// failure, not 404 notFound: nothing says the object is missing.
func TestStorageUnreachableIsBackendError(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	defer func(d time.Duration) { storageRetryFor = d }(storageRetryFor)
	storageRetryFor = 300 * time.Millisecond
	f := front{storage: newStorageReader(dead.URL)}
	start := time.Now()
	_, _, code, msg := f.readImportedModel(context.Background(), "gs://b/m.onnx", "ONNX", []string{".onnx"}, 1<<20, "1 MB")
	if took := time.Since(start); took < storageRetryFirst || took > 5*time.Second {
		t.Errorf("gave up after %s; want a retry within storageRetryFor (300ms)", took)
	}
	if code != http.StatusServiceUnavailable || strings.HasPrefix(msg, "Not found") || !strings.Contains(msg, "did not answer") || !strings.Contains(msg, "Nothing was run.") {
		t.Fatalf("%d %q; want 503 saying Cloud Storage did not answer", code, msg)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	storageRetryFor = time.Minute
	start = time.Now()
	if _, err := f.storage.do(ctx, "/storage/v1/b/b/o/m.onnx", nil); err == nil {
		t.Fatal("a read of a dead Cloud Storage succeeded")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("a read whose context ended after 100ms tried for %s", took)
	}
}
