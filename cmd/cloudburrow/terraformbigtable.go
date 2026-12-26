package main

// The provider's Bigtable gRPC clients' credential (#3413). The provider's
// google_bigtable_table, _gc_policy and the data calls behind them use the
// Go bigtable clients, which BIGTABLE_EMULATOR_HOST points at this
// instance (bigtableHost). Given that variable they dial it in plaintext
// with option.WithoutAuthentication: they send no credential, and the
// provider gives them none, whatever credentials or access_token its block
// sets. Every API here needs a credential the instance issued, so the
// wrapper points the variable at a front of its own on the host's
// loopback for the run: it forwards each call to the Bigtable port with
// the credential the provider was configured with (the instance's
// credentials file, or the access token the user gave), and to nothing
// else.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// terraformTokenSource is auth's credential as a token source: the access
// token as given, or the credentials file's tokens, which its token_uri,
// this instance's token endpoint (checkLocalKeyFile), mints.
func terraformTokenSource(cfg config.Config, auth terraformAuth) (oauth2.TokenSource, error) {
	if auth.accessToken != "" {
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: auth.accessToken, TokenType: "Bearer"}), nil
	}
	if auth.credentials == "" {
		return nil, errors.New("the run has no credential")
	}
	body, err := os.ReadFile(auth.credentials)
	if err != nil {
		return nil, err
	}
	if err := checkLocalKeyFile(cfg, body); err != nil {
		return nil, fmt.Errorf("the credentials file %w", err)
	}
	creds, err := google.CredentialsFromJSON(context.Background(), body, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, err
	}
	return oauth2.ReuseTokenSource(nil, creds.TokenSource), nil
}

// startTerraformBigtableFront starts the run's front of target, the
// instance's Bigtable port, and returns its address and the call that
// stops it.
func startTerraformBigtableFront(cfg config.Config, target string, auth terraformAuth, stderr func(string, ...any)) (string, func(), error) {
	ts, err := terraformTokenSource(cfg, auth)
	if err != nil {
		return "", nil, err
	}
	ln, err := portrange.Listen("tcp", net.JoinHostPort(cfg.BindAddress, "0"))
	if err != nil {
		return "", nil, fmt.Errorf("start the Bigtable credential front: %w", err)
	}
	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)
	dial := (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", target
			pr.Out.Host = target
		},
		// Every dial is of target, whatever a request names.
		Transport: &http.Transport{Protocols: &h2c, Proxy: nil, DisableCompression: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) { return dial(ctx, network, target) }},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				stderr("cloudburrow terraform: the Bigtable credential front: %s: %v", r.URL.Path, err)
			}
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "14")
			w.WriteHeader(http.StatusOK)
		},
		ErrorLog: log.New(stderrWriter(stderr), "", 0),
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			http.Error(w, "the Bigtable credential front serves gRPC only", http.StatusBadRequest)
			return
		}
		tok, err := ts.Token()
		if err != nil {
			stderr("cloudburrow terraform: the Bigtable credential front: %v", err)
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "16")
			w.Header().Set("Grpc-Message", "cloudburrow:%20the%20run%20has%20no%20credential")
			w.WriteHeader(http.StatusOK)
			return
		}
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		proxy.ServeHTTP(w, r)
	})
	srv := &http.Server{Handler: hostguard.Wrap(handler), Protocols: &h2c, ReadHeaderTimeout: time.Minute,
		ErrorLog: log.New(stderrWriter(stderr), "", 0)}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() { _ = srv.Close() }, nil
}

// stderrWriter is a printf as an io.Writer, for a server's error log.
type stderrWriter func(string, ...any)

func (l stderrWriter) Write(p []byte) (int, error) {
	l("cloudburrow terraform: %s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
