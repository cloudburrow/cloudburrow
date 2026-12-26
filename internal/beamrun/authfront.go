package beamrun

// A job's credential on its network (#3413). Every service API of the
// instance needs a credential it issued (internal/apiauth), and a
// Dataflow worker VM's clients present its worker service account's
// token. The job's clients here are built in emulator mode (the
// *_EMULATOR_HOST variables, clientEnv) or with credentials that add
// nothing (sitecustomize.py, CbCredentialFactory.java), so they send no
// credential, or the Datastore and Firestore clients' literal
// "Bearer owner", and their one route out, the job's relay (relay.py), is
// TCP only: it cannot add a header to an HTTP/2 stream.
//
// So each instance port the relay reaches is first an auth front on the
// host's loopback, owned by the run: an HTTP/1.1 and h2c (gRPC) proxy to
// that one instance address, which sets Authorization: Bearer with the
// job's account's token on a request that has no credential, or the
// emulator clients' "owner", and leaves any other credential as it came.
// The token is minted by Docker.Token for the job's service account and
// again at half its life (metadata.TokenTTL), and it never leaves the
// host: the workers never hold it.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// errNoCredential is a job's failure when the instance gives it no
// credential: its workers' calls would all be refused.
var errNoCredential = errors.New("the job's workers have no credential: this instance issues none for Dataflow jobs, " +
	"and every call of its APIs needs one")

// jobCredential is the access token of a job's service account, minted
// when first needed and again at half its life.
type jobCredential struct {
	account string
	mint    func(account string) (string, error)
	now     func() time.Time
	refresh time.Duration

	mu  sync.Mutex
	tok string
	at  time.Time
}

// credential is the job's credential: the token of account (the project's
// Compute Engine default service account when ""), as a Dataflow worker's
// metadata server gives it. It fails when the instance mints none.
func (d *Docker) credential(project, account string) (*jobCredential, error) {
	if account == "" {
		account = metadata.DefaultComputeAccount(project)
	}
	if d.Token == nil {
		return nil, errNoCredential
	}
	c := &jobCredential{account: account, mint: d.Token, now: time.Now, refresh: metadata.TokenTTL / 2}
	if _, err := c.token(); err != nil {
		return nil, err
	}
	return c, nil
}

// token is the job's current token.
func (c *jobCredential) token() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.tok != "" && now.Sub(c.at) < c.refresh {
		return c.tok, nil
	}
	tok, err := c.mint(c.account)
	if err != nil {
		return "", fmt.Errorf("mint the job's service account %s's token: %w", c.account, err)
	}
	if tok = strings.TrimSpace(tok); tok == "" {
		return "", errNoCredential
	}
	c.tok, c.at = tok, now
	return tok, nil
}

// needsCredential reports whether r presents no credential of its own,
// or only the emulator clients' "owner", which the instance refuses.
func needsCredential(r *http.Request) bool {
	vals := apiauth.Authorization(r)
	if len(vals) == 0 {
		return true
	}
	tok, _ := apiauth.BearerOf(vals)
	return tok == "owner" && len(r.Header.Values("Authorization")) > 0
}

// authFront is one instance address's front for a job.
type authFront struct {
	ln  net.Listener
	srv *http.Server
}

// Addr is the front's address on the host.
func (f *authFront) Addr() string { return f.ln.Addr().String() }

// Close stops the front and its connections.
func (f *authFront) Close() error { return f.srv.Close() }

// instanceAddr reports whether target is one of the instance's own
// addresses (live's).
func instanceAddr(live map[string]string, target string) bool {
	if target == "" {
		return false
	}
	for _, a := range live {
		if a == target {
			return true
		}
	}
	return false
}

// startAuthFront starts the job's front of target, which must be one of
// the instance's own addresses (live): it listens on the host's loopback,
// which the relay reaches (host.docker.internal on Docker Desktop, the
// bridge's host relay on Docker Engine, hostTargets), and dials target
// and nothing else, whatever a request names.
func startAuthFront(live map[string]string, target string, cred *jobCredential, logf func(string, ...any)) (*authFront, error) {
	if !instanceAddr(live, target) {
		return nil, fmt.Errorf("the job's front would reach %q, which is not one of the instance's addresses", target)
	}
	if cred == nil {
		return nil, errNoCredential
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	ln, err := portrange.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start the job's front of %s: %w", target, err)
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: authHandler(target, cred, logf), Protocols: &protocols,
		ReadHeaderTimeout: time.Minute, IdleTimeout: 5 * time.Minute,
		ErrorLog: log.New(logfWriter(logf), "", 0)}
	go func() { _ = srv.Serve(ln) }()
	return &authFront{ln: ln, srv: srv}, nil
}

// authHandler proxies each request to target in the protocol it arrived
// in, HTTP/1.1 or h2c, gRPC streams and trailers included, with its Host
// and forwarding headers as the relay sent them, and the job's token
// where it presents no credential (needsCredential).
func authHandler(target string, cred *jobCredential, logf func(string, ...any)) http.Handler {
	dial := (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	// Every dial is of target, whatever address a request names.
	dialTarget := func(ctx context.Context, network, _ string) (net.Conn, error) { return dial(ctx, network, target) }
	var h1, h2c http.Protocols
	h1.SetHTTP1(true)
	h2c.SetUnencryptedHTTP2(true)
	transport := frontTransport{
		http1: &http.Transport{Protocols: &h1, DialContext: dialTarget, DisableCompression: true, Proxy: nil,
			MaxIdleConnsPerHost: 32, IdleConnTimeout: 90 * time.Second},
		grpc: &http.Transport{Protocols: &h2c, DialContext: dialTarget, DisableCompression: true, Proxy: nil,
			IdleConnTimeout: 90 * time.Second},
		h2c: &http.Transport{Protocols: &h2c, DialContext: dialTarget, DisableCompression: true, Proxy: nil,
			IdleConnTimeout: 90 * time.Second},
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = target
			pr.Out.Host = pr.In.Host
			// Rewrite drops the forwarding headers; the relay's are the
			// client's (relay.py: the Google host it dialed, #2256 and
			// #2362), so they go on as they came.
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v := pr.In.Header.Values(h); len(v) > 0 {
					pr.Out.Header[h] = append([]string(nil), v...)
				}
			}
			// ReverseProxy passes Upgrade on, but not HTTP2-Settings,
			// which the Connection header names (internal/netfwd, #964).
			if settings, ok := h2cSettings(pr.In); ok {
				pr.Out.Header.Set("Connection", "Upgrade, HTTP2-Settings")
				pr.Out.Header["Http2-Settings"] = []string{settings}
			}
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			// The error's URL may carry an access_token parameter: only
			// its cause is logged.
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			logf("dataflow: the job's front of %s: %s %s: %v", target, r.Method, r.URL.Path, err)
			if isGRPCRequest(r) {
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Grpc-Status", "14")
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Error(w, "cloudburrow: the instance's port did not answer", http.StatusBadGateway)
		},
		ErrorLog: log.New(logfWriter(logf), "", 0),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			// No tunnels: the front reaches its one port, as HTTP.
			http.Error(w, "CONNECT is not served here", http.StatusMethodNotAllowed)
			return
		}
		if needsCredential(r) {
			// The job's token is lent to the job's own clients, never to
			// a page in a browser on the host that found the port.
			if !hostguard.CrossSiteAllowed(r) {
				hostguard.RefuseOrigin(w, r)
				return
			}
			tok, err := cred.token()
			if err != nil {
				logf("dataflow: the job's front of %s: %v", target, err)
				if isGRPCRequest(r) {
					w.Header().Set("Content-Type", "application/grpc")
					w.Header().Set("Grpc-Status", "16")
					w.Header().Set("Grpc-Message", "cloudburrow:%20the%20job%20has%20no%20credential")
					w.WriteHeader(http.StatusOK)
					return
				}
				http.Error(w, "cloudburrow: the job has no credential", http.StatusUnauthorized)
				return
			}
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		proxy.ServeHTTP(w, r)
	})
}

// h2cSettings reports whether r is an HTTP/1.1 request asking to switch
// to h2c, and returns its HTTP2-Settings value.
func h2cSettings(r *http.Request) (string, bool) {
	if r.ProtoMajor != 1 ||
		!httpguts.HeaderValuesContainsToken(r.Header["Upgrade"], "h2c") ||
		!httpguts.HeaderValuesContainsToken(r.Header["Connection"], "Upgrade") ||
		!httpguts.HeaderValuesContainsToken(r.Header["Connection"], "HTTP2-Settings") {
		return "", false
	}
	v := r.Header["Http2-Settings"]
	if len(v) != 1 {
		return "", false
	}
	return v[0], true
}

func isGRPCRequest(r *http.Request) bool {
	return r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// frontTransport sends a request on in the protocol it arrived in, gRPC
// and other h2c requests on connections of their own (internal/netfwd's
// protocolTransport: the Pub/Sub front gives a connection whose first
// request is gRPC to grpc-go's transport, #950).
type frontTransport struct {
	http1, grpc, h2c http.RoundTripper
}

func (t frontTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case isGRPCRequest(r):
		return t.grpc.RoundTrip(r)
	case r.ProtoMajor == 2:
		return t.h2c.RoundTrip(r)
	}
	return t.http1.RoundTrip(r)
}

// logfWriter is logf as an io.Writer, for a server's error log.
type logfWriter func(string, ...any)

func (l logfWriter) Write(p []byte) (int, error) {
	l("dataflow: %s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// authFronts starts the job's front of each of targets marked in front,
// and answers targets with those addresses in their place.
func authFronts(live map[string]string, targets []string, front map[int]bool, cred *jobCredential, logf func(string, ...any)) ([]string, func(), error) {
	out := append([]string(nil), targets...)
	var fronts []*authFront
	stop := func() {
		for _, f := range fronts {
			_ = f.Close()
		}
	}
	for i, t := range targets {
		if !front[i] {
			continue
		}
		f, err := startAuthFront(live, t, cred, logf)
		if err != nil {
			stop()
			return nil, func() {}, err
		}
		fronts = append(fronts, f)
		out[i] = f.Addr()
	}
	return out, stop, nil
}
