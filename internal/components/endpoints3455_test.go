package components

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// endpointCluster is a namespace of one Service, web, its Ready pod web-1
// and an EndpointSlice, which lists web-1 only once the Service has been
// updated `updates` times: Kubernetes looks at it again at once on an
// update, and otherwise some 17 minutes later (#3455).
type endpointCluster struct {
	mu        sync.Mutex
	updates   int
	annotated []string
}

func (e *endpointCluster) respond(call string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case strings.Contains(call, " annotate service "):
		e.annotated = append(e.annotated, call)
		return "", nil
	case strings.Contains(call, " get services,pods,endpointslices"):
		return namespaceJSON("apps", "web", "web-1", len(e.annotated) >= e.updates), nil
	}
	return "", nil
}

// namespaceJSON is a namespace's Service svc, its Ready pod, and its
// EndpointSlice, which names the pod if listed.
func namespaceJSON(ns, svc, pod string, listed bool) string {
	ep := ""
	if listed {
		ep = fmt.Sprintf(`{"conditions":{"ready":true},"targetRef":{"kind":"Pod","name":%q}}`, pod)
	}
	return fmt.Sprintf(`{"kind":"List","items":[
{"kind":"Service","metadata":{"namespace":%[4]q,"name":%[1]q},"spec":{"selector":{"app":%[1]q}}},
{"kind":"Pod","metadata":{"namespace":%[4]q,"name":%[2]q,"labels":{"app":%[1]q}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
{"kind":"EndpointSlice","metadata":{"namespace":%[4]q,"name":"s","labels":{"kubernetes.io/service-name":%[1]q}},"endpoints":[%[3]s]}]}`, svc, pod, ep, ns)
}

// A Service Kubernetes has put off is updated until it lists its pod, more
// than once if the first update came while its watch was still away, and
// is left without the annotation.
func TestAServiceWithoutItsReadyPodsIsSyncedAgain3455(t *testing.T) {
	t.Parallel()
	for _, updates := range []int{1, 3} {
		e := &endpointCluster{updates: updates}
		r := &recordingRunner{respond: e.respond}
		if err := newTestInstaller(r).WaitEndpoints(context.Background(), time.Minute, "apps"); err != nil {
			t.Fatalf("%d updates: %v", updates, err)
		}
		if len(e.annotated) < updates || len(e.annotated)%2 != 0 {
			t.Fatalf("%d updates: annotated %q", updates, e.annotated)
		}
		for k, c := range e.annotated {
			want := "-n apps annotate service web " + EndpointsSyncedAnnotation + map[bool]string{true: "=", false: "- "}[k%2 == 0]
			if !strings.Contains(c, want) {
				t.Errorf("call %d = %q, want %q", k, c, want)
			}
		}
	}
}

// A Service that lists its pods is not touched; nor is one that never does
// waited for without end.
func TestWaitEndpointsLeavesAHealthyServiceAndGivesUp3455(t *testing.T) {
	t.Parallel()
	e := &endpointCluster{}
	r := &recordingRunner{respond: e.respond}
	if err := newTestInstaller(r).WaitEndpoints(context.Background(), time.Minute, "apps"); err != nil || len(e.annotated) > 0 {
		t.Errorf("a healthy Service: %v, annotated %q", err, e.annotated)
	}
	e = &endpointCluster{updates: 1 << 20}
	err := newTestInstaller(&recordingRunner{respond: e.respond}).WaitEndpoints(context.Background(), 300*time.Millisecond, "apps")
	if !errors.Is(err, ErrInstallFailed) || !strings.Contains(err.Error(), "apps/web") {
		t.Errorf("a Service that is never synced = %v, want ErrInstallFailed naming it", err)
	}
}

// What counts as missing: a Ready pod the Service selects and its slices do
// not list as ready. Not a pod that is unready, going, or another's, nor a
// Service that selects none.
func TestMissingEndpoints3455(t *testing.T) {
	t.Parallel()
	const pod = `{"kind":"Pod","metadata":{"namespace":"apps","name":"p","labels":{"app":"a"}%s},"status":{"conditions":[{"type":"Ready","status":%q}]}}`
	const svc = `{"kind":"Service","metadata":{"namespace":"apps","name":"a"},"spec":{%s}}`
	const slice = `{"kind":"EndpointSlice","metadata":{"namespace":"apps","name":"s","labels":{"kubernetes.io/service-name":%q}},"endpoints":[{"conditions":{%s},"targetRef":{"kind":"Pod","name":%q}}]}`
	selecting := fmt.Sprintf(svc, `"selector":{"app":"a"}`)
	ready := fmt.Sprintf(pod, "", "True")
	for name, tc := range map[string]struct {
		items   []string
		missing bool
	}{
		"no slice":            {[]string{selecting, ready}, true},
		"listed":              {[]string{selecting, ready, fmt.Sprintf(slice, "a", `"ready":true`, "p")}, false},
		"readiness unstated":  {[]string{selecting, ready, fmt.Sprintf(slice, "a", ``, "p")}, false},
		"listed as unready":   {[]string{selecting, ready, fmt.Sprintf(slice, "a", `"ready":false`, "p")}, true},
		"an earlier pod":      {[]string{selecting, ready, fmt.Sprintf(slice, "a", `"ready":true`, "old")}, true},
		"another's slice":     {[]string{selecting, ready, fmt.Sprintf(slice, "b", `"ready":true`, "p")}, true},
		"an unready pod":      {[]string{selecting, fmt.Sprintf(pod, "", "False")}, false},
		"a pod being deleted": {[]string{selecting, fmt.Sprintf(pod, `,"deletionTimestamp":"2026-12-26T00:00:00Z"`, "True")}, false},
		"another's pod":       {[]string{fmt.Sprintf(svc, `"selector":{"app":"b"}`), ready}, false},
		"no selector":         {[]string{fmt.Sprintf(svc, ``), ready}, false},
	} {
		r := &recordingRunner{respond: func(string) (string, error) {
			return `{"kind":"List","items":[` + strings.Join(tc.items, ",") + `]}`, nil
		}}
		got, err := newTestInstaller(r).missingEndpoints(context.Background(), []string{"apps"})
		all, aerr := newTestInstaller(r).missingEndpoints(context.Background(), nil)
		if aerr != nil || strings.Join(all, " ") != strings.Join(got, " ") || !strings.HasSuffix(r.calls[len(r.calls)-1], " get services,pods,endpointslices.discovery.k8s.io -A -o json") {
			t.Errorf("%s: over the whole cluster %q (%v), want %q", name, all, aerr, got)
		}
		if err != nil || (len(got) == 1 && got[0] == "apps/a") != tc.missing || len(got) > 1 {
			t.Errorf("%s: missing %q (%v), want missing %v", name, got, err, tc.missing)
		}
	}
}

// On a warm start the gateway starts only once its configuration server's
// Service lists the new pod, not merely once that pod is Ready.
func TestTheGatewayWaitsForItsConfigurationServersService3455(t *testing.T) {
	t.Parallel()
	w := newWarmCluster(func(string) bool { return true })
	var mu sync.Mutex
	updated := false
	r := &recordingRunner{respond: func(call string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(call, "-n knative-serving get services,pods,endpointslices"):
			return namespaceJSON("knative-serving", "net-kourier-controller", "net-kourier-controller-new-0", updated), nil
		case strings.Contains(call, "-n knative-serving annotate service net-kourier-controller "):
			updated = true
			return "", nil
		case strings.Contains(call, "get services,pods,endpointslices"):
			return "", nil
		case strings.Contains(call, "-n kourier-system patch deployment") && !updated:
			t.Error("the gateway was restarted before its configuration server had an endpoint")
		}
		return w.respond(call)
	}}
	if err := newTestInstaller(r).RestartKnative(context.Background(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if !updated || !strings.Contains(strings.Join(w.patched(), " "), "kourier-system/3scale-kourier-gateway") {
		t.Errorf("updated %v, restarted %v", updated, w.patched())
	}
}
