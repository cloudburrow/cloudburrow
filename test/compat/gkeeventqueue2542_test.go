//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"

	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// TestGKEEventWriteQueueOutage2542 (#2542, #2504, #2511): on a cluster
// made with the Go container client, an Event whose write fails because
// the API server cannot be reached is queued, never holding back the
// Service watch, and retried as client-go's
// recordToSink retries it (tools/record/event.go: up to 12 tries, 10 s
// apart, the first sleep a random part of that), and the later Events of
// the same recorder wait behind it, in order:
//   - the host is cut off from the cluster's API server (new connections
//     from the kind network's gateway, the host's source, are reset, as
//     an API server outage would reset them), while the Service watch
//     CloudBurrow already holds stays open;
//   - inside the control plane node, where the API server stays
//     reachable, a Service is created and another one's annotation
//     changed: the watch delivers both, and ingress-gce's recorder of the
//     namespace records ADD and Annotations, whose writes fail;
//   - once the host reaches the API server again both Events are written,
//     each once, carrying the times they were made (during the outage),
//     ADD first, and the new Service's first sync's
//     SyncLoadBalancerSuccessful only after its ADD.
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster
func TestGKEEventWriteQueueOutage2542(t *testing.T) {
	h := New(t)
	_ = h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	for _, tool := range []string{"kubectl", "docker"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required", tool)
		}
	}
	instance := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if instance == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set: the cluster's control plane container is not known")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	const zone = "us-central1-c"
	czone := "projects/" + h.Project() + "/locations/" + zone
	cname := fmt.Sprintf("geq-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() { gkeDeleteCluster(t, cg, h.Project(), zone, cname) })
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, h.Project(), zone, op)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, cluster)
	cp := gke.KindName(instance, czone+"/clusters/"+cname) + "-control-plane"
	// inNode runs kubectl in the control plane node, through its own
	// admin kubeconfig: its connections to the API server stay inside the
	// node, so the cut below does not reach them.
	inNode := func(stdin string, args ...string) (string, error) {
		c := exec.CommandContext(ctx, "docker", append([]string{"exec", "-i", cp, "kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf"}, args...)...)
		if stdin != "" {
			c.Stdin = strings.NewReader(stdin)
		}
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := inNode("", "get", "--raw", "/readyz"); err != nil {
		t.Fatalf("kubectl in %s: %v\n%s", cp, err, out)
	}

	service := func(name string) string {
		return `apiVersion: v1
kind: Service
metadata:
  name: ` + name + `
  annotations:
    cloud.google.com/l4-rbs: enabled
spec:
  type: LoadBalancer
  selector: {app: none}
  ports:
  - {name: t, protocol: TCP, port: 80, targetPort: 8080}
`
	}
	if out, err := kubectlRun(kc, service("eqa"), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	// events are the Services' Events, one line each: the Service, the
	// reason, the count, firstTimestamp and creationTimestamp.
	const tmpl = `go-template={{range .items}}{{.involvedObject.name}} {{.reason}} {{.count}} {{.firstTimestamp}} {{.metadata.creationTimestamp}}{{"\n"}}{{end}}`
	events := func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service", "-o", tmpl)
		return out
	}
	type ev struct {
		count          string
		first, created time.Time
	}
	find := func(out, svc, reason string, after time.Time) []ev {
		var got []ev
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			if len(f) != 5 || f[0] != svc || f[1] != reason {
				continue
			}
			first, _ := time.Parse(time.RFC3339, f[3])
			created, _ := time.Parse(time.RFC3339, f[4])
			if !first.Before(after) {
				got = append(got, ev{f[2], first, created})
			}
		}
		return got
	}
	lb5Eventually(t, "eqa's first sync", events, func(s string) bool { return len(find(s, "eqa", "SyncLoadBalancerSuccessful", time.Time{})) > 0 })

	time.Sleep(5 * time.Second) // eqa's first Events well before the cut
	// The cut: new connections from the kind network's gateway (the
	// host's connections through the published port) to the API server
	// are reset, as CloudBurrow's own closed endpoint resets them.
	gwOut, err := exec.CommandContext(ctx, "docker", "network", "inspect", "kind", "-f", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").CombinedOutput()
	if err != nil {
		t.Fatalf("docker network inspect kind: %v\n%s", err, gwOut)
	}
	gw := ""
	for _, f := range strings.Fields(string(gwOut)) {
		if strings.Count(f, ".") == 3 {
			gw = f
		}
	}
	if gw == "" {
		t.Fatalf("the kind network has no IPv4 gateway: %q", gwOut)
	}
	rule := []string{"INPUT", "-p", "tcp", "-s", gw, "--dport", "6443", "-m", "conntrack", "--ctstate", "NEW",
		"-m", "comment", "--comment", "cloudburrow-test-2542", "-j", "REJECT", "--reject-with", "tcp-reset"}
	iptables := func(op string) error {
		out, err := exec.Command("docker", append([]string{"exec", cp, "iptables", op}, rule...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("iptables %s: %v\n%s", op, err, out)
		}
		return nil
	}
	cut := false
	restore := func() {
		if cut {
			if err := iptables("-D"); err != nil {
				t.Error(err)
			}
			cut = false
		}
	}
	t.Cleanup(restore)
	if err := iptables("-I"); err != nil {
		t.Fatal(err)
	}
	cut = true
	cutAt := time.Now()
	if out, err := kubectlRun(kc, "", 20*time.Second, "get", "--raw", "/readyz"); err == nil {
		t.Fatalf("the host still reaches the API server through the cut: %s", out)
	}
	if out, err := inNode(service("eqb"), "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create in the node: %v\n%s", err, out)
	}
	time.Sleep(2 * time.Second)
	if out, err := inNode("", "annotate", "service", "eqa", "example.com/round=1"); err != nil {
		t.Fatalf("kubectl annotate in the node: %v\n%s", err, out)
	}
	annotated := time.Now()
	// Long enough for at least one retry to fail too.
	time.Sleep(25 * time.Second)
	restore()
	opened := time.Now()

	// The Events made since the cut (eqa's own earlier Annotations, of its
	// first sync, at least 5 s before, aside), in RFC 3339's whole seconds.
	since := cutAt.Truncate(time.Second)
	out := lb5Eventually(t, "eqb's ADD, eqa's Annotations and eqb's first sync after the outage", events, func(s string) bool {
		return len(find(s, "eqb", "ADD", since)) > 0 && len(find(s, "eqa", "Annotations", since)) > 0 && len(find(s, "eqb", "SyncLoadBalancerSuccessful", since)) > 0
	})
	add, ann, sync := find(out, "eqb", "ADD", since), find(out, "eqa", "Annotations", since), find(out, "eqb", "SyncLoadBalancerSuccessful", since)
	if len(add) != 1 || len(ann) != 1 || add[0].count != "1" || ann[0].count != "1" {
		t.Fatalf("ADD %+v and Annotations %+v, want one of each, count 1:\n%s", add, ann, out)
	}
	// Made during the outage (firstTimestamp, CloudBurrow's clock),
	// written after it (creationTimestamp, the API server's): a margin of
	// 2 s each for the two clocks and RFC 3339's whole seconds.
	for _, e := range []struct {
		what string
		ev
	}{{"eqb's ADD", add[0]}, {"eqa's Annotations", ann[0]}} {
		if !e.first.Before(opened.Add(-5 * time.Second)) {
			t.Errorf("%s was made at %s, want during the outage (it ended %s)", e.what, e.first, opened)
		}
		if e.created.Before(opened.Add(-2 * time.Second)) {
			t.Errorf("%s was written at %s, want after the outage (it ended %s)", e.what, e.created, opened)
		}
	}
	// The failing write of ADD held back neither the watch nor the time
	// of the Event recorded behind it: Annotations was made when the
	// watch delivered the change (3 s for the clocks and whole seconds).
	if ann[0].first.After(annotated.Add(3 * time.Second)) {
		t.Errorf("eqa's Annotations was made at %s, want by %s: the watch waited on ADD's write", ann[0].first, annotated)
	}
	// In order on the namespace's recorder: ADD, then Annotations, then
	// the new Service's first sync.
	if ann[0].created.Before(add[0].created) {
		t.Errorf("Annotations written at %s before ADD at %s", ann[0].created, add[0].created)
	}
	if sync[0].created.Before(add[0].created) {
		t.Errorf("eqb's SyncLoadBalancerSuccessful written at %s before its ADD at %s", sync[0].created, add[0].created)
	}
}
