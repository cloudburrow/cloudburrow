package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/marketplace/marketplacetest"
)

// A console given a Logos transport reads products' logos through it alone
// (the browser tests' fixture, #2389), and still refuses a host outside
// marketplace.LogoHosts before any request.
func TestMarketLogoReadsThroughTheGivenTransport(t *testing.T) {
	s := New("", func(context.Context) Status { return Status{} })
	s.SetMarketplace(&Marketplace{Logos: marketplacetest.Logos()})
	h := s.Handler()
	get := func(u string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/marketplace/logo?u="+url.QueryEscape(u), nil)
		req.Host = "127.0.0.1"
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := get("https://djeqr6to3dedg.cloudfront.net/repo-logos/library/nginx/live/logo-test-2389.png")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
		t.Errorf("a fixture logo: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	if rec := get("https://example.com/logo.png"); rec.Code != http.StatusBadRequest {
		t.Errorf("a logo from another host: %d, want 400", rec.Code)
	}
}
