package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/trace"
)

// Cloud Run's automatic request traces (#2118): "Incoming requests to Cloud
// Run services automatically generate traces", and "The standard W3C trace
// context propagation header traceparent is automatically populated for
// Cloud Run requests" (docs.cloud.google.com/run/docs/trace, read
// 2026-11-21). Locally a request reaches a revision through Knative's
// queue-proxy, which makes a span of each request and propagates W3C
// trace context to the container when Knative's tracing is on. runTracing
// turns it on, exporting over OTLP/HTTP to this instance's Cloud Trace, so
// each request is a span in Cloud Trace and the container is handed a
// traceparent naming it.
//
// Who writes the spans (#3413). Cloud Trace's port wants a credential, and
// Knative's exporter can be given none: config-observability has an
// endpoint and nothing else, and a token in it would be in every pod's
// specification. On Google, Cloud Run itself writes these spans, not the
// service's account, and no role is asked of it. Here the exporter sends
// them to the metadata server's address, which every pod reaches through
// its node's relay, and the relay says which pod is asking (#3388), as it
// does when the pod asks for its account's token: a revision's pod may
// write only its own service's request spans, Knative's activator any
// service's, and anyone else is answered 404 (serveSpans).
//
// Choices Google does not document, or documents otherwise (UNVERIFIED
// (docs re-read 2026-11-21: https://docs.cloud.google.com/run/docs/trace)):
// Google samples "at a maximum rate of 0.1 requests per second for each
// instance"; Knative samples by ratio, so every request is sampled here.
// The spans are queue-proxy's, named and attributed as Knative names them,
// The spans of a Cloud Run service's requests go to the service's project
// (spanRouter); Knative's own spans (its webhooks, the activator's
// internals) are not a Cloud Run service's and are dropped, as Cloud Run
// shows none of its infrastructure's.
type runTracing struct {
	cfg   config.Config
	out   io.Writer
	trace *traceService
	// pods lists the pods at an address of the instance's cluster
	// (cluster.PodsWithIP); a field for tests.
	pods func(ctx context.Context, ip string) (string, error)

	mu sync.Mutex
	// byIP are the pod lists read of late, by address.
	byIP map[string]exporterEntry
	// services maps a Knative Service name to its Cloud Run project.
	services map[string]string
	listed   time.Time
}

// newRunTracing makes the traces of Cloud Run's requests, their spans
// taken by the metadata server from the pods that export them.
func newRunTracing(cfg config.Config, out io.Writer, tr *traceService) *runTracing {
	return &runTracing{cfg: cfg, out: out, trace: tr, pods: func(ctx context.Context, ip string) (string, error) {
		return cluster.PodsWithIP(ctx, images.ExecRunner{}, cfg.KubeconfigPath(), ip)
	}}
}

func (r *runTracing) Name() string { return "run-tracing" }

// runTracingEndpoint is where Knative exports the spans: the metadata
// server's address, which its node's relay answers for every pod.
const runTracingEndpoint = "169.254.169.254"

// spanExporter is what a pod may write spans of: service's (a Knative
// Service), or every service's.
type spanExporter struct {
	service string
	every   bool
}

// spanExporterOf is what the one live pod in a pod list may export: a
// revision's pod its own service's spans, a pod of Knative Serving's own
// every service's. Any other pod, or two at one address, exports nothing.
func spanExporterOf(list string) (spanExporter, bool) {
	var pl podList
	if json.Unmarshal([]byte(list), &pl) != nil {
		return spanExporter{}, false
	}
	var out spanExporter
	found := 0
	for _, it := range pl.Items {
		if it.Spec.HostNetwork || (it.Status.Phase != "Running" && it.Status.Phase != "Pending") {
			continue
		}
		found++
		m := it.Metadata
		if len(m.OwnerReferences) != 1 || m.OwnerReferences[0].Kind != "ReplicaSet" {
			continue
		}
		switch m.Namespace {
		case runadapter.WorkloadNamespace:
			out.service = m.Labels["serving.knative.dev/service"]
		case knativeServingNamespace:
			out.every = true
		}
	}
	return out, found == 1 && (out.every || out.service != "")
}

// knativeServingNamespace is where Knative Serving's own pods run.
const knativeServingNamespace = "knative-serving"

// takeSpans has the metadata server take the spans, when Cloud Trace is
// served. It is called before the server starts.
func (r *runTracing) takeSpans(m *metadata.Server) {
	if r.trace != nil {
		m.WithPodPath(trace.OTLPPath, r.serveSpans)
	}
}

// serveSpans is POST /v1/traces of the metadata server, for the pods
// Knative exports from (metadata.Server.WithPodPath).
func (r *runTracing) serveSpans(w http.ResponseWriter, req *http.Request, clusterName string, ip netip.Addr) {
	if r.trace.API() == nil {
		// Cloud Trace is still starting: the exporter sends the batch again.
		http.Error(w, "Cloud Trace is starting", http.StatusServiceUnavailable)
		return
	}
	if clusterName != r.cfg.ClusterName() || !ip.IsValid() {
		http.NotFound(w, req)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	list, err := r.exporterPods(ctx, ip.String())
	if err != nil {
		// Not a refusal: the exporter sends the batch again.
		http.Error(w, "the exporting pod could not be read", http.StatusServiceUnavailable)
		return
	}
	who, ok := spanExporterOf(list)
	if !ok {
		http.NotFound(w, req)
		return
	}
	r.trace.API().RoutedOTLP(w, req, func(attrs map[string]string) (string, bool) { return r.spanRouter(who, attrs) })
}

// exporterPods is pods(ip), remembered briefly: a pod exports a batch
// every few seconds.
func (r *runTracing) exporterPods(ctx context.Context, ip string) (string, error) {
	r.mu.Lock()
	e, ok := r.byIP[ip]
	r.mu.Unlock()
	if ok && time.Since(e.at) < exporterCacheTTL {
		return e.list, nil
	}
	list, err := r.pods(ctx, ip)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byIP == nil {
		r.byIP = map[string]exporterEntry{}
	}
	for k, old := range r.byIP {
		if time.Since(old.at) > exporterCacheTTL {
			delete(r.byIP, k)
		}
	}
	r.byIP[ip] = exporterEntry{list: list, at: time.Now()}
	return list, nil
}

// exporterCacheTTL is short, as the metadata server's own pod cache: an
// address is reused once its pod is gone.
const exporterCacheTTL = 10 * time.Second

type exporterEntry struct {
	list string
	at   time.Time
}

// runTracingPatch is the config-observability patch exporting to endpoint;
// "" turns tracing off.
func runTracingPatch(endpoint string) (string, error) {
	data := map[string]string{"tracing-protocol": "none", "tracing-endpoint": "", "tracing-sampling-rate": "0"}
	if endpoint != "" {
		data = map[string]string{"tracing-protocol": "http/protobuf", "tracing-endpoint": "http://" + endpoint + "/v1/traces", "tracing-sampling-rate": "1"}
	}
	b, err := json.Marshal(map[string]any{"data": data})
	return string(b), err
}

func (r *runTracing) Start(ctx context.Context) error {
	// Without Cloud Trace, or a metadata server to take the spans, tracing
	// is turned off, so a cluster that had it does not keep exporting to
	// an address nobody answers.
	endpoint := ""
	if r.trace.API() != nil && r.cfg.Endpoints.Metadata > 0 {
		endpoint = runTracingEndpoint
	}
	patch, err := runTracingPatch(endpoint)
	if err != nil {
		return err
	}
	k := kubeRunner(r.cfg.KubeconfigPath(), knativeServingNamespace)
	if err := k.Patch(ctx, "configmap", "config-observability", patch); err != nil {
		// A cluster whose Knative refuses the patch still serves; its
		// requests are not traced.
		fmt.Fprintf(r.out, "  Cloud Run request traces: %v\n", strings.TrimSpace(err.Error()))
		return nil
	}
	return nil
}

func (r *runTracing) Stop(context.Context) error { return nil }

// spanRouter places a span who exported: one naming a Cloud Run service,
// in its kn.service.name attribute or as the service.name of a workload
// pod, goes to that service's project; another span is dropped, and so is
// one of a service that is not the exporting revision's.
func (r *runTracing) spanRouter(who spanExporter, attrs map[string]string) (string, bool) {
	svc := attrs["kn.service.name"]
	if svc == "" && attrs["k8s.namespace.name"] == runadapter.WorkloadNamespace {
		svc = attrs["service.name"]
	}
	if svc == "" || (!who.every && svc != who.service) {
		return "", false
	}
	if p := r.serviceProject(svc); p != "" {
		return p, true
	}
	return "", false
}

// serviceProject is a Knative Service's Cloud Run project, listing the
// workload namespace's Services again on a miss, at most every 2 seconds.
func (r *runTracing) serviceProject(ksvc string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.services[ksvc]; ok {
		return p
	}
	if time.Since(r.listed) < 2*time.Second {
		return ""
	}
	r.listed = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := kubeRunner(r.cfg.KubeconfigPath(), "").Do(ctx, "", "-n", runadapter.WorkloadNamespace, "get", "services.serving.knative.dev", "-o", "json")
	if err != nil {
		return ""
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(raw), &list) != nil {
		return ""
	}
	services := map[string]string{}
	for _, it := range list.Items {
		name := it.Metadata.Annotations["cloudburrow.dev/cloud-run-name"]
		if name == "" || it.Metadata.Labels[k8s.OwnedLabel] != "true" {
			continue
		}
		if n, err := resource.Parse(name); err == nil {
			services[it.Metadata.Name] = n.Project
		}
	}
	r.services = services
	return services[ksvc]
}
