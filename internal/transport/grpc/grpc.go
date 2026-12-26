// Package grpc implements the gRPC server, interceptors and service
// registration for the APIs CloudBurrow serves itself.
//
// Protobuf service names are globally unique, so all gRPC surfaces share one
// port and dispatch is unambiguous by construction (ADR-0002, carried forward
// by ADR-0005).
package grpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/grpchttp"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

// MaxMessageBytes bounds a single message. Unbounded messages let one client
// exhaust the process's memory.
const MaxMessageBytes = 32 << 20 // 32 MiB

// Server hosts CloudBurrow's gRPC surfaces.
type Server struct {
	addr string

	mu      sync.Mutex
	observe Observer
	// interpose runs inside the observer and outside the handler: fault
	// injection, whose code the observer then records.
	interpose []grpc.UnaryServerInterceptor
	// streamInterpose is interpose for streaming calls.
	streamInterpose []grpc.StreamServerInterceptor
	// http, when set, serves a JSON API on the same port: a request that is
	// HTTP/2 with an application/grpc content type goes to gRPC, and
	// everything else here.
	http    http.Handler
	httpSrv *http.Server
	// options are extra server options, such as tracing's stats handler.
	options []grpc.ServerOption
	// gate and gateService refuse calls to the API in a project where it
	// is disabled (#1914, internal/apienable): the gRPC calls innermost,
	// as IAM enforcement's, and the JSON requests before their routing.
	gate        apienable.Decider
	gateService string
	// authService names the API in a refusal's ErrorInfo; openJSON and
	// openMethod are the requests Google serves without a credential
	// (#3413). Every other call needs one (internal/apiauth).
	authService string
	openJSON    func(*http.Request) bool
	// jsonNames name a JSON request's API and method in a refusal
	// (NameJSON).
	jsonNames  []func(*http.Request) (service, method string)
	openMethod func(fullMethod string) bool
	srv        *grpc.Server
	ln         net.Listener
	// held is a listener already bound to addr (UseListener), which Start
	// serves instead of binding addr again.
	held net.Listener
	// wrap, when set, makes the listener Start serves of the bound one.
	wrap func(net.Listener) net.Listener
	done chan struct{}
}

// New returns a server bound to addr when started.
func New(addr string) *Server { return &Server{addr: addr} }

func (s *Server) Name() string { return "grpc" }

// UseListener makes Start serve ln, already bound to the server's address,
// rather than bind that address itself: the caller that chose the port
// holds it from then on, so nothing else can take it in between.
func (s *Server) UseListener(ln net.Listener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = ln
}

// WrapListener has Start serve what wrap makes of its bound listener: a
// port that takes TLS beside plain HTTP (#3435). It must be called before
// Start.
func (s *Server) WrapListener(wrap func(net.Listener) net.Listener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wrap = wrap
}

// Register exposes the underlying server so services can register themselves.
//
// It must be called before Start: gRPC does not permit registration on a
// serving server, and allowing it would silently drop the service.
func (s *Server) Register(fn func(*grpc.Server)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return errors.New("cannot register a service after the server has started")
	}
	if s.srv == nil {
		// The observer runs outermost, so the code it reports is the one the
		// caller receives — after errorInterceptor has turned an internal error
		// into a Google-style status — not the handler's raw error.
		unary := []grpc.UnaryServerInterceptor{}
		var stream []grpc.StreamServerInterceptor
		if s.observe != nil {
			unary = append(unary, UnaryObserver(s.observe))
			stream = append(stream, StreamObserver(s.observe))
		}
		// Every call needs a credential the instance issued (#3413),
		// before anything else looks at it; the observer records the
		// refusal.
		// A refusal names the method's own API (apiauth.ServiceOf), as a
		// port serves several, unless Authenticate named one.
		unary = append(unary, apiauth.UnaryInterceptor(s.authService, s.openMethod))
		stream = append(stream, apiauth.StreamInterceptor(s.authService, s.openMethod))
		unary = append(unary, s.interpose...)
		stream = append(stream, s.streamInterpose...)
		if s.gate != nil {
			unary = append(unary, apienable.UnaryInterceptor(s.gate, s.gateService))
			stream = append(stream, apienable.StreamInterceptor(s.gate, s.gateService))
		}
		unary = append(unary, errorInterceptor)
		// grpchttp: Stop waits for every call's handler goroutine, where
		// a call's trace span ends (#1804), on either transport.
		s.srv = grpchttp.NewServer(append([]grpc.ServerOption{
			grpc.MaxRecvMsgSize(MaxMessageBytes),
			grpc.MaxSendMsgSize(MaxMessageBytes),
			grpc.ChainUnaryInterceptor(unary...),
			grpc.ChainStreamInterceptor(stream...),
		}, s.options...)...)
		// Reflection lets grpcurl and the SDKs introspect the surface, which
		// makes "what does this actually implement?" answerable.
		reflection.Register(s.srv)
	}
	fn(s.srv)
	return nil
}

// errorInterceptor converts internal errors to gRPC statuses.
//
// Without it an unmapped error reaches the client as Unknown, which tells the
// caller nothing about whether to retry.
// Observe sets a function told about every completed call. It must be set
// before Register, because the interceptors are fixed when the server is
// built.
func (s *Server) Observe(o Observer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observe = o
}

// Interpose adds an interceptor between the observer and the handler. It
// must be called before Register, for the same reason as Observe.
func (s *Server) Interpose(i grpc.UnaryServerInterceptor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interpose = append(s.interpose, i)
}

// InterposeStream adds a streaming interceptor where Interpose adds a
// unary one. It must be called before Register.
func (s *Server) InterposeStream(i grpc.StreamServerInterceptor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streamInterpose = append(s.streamInterpose, i)
}

// Gate refuses calls to service (its googleapis.com name) in a project
// where d says it is disabled (#1914), gRPC and JSON both. A nil d gates
// nothing. Like Observe it must be called before Register.
func (s *Server) Gate(d apienable.Decider, service string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate, s.gateService = d, service
}

// Authenticate names the API a refusal's ErrorInfo names, and the JSON
// requests and gRPC methods Google serves without a credential; every
// other call needs one the instance issued (#3413). Like Observe it must
// be called before Register. Without it every call needs a credential.
// NameJSON adds fn to what names a refused JSON request's API and method
// in its ErrorInfo, as Google's names them; the first that names one wins.
// Set it before Serve.
func (s *Server) NameJSON(fn func(*http.Request) (service, method string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jsonNames = append(s.jsonNames, fn)
}

func (s *Server) Authenticate(service string, openJSON func(*http.Request) bool, openMethod func(fullMethod string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authService, s.openJSON, s.openMethod = service, openJSON, openMethod
}

// ServeHTTP adds a JSON API on the gRPC port (#366). It must be called
// before Start.
func (s *Server) ServeHTTP(h http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.http = h
}

// ServerOptions adds options to the server, such as tracing (#313). Like
// Observe it must be called before Register.
func (s *Server) ServerOptions(opts ...grpc.ServerOption) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.options = append(s.options, opts...)
}

func errorInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	resp, err := handler(ctx, req)
	if err == nil {
		return resp, nil
	}
	// Already a status: pass it through untouched.
	if _, ok := status.FromError(err); ok && status.Code(err) != codes.Unknown {
		return nil, err
	}
	e := apierror.From(err)
	return nil, status.Error(e.Code, e.Message)
}

// Addr returns the resolved listen address, or "" before Start.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Start binds the listener and serves. It does not block.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.srv == nil {
		// Nothing registered: a server with no services would accept
		// connections and answer every call Unimplemented, which looks like a
		// broken deployment rather than an unconfigured one.
		s.mu.Unlock()
		return errors.New("no services registered")
	}
	srv, jsonAPI, ln := s.srv, s.http, s.held
	authService, openJSON, jsonNames := s.authService, s.openJSON, s.jsonNames
	if authService == "" {
		authService = s.gateService
	}
	s.held = nil
	wrap := s.wrap
	if jsonAPI != nil && s.gate != nil {
		jsonAPI = apienable.Gate(s.gate, s.gateService, jsonAPI)
	}
	s.mu.Unlock()

	if ln == nil {
		var err error
		if ln, err = portrange.ListenContext(ctx, "tcp", s.addr); err != nil {
			return fmt.Errorf("bind gRPC %s: %w", s.addr, err)
		}
	}
	done := make(chan struct{})

	var httpSrv *http.Server
	if jsonAPI != nil {
		both := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
				srv.ServeHTTP(w, r)
				return
			}
			jsonAPI.ServeHTTP(w, r)
		})
		// h2c: prior-knowledge HTTP/2 without TLS, which a gRPC client with
		// insecure credentials speaks.
		// The system parameters (#1954) of a hand-written JSON route; a
		// transcoded one applies them itself, and gRPC passes by.
		// A JSON request needs a credential as a gRPC call does (#3413);
		// gRPC is checked by its interceptors.
		checked := apiauth.Wrap(sysparams.Wrap(both, sysparams.Options{}), apiauth.Options{Service: authService, Open: func(r *http.Request) bool {
			return r.ProtoMajor == 2 && apiauth.IsGRPC(r) || openJSON != nil && openJSON(r)
		}, Name: func(r *http.Request) (string, string) {
			for _, fn := range jsonNames {
				if sv, m := fn(r); m != "" {
					return sv, m
				}
			}
			return "", ""
		}})
		httpSrv = &http.Server{Handler: h2c.NewHandler(hostguard.Wrap(checked), &http2.Server{}), ReadHeaderTimeout: 10 * time.Second}
	}

	s.mu.Lock()
	s.ln, s.done, s.httpSrv = ln, done, httpSrv
	s.mu.Unlock()

	served := ln
	if wrap != nil {
		served = wrap(ln)
	}
	go func() {
		defer close(done)
		if httpSrv != nil {
			_ = httpSrv.Serve(served)
			return
		}
		_ = srv.Serve(served)
	}()
	return nil
}

// Stop gracefully stops the server, falling back to a hard stop at the
// deadline so shutdown stays bounded.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv, done, httpSrv := s.srv, s.done, s.httpSrv
	s.ln = nil
	s.mu.Unlock()

	if srv == nil || done == nil {
		return nil
	}
	if httpSrv != nil {
		// The HTTP server owns the listener; gRPC calls ride on it.
		if err := httpSrv.Shutdown(ctx); err != nil {
			_ = httpSrv.Close()
		}
		// ServeHTTP can return before a call's handler goroutine has
		// ended its span; Stop waits for it, until ctx ends (#1804).
		_ = grpchttp.Stop(ctx, srv)
		<-done
		return nil
	}
	stopped := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
		_ = grpchttp.Stop(ctx, srv)
	}
	<-done
	return nil
}
