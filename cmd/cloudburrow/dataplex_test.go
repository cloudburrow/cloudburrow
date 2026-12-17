package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDataplexPathsAreNotCloudAssets (#3041): a Dataplex zone's assets end
// in /assets as Cloud Asset's ListAssets does; they are routed to
// Dataplex, and a project's ListAssets stays Cloud Asset's.
func TestDataplexPathsAreNotCloudAssets(t *testing.T) {
	for path, dataplex := range map[string]bool{
		"/v1/projects/p/locations/us-central1/lakes/l/zones/z/assets":     true,
		"/v1/projects/p/locations/us-central1/lakes/l/zones/z/assets/a":   true,
		"/v1/projects/p/locations/us-central1/lakes/l/zones/z/entities/e": true,
		"/v1/projects/p/locations/us-central1/operations/operation-1":     true,
		"/v1/projects/p/assets": false,
		"/v1/projects/p/locations/us-central1/repositories/r/workspaces/w": false,
	} {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		if isDataplexPath(r) != dataplex {
			t.Errorf("isDataplexPath(%s) = %v; want %v", path, !dataplex, dataplex)
		}
		if dataplex && isAssetPath(r) {
			t.Errorf("isAssetPath(%s) = true; it is Dataplex's", path)
		}
	}
	if !isAssetPath(httptest.NewRequest(http.MethodGet, "/v1/projects/p/assets", nil)) {
		t.Error("a project's ListAssets is no longer Cloud Asset's")
	}
}

// TestDataplexJSONAcceptsGzipBodies (#3041): Google's Dataplex templates'
// Java client gzips its request bodies; the body reaches the API decoded.
func TestDataplexJSONAcceptsGzipBodies(t *testing.T) {
	var got string
	h := gunzipRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b) + "|" + r.Header.Get("Content-Encoding")
	}))
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(`{"id":"people"}`))
	_ = zw.Close()
	r := httptest.NewRequest(http.MethodPost, "/v1/projects/p/locations/l/lakes/k/zones/z/entities", &buf)
	r.Header.Set("Content-Encoding", "gzip")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got != `{"id":"people"}|` {
		t.Errorf("the handler read %q; want the decoded body", got)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader(`{}`)))
	if got != `{}|` {
		t.Errorf("a plain body read %q", got)
	}
	w := httptest.NewRecorder()
	bad := httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader(`not gzip`))
	bad.Header.Set("Content-Encoding", "gzip")
	h.ServeHTTP(w, bad)
	if w.Code != http.StatusBadRequest {
		t.Errorf("a body that is not gzip = %d; want 400", w.Code)
	}
}
