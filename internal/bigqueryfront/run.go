package bigqueryfront

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"syscall"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/frontready"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/onnxrunner"
	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
	"github.com/cloudburrow/cloudburrow/internal/tfconvert"
)

// ServiceName is the cluster Service the front serves: pods dial it as
// bigquery.<namespace>.svc.cluster.local (components.bigQueryBackend).
const ServiceName = "bigquery"

// ErrUsage means the arguments were refused; the reason has been written.
var ErrUsage = errors.New("usage")

// Run serves the front with the flags of `cloudburrow-storage
// bigquery-front` until ctx ends (#902). It runs in the BigQuery pod beside
// the emulator: it serves the Service's REST port and forwards what it
// passes to the emulator's, on the pod's loopback, so every client of the
// Service goes through it, the host's tunnel and any pod alike.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bigquery-front", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "0.0.0.0:9050", "address the front serves BigQuery's REST API on")
	upstream := fs.String("upstream", "127.0.0.1:9051", "the BigQuery emulator's REST address")
	readListen := fs.String("storage-read-listen", "", "address the front serves the Storage Read and Write APIs (gRPC) on, such as 0.0.0.0:9060; empty: not served (#1032, #1102)")
	readUpstream := fs.String("storage-read-upstream", "127.0.0.1:9061", "the BigQuery emulator's Storage Read API (gRPC) address")
	stateDir := fs.String("state-dir", "", "directory the front keeps what it must not lose to a restart of its own in, restored "+
		"when it starts: the Storage Write API's streams and the rows they hold (#1115), and the functions it knows of; "+
		"empty: kept in memory only")
	storageProxy := fs.String("storage-proxy-listen", "", "loopback address the front proxies --storage on for the emulator's own gs:// reads, adding the pod's credential (#3413); empty: not served")
	storage := fs.String("storage", "", "the instance's Cloud Storage (http://host:port), which a load's gs:// URIs are read from and an extract job's bucket is looked up in")
	storagePublic := fs.String("storage-public", "", "the address clients reach that Cloud Storage at (http://host:port), which "+
		"EXTERNAL_OBJECT_TRANSFORM's signed URLs name (#1786); empty: SIGNED_URL is 501")
	resourceManager := fs.String("resourcemanager", "", "the instance's Resource Manager (http://host:port), which INFORMATION_SCHEMA.JOBS_BY_FOLDER "+
		"and JOBS_BY_ORGANIZATION read a project's ancestry from (#1392); empty: those views are 501")
	onnx := fs.String("onnx", "", "the ONNX runner of the onnx build's CLI (http://host:port), which runs BigQuery ML's imported "+
		"ONNX models (#1711); empty: CREATE MODEL of model_type ONNX is 501")
	tfconvertAddr := fs.String("tfconvert", "", "the TensorFlow SavedModel converter of the CLI (http://host:port), which converts BigQuery ML's imported "+
		"TENSORFLOW models to TensorFlow Lite (#1775); empty: CREATE MODEL of model_type TENSORFLOW is 501")
	sparkAddr := fs.String("spark", "", "the Spark procedure runner of the CLI (http://host:port), which runs BigQuery's stored procedures for "+
		"Apache Spark in a local Spark container (#2104); empty: CREATE PROCEDURE … WITH CONNECTION … LANGUAGE is 501")
	vertexai := fs.String("vertexai", "", "the instance's local Vertex AI endpoint (http://host:port), which BigQuery ML's remote models "+
		"run on (#1760); empty: CREATE MODEL … REMOTE WITH CONNECTION is 501. Never Google's")
	timesfm := fs.String("timesfm", "", "the instance's TimesFM broker (http://host:port), which AI.FORECAST, AI.DETECT_ANOMALIES and "+
		"AI.EVALUATE run on (#2293); empty: they are 501. Never Google's")
	pubsubAddr := fs.String("pubsub", "", "the instance's Pub/Sub (host:port, gRPC), which continuous queries' EXPORT DATA "+
		"format CLOUD_PUBSUB publishes to (#2193); empty: that export is 501. Never Google's")
	bigtableAddr := fs.String("bigtable", "", "the instance's Bigtable (host:port, gRPC), which continuous queries' EXPORT DATA "+
		"format CLOUD_BIGTABLE writes to (#2193); empty: that export is 501. Never Google's")
	spannerAddr := fs.String("spanner", "", "the instance's Spanner (host:port, gRPC), which continuous queries' EXPORT DATA "+
		"format CLOUD_SPANNER writes to (#2193); empty: that export is 501. Never Google's")
	if err := fs.Parse(args); err != nil {
		return ErrUsage
	}
	if fs.NArg() > 0 || *upstream == "" {
		fmt.Fprintln(stderr, "bigquery-front: unexpected arguments, or no --upstream")
		return ErrUsage
	}
	logger := log.New(stdout, "", log.LstdFlags|log.LUTC)
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *listen, err)
	}
	// Between the front and the emulator: query results written to one
	// dataset (results.go, #1017), then the guard against the engine's
	// failure (engine.go, #989). The watch drops what the front keeps
	// when the emulator restarts (restart.go, #1016).
	watch := newEmulatorWatch(*upstream, logger.Printf)
	results := Results(Guard(TimeZoneHeader(JobIDPrefix(Proxy(*upstream, logger.Printf))), watch, logger.Printf)) // #1456, timezone.go; #1555, internaljobs.go
	watch.onRestart(results.reset)
	// The table IDs the REST front keeps (tableids.go, #1063), and its job
	// records, which leave the Storage Read front's queries out of
	// jobs.list (storagerows.go, #1095).
	ids, records, policies, hubs := &tableIDs{}, &jobRecords{}, &rowPolicies{}, &hubLinks{}
	cdcs := &cdcStreams{} // tables receiving change data capture, #2003
	go watch.run(ctx)
	go results.expire(ctx) // #1059
	var readL net.Listener
	if *readListen != "" {
		if readL, err = net.Listen("tcp", *readListen); err != nil {
			_ = l.Close()
			return fmt.Errorf("listen on %s: %w", *readListen, err)
		}
	}
	// Organization policies (#1890) are asked of the host's Resource
	// Manager, whatever --iam-enforcement.
	if *resourceManager != "" {
		orgpolicy.Use(orgpolicy.Remote{Base: *resourceManager})
		defer orgpolicy.Use(nil)
		// Disabled APIs (#1914) are the host's too.
		apienable.Use(&apienable.Remote{Base: *resourceManager})
		defer apienable.Use(nil)
		// Whether a credential is the instance's (#3413) is the host's
		// to say; without a Resource Manager every call is refused.
		apiauth.Use(apiauth.Remote(*resourceManager))
		defer apiauth.Use(nil)
	}
	// The front's calls of the instance's other services present the
	// pod's credential (#3413), as BigQuery's service agent's on Google.
	defer useInstanceHosts(*storage, *storagePublic, *resourceManager, *vertexai, *timesfm, *onnx, *tfconvertAddr, *sparkAddr)()
	handler := Wrap(results, WithStorage(*storage), WithStoragePublic(*storagePublic), func(o *options) {
		o.restarts, o.ids, o.records, o.stateDir, o.logf = watch, ids, records, *stateDir, logger.Printf
		o.policies, o.hubs, o.resourceManager = policies, hubs, *resourceManager
		o.cdcStreams = cdcs // storagewritecdc.go, #2003
		o.vertexai = *vertexai
		o.timesfm = *timesfm                                                                           // aiforecast.go, #2293
		o.sinks = continuousSinks{pubsub: *pubsubAddr, bigtable: *bigtableAddr, spanner: *spannerAddr} // #2193
		if *onnx != "" {
			o.onnx = onnxrunner.NewClient(*onnx, nil)
		}
		if *tfconvertAddr != "" {
			o.tfconvert = tfconvert.NewClient(*tfconvertAddr, nil)
		}
		if *sparkAddr != "" {
			o.spark = sparkproc.NewClient(*sparkAddr, nil)
		}
		o.streamTimes = true // streamingbuffer.go, #1370
	})
	// The emulator listens on the pod's loopback alone (#1114), so its
	// container's readiness is asked of the front.
	ready := []string{*upstream}
	if *readListen != "" {
		ready = append(ready, *readUpstream)
	}
	// Behind the Host and Origin checks (#1587): the host's tunnel checks
	// them too, but a pod, or a page that reached the Service some other
	// way, comes here directly. Pods name the Service (ServiceName), and
	// a kubelet probe the pod's address, which the Host check passes.
	srv := &http.Server{
		// Every call needs a credential the instance issued (#3413).
		Handler: hostguard.WrapService(frontready.Wrap(apiauth.Wrap(apienable.Gate(nil, "bigquery.googleapis.com", SystemParams(handler)),
			apiauth.Options{Service: "bigquery.googleapis.com", Envelope: apiauth.V1Envelope, Open: engineLiveness}), ready...), ServiceName),
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          log.New(stderr, "bigquery-front: ", log.LstdFlags|log.LUTC),
	}
	logger.Printf("bigquery front: serving %s for the emulator at %s", l.Addr(), *upstream)
	done := make(chan error, 3)
	go func() { done <- srv.Serve(l) }()
	if *storageProxy != "" && *storage != "" {
		stop, err := serveStorageProxy(*storageProxy, *storage, logger.Printf)
		if err != nil {
			return err
		}
		defer stop()
	}
	readCtx, stopRead := context.WithCancel(ctx)
	defer stopRead()
	if readL != nil {
		logger.Printf("bigquery front: serving the Storage Read API on %s for the emulator's at %s", readL.Addr(), *readUpstream)
		go func() {
			// The Write API writes through handler (#1102).
			err := serveStorageRead(readCtx, readL, *readUpstream, results, records, handler,
				&writeOptions{stateDir: writeStateDir(*stateDir), logf: logger.Printf, policies: policies, hubs: hubs, cdcStreams: cdcs})
			if err == nil && readCtx.Err() == nil {
				err = errors.New("the Storage Read API front stopped")
			}
			if readCtx.Err() == nil {
				done <- err
			}
		}()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		return nil
	}
}

// engineLiveness reports the backend container's liveness probe
// (EngineLivenessPath), which carries no credential.
func engineLiveness(r *http.Request) bool { return r.URL.Path == EngineLivenessPath }

// useInstanceHosts makes the front's HTTP calls of the instance's
// endpoints (URLs or host:port) present the pod's credential (#3413), and
// no other host's.
// It returns what puts the transports back, for Run to call when it
// returns.
func useInstanceHosts(hosts ...string) (restore func()) {
	prevService, prevDefault := serviceClient.Transport, http.DefaultTransport
	serviceClient.Transport = apiauth.PodTransport(serviceTransport, hosts...)
	http.DefaultTransport = apiauth.PodTransport(prevDefault, hosts...)
	return func() { serviceClient.Transport, http.DefaultTransport = prevService, prevDefault }
}

// Proxy is the path from the front to the emulator at upstream: a reverse
// proxy that keeps the client's Host, as the emulator saw it before the
// front stood in its pod, and answers 502 when the emulator does not, or
// 503 with Retry-After when its port refuses connections: it is
// restarting (engine.go, #1091).
func Proxy(upstream string, logf func(string, ...any)) http.Handler {
	return proxyThrough(upstream, logf, engineTransport(idleConnTimeout, nil))
}

// proxyThrough is Proxy through transport (tests).
func proxyThrough(upstream string, logf func(string, ...any), transport http.RoundTripper) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = upstream
			pr.Out.Host = pr.In.Host
		},
		// Idle connections close before the engine closes them (#1626).
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			logf("bigquery front: %s %s: %v", r.Method, r.URL.Path, err)
			if errors.Is(err, syscall.ECONNREFUSED) {
				writeUnavailable(w, engineRestarting)
				return
			}
			writeError(w, http.StatusBadGateway, "backendError", "cloudburrow: the BigQuery emulator did not answer: "+err.Error())
		},
	}
}
