package compute

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// TestOpenPathOnlyWhatGoogleServesAnonymously (#3413): the Compute port
// serves without a credential only what Google publishes (the CSEK
// certificate, the CA, IAP's keys), a browser's sign-in redirects and a
// VM's guest; the xDS API of proxyless gRPC and its bootstrap, as Traffic
// Director, take a credential the instance issued.
func TestOpenPathOnlyWhatGoogleServesAnonymously(t *testing.T) {
	served := 0
	h := apiauth.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		w.WriteHeader(http.StatusOK)
	}), apiauth.Options{Envelope: apiauth.V1Envelope, Open: OpenPath})
	grpcReq := func(path, auth string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(""))
		r.ProtoMajor, r.ProtoMinor = 2, 0
		r.Header.Set("Content-Type", "application/grpc")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		return r
	}
	get := func(path, auth string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		return r
	}
	open := []string{CSEKCertPath, LBCAPath, IAPKeysPath, GuestPrefix + "tok/computeMetadata/v1/instance/id",
		IAPRedirectPrefix + "c.apps.googleusercontent.com:handleRedirect", IAPWorkforceCallbackPrefix + "pool/providers/p"}
	for _, p := range open {
		served = 0
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, get(p, ""))
		if served != 1 {
			t.Errorf("GET %s without a credential = %d; want it served", p, rec.Code)
		}
	}
	// Closed: the xDS API (gRPC, state of the world and delta), its
	// bootstrap and the API itself.
	const sotw = "/envoy.service.discovery.v3.AggregatedDiscoveryService/StreamAggregatedResources"
	const delta = "/envoy.service.discovery.v3.AggregatedDiscoveryService/DeltaAggregatedResources"
	for _, p := range []string{sotw, delta} {
		for _, auth := range []string{"", "Bearer not-issued"} {
			served = 0
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, grpcReq(p, auth))
			if served != 0 || rec.Header().Get("Grpc-Status") != "16" {
				t.Errorf("xDS %s with %q = served %d, grpc-status %q; want UNAUTHENTICATED", p, auth, served, rec.Header().Get("Grpc-Status"))
			}
		}
		served = 0
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, grpcReq(p, apiauthtest.Bearer()))
		if served != 1 {
			t.Errorf("xDS %s with an issued credential not served: %d %v", p, rec.Code, rec.Header())
		}
	}
	// A gRPC call to an open path is no open request.
	served = 0
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, grpcReq(GuestPrefix+"tok/x", ""))
	if served != 0 {
		t.Errorf("a gRPC call under the guest prefix was served without a credential")
	}
	for _, p := range []string{XDSBootstrapPath + "?project=p", Prefix + "projects/p/zones/z/instances"} {
		served = 0
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, get(p, ""))
		if served != 0 || rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without a credential = %d, served %d; want 401", p, rec.Code, served)
		}
		served = 0
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, get(p, apiauthtest.Bearer()))
		if served != 1 {
			t.Errorf("GET %s with an issued credential = %d; want it served", p, rec.Code)
		}
	}
}

// TestXDSBootstrapJWTCallCreds (#3413): the TLS bootstrap's
// jwt-token-file names gRFC A97's call credentials on its xDS server, so
// a client presents the JWT on its xDS calls; without it there are none.
func TestXDSBootstrapJWTCallCreds(t *testing.T) {
	tls := XDSBootstrapTLS("127.0.0.1:1", "p", "default", XDSFiles{CA: "/ca"}, nil, "")
	if got := withJWTCallCreds(tls, ""); got != tls {
		t.Errorf("no file changed the bootstrap: %s", got)
	}
	var b struct {
		XDSServers []struct {
			CallCreds []struct {
				Type   string `json:"type"`
				Config struct {
					File string `json:"jwt_token_file"`
				} `json:"config"`
			} `json:"call_creds"`
			ChannelCreds []struct {
				Type string `json:"type"`
			} `json:"channel_creds"`
		} `json:"xds_servers"`
	}
	if err := json.Unmarshal([]byte(withJWTCallCreds(tls, "/tok.jwt")), &b); err != nil {
		t.Fatal(err)
	}
	if len(b.XDSServers) != 1 || len(b.XDSServers[0].CallCreds) != 1 || b.XDSServers[0].CallCreds[0].Type != "jwt_token_file" ||
		b.XDSServers[0].CallCreds[0].Config.File != "/tok.jwt" || b.XDSServers[0].ChannelCreds[0].Type != "tls" {
		t.Errorf("bootstrap with a JWT file = %+v", b)
	}
}
