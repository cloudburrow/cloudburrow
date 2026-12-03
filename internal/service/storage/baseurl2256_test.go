package storage

import (
	"net/http/httptest"
	"testing"
)

// TestBaseURLForwardedGoogleHost (#2256): a request a Dataflow job's relay
// sends with the instance's Host and X-Forwarded-Host storage.googleapis.com
// gets Google's URLs (a resumable upload's Location); any other forwarded
// name is ignored.
func TestBaseURLForwardedGoogleHost(t *testing.T) {
	r := httptest.NewRequest("POST", "http://10.0.0.5:4443/upload/storage/v1/b/b/o", nil)
	if got := baseURL(r); got != "http://10.0.0.5:4443" {
		t.Errorf("baseURL = %q; want the request's own host", got)
	}
	r.Header.Set("X-Forwarded-Host", "storage.googleapis.com")
	if got := baseURL(r); got != "https://storage.googleapis.com" {
		t.Errorf("baseURL with X-Forwarded-Host storage.googleapis.com = %q", got)
	}
	r.Header.Set("X-Forwarded-Host", "evil.example.com")
	if got := baseURL(r); got != "http://10.0.0.5:4443" {
		t.Errorf("baseURL with another X-Forwarded-Host = %q; want the request's own host", got)
	}
}
