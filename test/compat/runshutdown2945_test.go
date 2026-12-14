//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/protobuf/types/known/durationpb"
)

// covers: google.cloud.run.v2.Services/CreateService, google.cloud.run.v2.Services/UpdateService
//
// TestRunRetiredInstanceStopsTenSecondsAfterItsDrain (#2945), with the
// official run/apiv2 client: Cloud Run's container contract
// (https://docs.cloud.google.com/run/docs/container-contract, read
// 2026-12-14) lets "requests already being processed ... complete" when an
// instance is shut down, then sends SIGTERM, "indicating the start of a 10
// second period before the actual shutdown occurs, at which point Cloud Run
// sends a SIGKILL signal". The service's container is busybox httpd as PID
// 1, which ignores SIGTERM, with a request timeout of 600 s, which Knative
// would otherwise give its pods as their grace. A new revision takes all
// the traffic while a 20-second request is in flight on the first:
//
//   - the in-flight request completes, 200, after the old revision is
//     retired (draining is not cut to 10 s);
//   - once the old pod's queue-proxy has stopped (its drain is over), the
//     pod is gone within 10 s and some slack, not 600 s later.
func TestRunRetiredInstanceStopsTenSecondsAfterItsDrain(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvRun)
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is not set: the test reads the instance's pods", envKubeconfig)
	}
	c := runClient(t, h)
	ctx := runWait(t)

	id := "compat-shutdown"
	name := runParent(h) + "/services/" + id
	script := `mkdir -p /www/cgi-bin && echo ok > /www/index.html &&
printf '#!/bin/sh\nsleep 20\nprintf "Content-Type: text/plain\\r\\n\\r\\ndone\\n"\n' > /www/cgi-bin/slow &&
chmod +x /www/cgi-bin/slow && exec httpd -f -p 8080 -h /www`
	template := func(gen string) *runpb.RevisionTemplate {
		return &runpb.RevisionTemplate{
			Timeout: durationpb.New(600 * time.Second),
			Scaling: &runpb.RevisionScaling{MinInstanceCount: 1},
			Containers: []*runpb.Container{{Image: serviceBusybox, Command: []string{"sh", "-c"}, Args: []string{script},
				Env: []*runpb.EnvVar{{Name: "GEN", Values: &runpb.EnvVar_Value{Value: gen}}}}},
		}
	}
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id,
		Service: &runpb.Service{Template: template("1")}})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(h.Context(), &runpb.DeleteServiceRequest{Name: name}) })
	svc, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("waiting for the service: %v", err)
	}
	base, host := ingress(t), hostOf(t, svc.GetUri())
	var code int
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if code, _ = httpGet(t, base, host, "/"); code == http.StatusOK {
			break
		}
	}
	if code != http.StatusOK {
		t.Fatalf("the service served %d", code)
	}
	old := shutdownPods(t, kubeconfig, id, "1")
	if len(old) == 0 {
		t.Fatal("the first revision has no pod")
	}

	type result struct {
		code int
		body string
		err  error
	}
	slow := make(chan result, 1)
	go func() {
		code, body, err := doRequest(http.MethodGet, base+"/cgi-bin/slow", host, "", 90*time.Second)
		slow <- result{code, body, err}
	}()
	time.Sleep(3 * time.Second)

	svc.Template = template("2")
	uop, err := c.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: svc})
	if err != nil {
		t.Fatalf("UpdateService: %v", err)
	}
	if _, err := waitLRO(ctx, uop); err != nil {
		t.Fatalf("waiting for the second revision: %v", err)
	}

	// Follow the old pods until they are gone: when each began to stop,
	// when its queue-proxy stopped (its drain was over), and when it went.
	// The wait ends short of go test's own deadline, so a pod that never
	// goes fails the test with what was seen of it, not a panic's stacks
	// (main run 49362052346's crossservice 26/36 waited 7m18s, then
	// panicked with no word of the pod).
	type times struct{ deleting, drained, gone time.Time }
	seen := map[string]*times{}
	for _, p := range old {
		seen[p.name] = &times{}
	}
	retired := time.Now()
	deadline := retired.Add(12 * time.Minute)
	if d, ok := t.Deadline(); ok && d.Add(-30*time.Second).Before(deadline) {
		deadline = d.Add(-30 * time.Second)
	}
	for ; ; time.Sleep(time.Second) {
		now := time.Now()
		pods := map[string]shutdownPodState{}
		for _, p := range shutdownPods(t, kubeconfig, id, "1") {
			pods[p.name] = p
		}
		left := 0
		for n, ts := range seen {
			p, ok := pods[n]
			switch {
			case !ok:
				if ts.gone.IsZero() {
					ts.gone = now
				}
				continue
			case p.deleting && ts.deleting.IsZero():
				ts.deleting = now
			}
			if p.deleting && !p.queueProxyRunning && ts.drained.IsZero() {
				ts.drained = now
			}
			left++
		}
		if left == 0 {
			break
		}
		if now.After(deadline) {
			var at []string
			for n, ts := range seen {
				at = append(at, fmt.Sprintf("%s: stopping %s, drained %s, gone %s", n,
					sinceRetired(retired, ts.deleting), sinceRetired(retired, ts.drained), sinceRetired(retired, ts.gone)))
			}
			t.Fatalf("the first revision's pods are still there %s after it was retired: %v (%s)",
				now.Sub(retired).Round(time.Second), pods, strings.Join(at, "; "))
		}
	}

	r := <-slow
	if r.err != nil || r.code != http.StatusOK || strings.TrimSpace(r.body) != "done" {
		t.Errorf("the request in flight when the revision was retired = %d %q %v; want 200 done", r.code, r.body, r.err)
	}
	for n, ts := range seen {
		if ts.drained.IsZero() {
			// Gone between two reads: its drain and its stop were quick.
			continue
		}
		if d := ts.gone.Sub(ts.drained); d > 25*time.Second {
			t.Errorf("pod %s stopped %s after its drain was over; Cloud Run sends SIGKILL 10 s after SIGTERM", n, d)
		}
		if !ts.deleting.IsZero() {
			if d := ts.gone.Sub(ts.deleting); d > 5*time.Minute {
				t.Errorf("pod %s took %s to stop; the request timeout (600 s) was its grace", n, d)
			}
		}
	}
}

// sinceRetired is when at was, after the revision was retired, or
// "never" when it has not happened.
func sinceRetired(retired, at time.Time) string {
	if at.IsZero() {
		return "never"
	}
	return "at " + at.Sub(retired).Round(time.Second).String()
}

// shutdownPodState is a revision pod the test follows.
type shutdownPodState struct {
	name              string
	deleting          bool
	queueProxyRunning bool
}

// shutdownPods lists the pods of service id's revision of the given
// configuration generation.
func shutdownPods(t *testing.T, kubeconfig, id, generation string) []shutdownPodState {
	t.Helper()
	raw, err := exec.Command("kubectl", "--kubeconfig", kubeconfig, "-n", "default", "get", "pods",
		"-l", "serving.knative.dev/configurationGeneration="+generation, "-o", "json").Output()
	if err != nil {
		t.Fatalf("kubectl get pods: %v", err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string
				Labels            map[string]string
				DeletionTimestamp *string `json:"deletionTimestamp"`
			}
			Status struct {
				ContainerStatuses []struct {
					Name  string
					State struct {
						Running *struct{} `json:"running"`
					}
				} `json:"containerStatuses"`
			}
		}
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("kubectl get pods: %v", err)
	}
	var out []shutdownPodState
	for _, p := range list.Items {
		if !strings.HasPrefix(p.Metadata.Labels["serving.knative.dev/service"], id) {
			continue
		}
		s := shutdownPodState{name: p.Metadata.Name, deleting: p.Metadata.DeletionTimestamp != nil}
		for _, c := range p.Status.ContainerStatuses {
			if c.Name == "queue-proxy" && c.State.Running != nil {
				s.queueProxyRunning = true
			}
		}
		out = append(out, s)
	}
	return out
}
