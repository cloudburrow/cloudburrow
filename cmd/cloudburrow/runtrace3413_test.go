package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	otlptracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/service/trace"
)

func podListJSON(ns, labels, owner string) string {
	return `{"items":[{"metadata":{"namespace":"` + ns + `","labels":{` + labels + `},"ownerReferences":[{"kind":"` + owner + `"}]},` +
		`"spec":{"containers":[{}]},"status":{"phase":"Running"}}]}`
}

// TestSpanExporterOf (#3413): a revision's pod exports its own service's
// spans, Knative Serving's pods any service's, and no other pod any.
func TestSpanExporterOf(t *testing.T) {
	for name, tc := range map[string]struct {
		list string
		want spanExporter
		ok   bool
	}{
		"a revision's pod":        {podListJSON("default", `"serving.knative.dev/service":"api"`, "ReplicaSet"), spanExporter{service: "api"}, true},
		"the activator":           {podListJSON("knative-serving", `"app":"activator"`, "ReplicaSet"), spanExporter{every: true}, true},
		"a job's task":            {podListJSON("default", `"batch.kubernetes.io/job-name":"j"`, "Job"), spanExporter{}, false},
		"a bare pod with a label": {podListJSON("default", `"serving.knative.dev/service":"api"`, "Pod"), spanExporter{}, false},
		"another namespace":       {podListJSON("cloudburrow", `"serving.knative.dev/service":"api"`, "ReplicaSet"), spanExporter{}, false},
		"no pod":                  {`{"items":[]}`, spanExporter{}, false},
		"not a list":              {`nope`, spanExporter{}, false},
	} {
		if got, ok := spanExporterOf(tc.list); ok != tc.ok || ok && got != tc.want {
			t.Errorf("%s = %+v %v; want %+v %v", name, got, ok, tc.want, tc.ok)
		}
	}
}

// TestRequestSpansComeFromTheirRevision (#3413): the spans a revision's
// pod exports are written to its service's project when they are its
// service's, whatever project they name, and dropped when they name
// another service; a pod that runs no revision is answered 404.
func TestRequestSpansComeFromTheirRevision(t *testing.T) {
	api, err := trace.NewServer(filepath.Join(t.TempDir(), "trace.json"))
	if err != nil {
		t.Fatal(err)
	}
	api.SetDefaultProject("demo")
	var written []string
	api.OnWrite(func(spans []*trace.Span) {
		for _, sp := range spans {
			written = append(written, sp.Project)
		}
	})
	revision, other, gone := "10.244.0.7", "10.244.0.8", "10.244.0.9"
	cfg := hostCfg()
	r := &runTracing{cfg: cfg, out: io.Discard, trace: &traceService{cfg: cfg, api: api},
		services: map[string]string{"api": "proj-a", "web": "proj-b"}, listed: time.Now(),
		pods: func(_ context.Context, ip string) (string, error) {
			switch ip {
			case revision:
				return podListJSON("default", `"serving.knative.dev/service":"api"`, "ReplicaSet"), nil
			case other:
				return podListJSON("default", `"app":"x"`, "ReplicaSet"), nil
			}
			return "", errors.New("the API server does not answer")
		}}
	str := func(k, v string) *commonpb.KeyValue {
		return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
	}
	id := func(b byte) []byte { return bytes.Repeat([]byte{b}, 16) }
	span := func(svc string, n byte) *otlptracepb.ResourceSpans {
		return &otlptracepb.ResourceSpans{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{str("service.name", svc), str("k8s.namespace.name", "default"),
				str(trace.ProjectAttribute, "proj-c")}},
			ScopeSpans: []*otlptracepb.ScopeSpans{{Spans: []*otlptracepb.Span{{TraceId: id(n), SpanId: id(n)[:8], Name: "request",
				StartTimeUnixNano: uint64(time.Now().UnixNano()), EndTimeUnixNano: uint64(time.Now().UnixNano())}}}}}
	}
	body, err := proto.Marshal(&coltracepb.ExportTraceServiceRequest{ResourceSpans: []*otlptracepb.ResourceSpans{span("api", 1), span("web", 2)}})
	if err != nil {
		t.Fatal(err)
	}
	post := func(ip, cluster string) int {
		req := httptest.NewRequest(http.MethodPost, "http://169.254.169.254/v1/traces", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("X-Goog-User-Project", "proj-c")
		w := httptest.NewRecorder()
		r.serveSpans(w, req, cluster, netip.MustParseAddr(ip))
		return w.Code
	}
	if code := post(revision, cfg.ClusterName()); code != http.StatusOK {
		t.Fatalf("the revision's export = %d", code)
	}
	if len(written) != 1 || written[0] != "proj-a" {
		t.Errorf("spans were written to %v; want the revision's own service's, in proj-a", written)
	}
	if code := post(other, cfg.ClusterName()); code != http.StatusNotFound {
		t.Errorf("a pod of no revision = %d; want 404", code)
	}
	if code := post(revision, "another-cluster"); code != http.StatusNotFound {
		t.Errorf("another cluster's pod = %d; want 404", code)
	}
	if code := post(gone, cfg.ClusterName()); code != http.StatusServiceUnavailable {
		t.Errorf("a pod that could not be read = %d; want 503", code)
	}
}
