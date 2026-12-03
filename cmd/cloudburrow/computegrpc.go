package main

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/grpchttp"
)

// The gRPC surface of the APIs on the Compute Engine port (#2160): Google
// serves Network Security, Network Services, Certificate Manager,
// Identity-Aware Proxy and Serverless VPC Access over gRPC as well as
// JSON, so their Go clients' default (gRPC) transport works here too,
// over HTTP/2 without TLS (h2c) or over this port's TLS. Each API keeps a
// gRPC server of its own, since each registers google.longrunning.Operations
// and google.cloud.location.Locations; a call to one of those goes to the
// API whose operation (or location parent) its request names, from the
// x-goog-request-params header Google's clients send with every call.
// Everything else (the xDS API of proxyless gRPC) goes to next.
//
// A Locations call names only a project, and the APIs' clients send the
// same method, routing header and x-goog-api-client for it (#2357,
// checked 2026-12-02 in cloud.google.com/go/servicedirectory 1.19.1 and
// networksecurity 0.21.1): Google tells them apart by the host each is
// served on (servicedirectory.googleapis.com, networksecurity.googleapis.com),
// so here too the call's :authority picks the API whose host it names
// (its first label: servicedirectory.googleapis.com:443,
// servicedirectory.mtls.googleapis.com), and any other authority (the
// port's own address) goes to the API marked isLoc, Network Security.

// computeGRPCAPI is one API's gRPC server and the operations it owns.
type computeGRPCAPI struct {
	pkg   string // the proto package, e.g. google.cloud.networksecurity.v1
	g     *grpc.Server
	owns  func(op string) bool
	isLoc bool // answers google.cloud.location.Locations for any host
	// host is the API's service name, the first label of its Google host
	// (servicedirectory for servicedirectory.googleapis.com): a Locations
	// call to that host is this API's when its server registers Locations.
	host string
}

type computeGRPC struct {
	apis []computeGRPCAPI
	next http.Handler
}

// newComputeGRPC routes the APIs' calls, and the rest to next; the last
// API with owns takes the operations no other owns.
func newComputeGRPC(next http.Handler, apis ...computeGRPCAPI) *computeGRPC {
	return &computeGRPC{apis: apis, next: next}
}

// computeGRPCServer is an API's server with its services registered.
func computeGRPCServer(register func(grpc.ServiceRegistrar)) *grpc.Server {
	g := grpchttp.NewServer()
	register(g)
	return g
}

// requestName is the name= (or parent=) of a call's routing header.
func requestName(r *http.Request) string {
	for _, v := range r.Header.Values("x-goog-request-params") {
		for _, kv := range strings.Split(v, "&") {
			k, val, ok := strings.Cut(kv, "=")
			if !ok || k != "name" && k != "parent" {
				continue
			}
			if u, err := url.QueryUnescape(val); err == nil {
				return u
			}
			return val
		}
	}
	return ""
}

func (c *computeGRPC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	for _, a := range c.apis {
		if strings.HasPrefix(path, "/"+a.pkg+".") {
			a.g.ServeHTTP(w, r)
			return
		}
	}
	switch {
	case strings.HasPrefix(path, "/google.longrunning.Operations/"):
		name := requestName(r)
		for _, a := range c.apis {
			if a.owns != nil && a.owns(name) {
				a.g.ServeHTTP(w, r)
				return
			}
		}

	case strings.HasPrefix(path, "/google.cloud.location.Locations/"):
		if h := authorityAPI(r.Host); h != "" {
			for _, a := range c.apis {
				if a.host == h && servesLocations(a.g) {
					a.g.ServeHTTP(w, r)
					return
				}
			}
		}
		for _, a := range c.apis {
			if a.isLoc {
				a.g.ServeHTTP(w, r)
				return
			}
		}
	}
	c.next.ServeHTTP(w, r)
}

// authorityAPI is the service name a call's :authority (host[:port])
// gives, the first label of a googleapis.com host ("" for any other, the
// port's own address among them).
func authorityAPI(authority string) string {
	host := authority
	if h, _, err := net.SplitHostPort(authority); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if !strings.HasSuffix(host, ".googleapis.com") {
		return ""
	}
	label, _, _ := strings.Cut(host, ".")
	return label
}

// servesLocations is whether g registers google.cloud.location.Locations.
func servesLocations(g *grpc.Server) bool {
	_, ok := g.GetServiceInfo()["google.cloud.location.Locations"]
	return ok
}

// Stop stops every API's server.
func (c *computeGRPC) Stop() {
	for _, a := range c.apis {
		a.g.Stop()
	}
}
