package backupdr

import (
	"net/http"
	"testing"
)

// TestWaitComputeNotFound2494: a restore whose Compute Engine insert
// failed because its snapshot went with its vault (the operation's
// httpErrorStatusCode 404) fails NOT_FOUND with Compute's message; other
// failures stay INTERNAL.
func TestWaitComputeNotFound2494(t *testing.T) {
	msg := "The resource 'projects/p/global/snapshots/s' was not found"
	op := func(code float64) map[string]any {
		return map[string]any{"name": "op-1", "status": "DONE", "httpErrorStatusCode": code,
			"error": map[string]any{"errors": []any{map[string]any{"code": "RESOURCE_NOT_FOUND", "message": msg}}}}
	}
	err := waitCompute(nil, "p", "us-central1", op(404))
	if ae := asAPIError(err); ae.code != http.StatusNotFound || ae.status != "NOT_FOUND" || ae.msg != msg {
		t.Errorf("404: %d %s %q, want 404 NOT_FOUND %q", ae.code, ae.status, ae.msg, msg)
	}
	if ae := asAPIError(waitCompute(nil, "p", "us-central1", op(400))); ae.code != http.StatusInternalServerError {
		t.Errorf("400: %d %s, want INTERNAL", ae.code, ae.status)
	}
}
