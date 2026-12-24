//go:build compat

package compat

import (
	"context"
	"net/http"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
	"google.golang.org/grpc/metadata"
)

// The methods that answer credential material need a credential this
// instance issued (#3386), as Secret Manager's payloads do (#3385). The
// harness's calls of them present the instance's own token, as a workload's
// client library does.

// authed is ctx with the instance's access token as the call's bearer
// credential, for one call of a gRPC client made without credentials.
func authed(t *testing.T, h *Harness, ctx context.Context) context.Context {
	t.Helper()
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+instanceToken(t, h))
}

// bearerHeader is the Authorization value with the instance's token, for
// one call of a REST client made without credentials.
func bearerHeader(t *testing.T, h *Harness) string {
	t.Helper()
	return "Bearer " + instanceToken(t, h)
}

// instanceHTTPClient is an HTTP client that presents the instance's token.
func instanceHTTPClient(t *testing.T, h *Harness) *http.Client {
	t.Helper()
	hc := &http.Client{Transport: bearerTransport{http.DefaultTransport, instanceToken(t, h)}}
	t.Cleanup(hc.CloseIdleConnections)
	return hc
}

// authedStorageClient is storageClient presenting the instance's token,
// for hmacKeys.create, which answers a secret (#3386).
func authedStorageClient(t *testing.T, h *Harness) *storage.Client {
	t.Helper()
	storageClient(t, h)
	endpoint := h.Endpoint(EnvStorage)
	c, err := storage.NewClient(h.Context(), storage.WithDisabledClientMetrics(),
		option.WithHTTPClient(instanceHTTPClient(t, h)), option.WithEndpoint(endpoint+"/storage/v1/"))
	if err != nil {
		t.Fatalf("storage.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// withBearer sets the instance's token on one call of a REST
// (google.golang.org/api) client made without credentials.
func withBearer[C interface{ Header() http.Header }](t *testing.T, h *Harness, call C) C {
	t.Helper()
	call.Header().Set("Authorization", bearerHeader(t, h))
	return call
}
