package callfront

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/frontstate"
)

// The Datastore front's questions to the Firestore front present the pod's
// credential (#3413): the Firestore front refuses a call without one, and
// the gate took that 401 for an Admin API that did not answer and served a
// database whose key was disabled.
func TestDatastoreGatePresentsThePodsCredential(t *testing.T) {
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "no Metadata-Flavor", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"pod-token","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer md.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(md.URL, "http://"))
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pod-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != frontstate.FirestoreAccessPath {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": int(codes.FailedPrecondition), "message": "The customer-managed encryption key required by the requested resource is not accessible."})
	}))
	defer admin.Close()
	g := newDatastoreGate(strings.TrimPrefix(admin.URL, "http://"))
	if err := g.access(context.Background(), "projects/p/databases/cmek-db"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a database whose key is disabled = %v; want the Admin API's FAILED_PRECONDITION", err)
	}
}
