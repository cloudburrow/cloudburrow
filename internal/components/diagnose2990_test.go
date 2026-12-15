package components

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuilder is a strings.Builder safe for the installer's goroutines.
type syncBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuilder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuilder) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A warm restart whose new activator pod never turns Ready writes why to
// up's log before its error (#2990): the pod's description without its
// containers' environment, its logs (current and previous), the
// namespace's events, the cluster's Corefile and CoreDNS's last lines,
// framed so `up --detach` prints the block. Main run 49527542965 said
// only "0 of 1 new pods Ready".
func TestARestartThatTimesOutWritesItsDiagnostics2990(t *testing.T) {
	t.Parallel()
	w := newWarmCluster(func(dep string) bool { return dep != "activator" })
	r := &recordingRunner{}
	r.respond = func(call string) (string, error) {
		switch {
		case strings.Contains(call, " describe pod activator-new-0"):
			return "Name: activator-new-0\nContainers:\n  activator:\n    Ready: False\n    Environment:\n      SECRET_TOKEN:  hunter2\n      POD_NAME:  activator-new-0 (v1:metadata.name)\n    Mounts:\n      /var/run from x (ro)\n" +
				"Conditions:\n  Ready False\nEvents:\n  Warning  Unhealthy  readiness probe failed: HTTP probe failed with statuscode: 500\n", nil
		case strings.Contains(call, " logs activator-new-0") && strings.Contains(call, "--previous"):
			return "", errors.New("previous terminated container \"activator\" not found")
		case strings.Contains(call, " logs activator-new-0"):
			return "[pod/activator-new-0/activator] Websocket connection could not be established: dial tcp: lookup autoscaler.knative-serving.svc.cluster.local: i/o timeout\n", nil
		case strings.Contains(call, " get events"):
			return "LAST SEEN   TYPE      REASON      OBJECT\n10s  Warning  Unhealthy  pod/activator-new-0\n", nil
		case strings.Contains(call, " get configmap coredns"):
			return ".:53 {\n    forward . 172.18.0.1:9077 {\n    }\n}\n", nil
		case strings.Contains(call, " logs -l k8s-app=kube-dns"):
			return "[pod/coredns-a/coredns] [ERROR] plugin/errors: 2 autoscaler.knative-serving.svc.cluster.local.example.internal. A: dial tcp 172.18.0.1:9077: connect: connection refused\n", nil
		case strings.Contains(call, "-n knative-serving get pods --sort-by"):
			// The activator's new pod, unready; an old one and another
			// Deployment's, which are not described.
			w.mu.Lock()
			s := w.stamps["knative-serving/activator"]
			w.mu.Unlock()
			return "activator-old-a||False|\nactivator-new-0|" + s + "|False|\nwebhook-new-0|" + s + "|False|\n", nil
		}
		return w.respond(call)
	}
	out := &syncBuilder{}
	in := newTestInstaller(r)
	in.Out = out
	err := in.RestartKnative(context.Background(), 500*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "knative-serving/activator did not become ready") {
		t.Fatalf("RestartKnative = %v", err)
	}
	log := out.String()
	for _, want := range []string{
		DiagnosticsBegin + " knative-serving/activator",
		"-- kubectl describe pod knative-serving/activator-new-0",
		"readiness probe failed",
		"Environment: (not shown)",
		"Mounts:",
		"logs of knative-serving/activator-new-0 (current",
		"lookup autoscaler.knative-serving.svc.cluster.local: i/o timeout",
		"logs of knative-serving/activator-new-0 (previous",
		"previous terminated container",
		"-- last events in knative-serving",
		"Unhealthy  pod/activator-new-0",
		"-- the cluster's CoreDNS Corefile",
		"forward . 172.18.0.1:9077",
		"connect: connection refused",
		DiagnosticsEnd,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
	for _, not := range []string{"hunter2", "SECRET_TOKEN", "POD_NAME", "activator-old-a", "webhook-new-0"} {
		if strings.Contains(log, not) {
			t.Errorf("the log has %q:\n%s", not, log)
		}
	}
	if strings.Index(log, DiagnosticsBegin) > strings.Index(log, DiagnosticsEnd) {
		t.Errorf("the block is not framed:\n%s", log)
	}
}

// Each part of the diagnostics is bounded: a pod that logged megabytes, or
// a namespace with hundreds of events, adds a few kilobytes.
func TestDiagnosticsAreBounded2990(t *testing.T) {
	t.Parallel()
	huge := strings.Repeat("a line of log output that goes on\n", 20000)
	r := &recordingRunner{respond: func(call string) (string, error) {
		if strings.Contains(call, " get pods --sort-by") {
			return "p1-a-b||False|\np2-a-b||False|\np3-a-b||False|\np4-a-b||True|\np5-a-b||False|2026-12-15T00:00:00Z\n", nil
		}
		return huge, nil
	}}
	out := &syncBuilder{}
	in := newTestInstaller(r)
	in.Out = out
	in.diagnose(context.Background(), "ns", "", "")
	log := out.String()
	if n := len(log); n > 2*(diagDescribe+2*diagLogBytes)+diagCorefile+diagLogBytes+20000 {
		t.Errorf("diagnostics of %d bytes", n)
	}
	// The two newest not-Ready pods that are not being deleted.
	if !strings.Contains(log, "describe pod ns/p2-a-b") || !strings.Contains(log, "describe pod ns/p3-a-b") ||
		strings.Contains(log, "describe pod ns/p1-a-b") || strings.Contains(log, "p4-a-b") || strings.Contains(log, "p5-a-b") {
		t.Errorf("described the wrong pods:\n%s", log[:2000])
	}
}
