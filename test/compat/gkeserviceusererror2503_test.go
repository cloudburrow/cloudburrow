//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// TestGKEServiceAddressInUseUserError2503 (#2503, #2504): on a cluster
// made with the Go container client, two Services ask for one static
// external address, reserved with the Go compute client, on one port.
//   - The second external (backend service based) Service's forwarding
//     rule is refused (400, "Specified IP address is in-use and would
//     result in a conflict."). ingress-gce's L4 controller returns it as
//     an IPConfigurationError, a user error (pkg/l4/resources/
//     forwarding_rules.go, user_error.go), records
//     SyncExternalLoadBalancerFailed once, and does not retry it: its
//     count stays 1.
//   - A legacy (target pool) Service on the same address and port is
//     Kubernetes' service controller's, which has no user errors: it
//     retries on its queue (5 s doubled) and records SyncLoadBalancerFailed
//     on each retry, counted on one Event.
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster, compute.addresses.insert, compute.addresses.get, compute.addresses.delete
func TestGKEServiceAddressInUseUserError2503(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	const zone, region = "us-central1-c", "us-central1"
	p := h.Project()
	czone := "projects/" + p + "/locations/" + zone
	n := time.Now().UnixNano() % 1e6
	cname := fmt.Sprintf("gue-%d", n)

	addrs, err := computeapi.NewAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { addrs.Close() })
	aname := fmt.Sprintf("gue-vip-%d", n)
	op, err := addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{Name: proto.String(aname)}})
	if err != nil {
		t.Fatalf("reserve the address: %v", err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	// Released last: the clusters' forwarding rules go first.
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer dcancel()
		for i := 0; i < 20; i++ {
			if _, err := addrs.Delete(dctx, &computepb.DeleteAddressRequest{Project: p, Region: region, Address: aname}); err == nil || computeCode(err) == 404 {
				return
			}
			time.Sleep(5 * time.Second)
		}
		t.Logf("address %s not released", aname)
	})
	a, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: aname})
	if err != nil {
		t.Fatal(err)
	}
	vip := a.GetAddress()

	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, cname) })
	cop, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, cop)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, cluster)
	t.Cleanup(func() {
		_, _ = kubectlRun(kc, "", 2*time.Minute, "delete", "service", "first", "second", "legacy", "--ignore-not-found", "--wait=true")
	})

	svc := func(name string, rbs bool) string {
		ann := ""
		if rbs {
			ann = "  annotations:\n    cloud.google.com/l4-rbs: enabled\n"
		}
		return "apiVersion: v1\nkind: Service\nmetadata:\n  name: " + name + "\n" + ann +
			"spec:\n  type: LoadBalancer\n  loadBalancerIP: " + vip + "\n  selector: {app: none}\n  ports:\n  - {name: t, protocol: TCP, port: 80, targetPort: 8080}\n"
	}
	events := func(name string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name="+name,
			"-o", `go-template={{range .items}}{{.count}} {{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
		return out
	}
	// count is the count of the Event line after its count that is line.
	count := func(out, line string) int {
		for _, l := range strings.Split(out, "\n") {
			if c, rest, ok := strings.Cut(l, " "); ok && rest == line {
				v, _ := strconv.Atoi(c)
				return v
			}
		}
		return 0
	}

	if out, err := kubectlRun(kc, svc("first", true), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	const synced = "Normal SyncLoadBalancerSuccessful loadbalancer-controller: Successfully ensured IPv4 External LoadBalancer resources"
	lb5Eventually(t, "first's sync", func() string { return events("first") }, func(s string) bool { return count(s, synced) > 0 })

	if out, err := kubectlRun(kc, svc("second", true), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	failed := `Warning SyncExternalLoadBalancerFailed loadbalancer-controller: Error ensuring Resource for L4 External LoadBalancer, err: ` +
		`IP configuration error: "` + vip + `" Specified IP address is in-use and would result in a conflict.`
	lb5Eventually(t, "second's warning", func() string { return events("second") }, func(s string) bool { return count(s, failed) > 0 })

	if out, err := kubectlRun(kc, svc("legacy", false), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	const legacyPrefix = "Warning SyncLoadBalancerFailed service-controller: Error syncing load balancer: failed to ensure load balancer: "
	legacyCount := func(s string) int {
		for _, l := range strings.Split(s, "\n") {
			if c, rest, ok := strings.Cut(l, " "); ok && strings.HasPrefix(rest, legacyPrefix) &&
				strings.Contains(rest, "Specified IP address is in-use and would result in a conflict.") {
				v, _ := strconv.Atoi(c)
				return v
			}
		}
		return 0
	}
	lb5Eventually(t, "legacy's warning", func() string { return events("legacy") }, func(s string) bool { return legacyCount(s) > 0 })

	// 40 s on: the user error was not retried; the legacy Service's sync
	// was, at 5, 15 and 35 s.
	time.Sleep(40 * time.Second)
	if out := events("second"); count(out, failed) != 1 {
		t.Errorf("second's warning counted %d times, want 1 (a user error is not retried):\n%s", count(out, failed), out)
	}
	if out := events("legacy"); legacyCount(out) < 3 {
		t.Errorf("legacy's warning counted %d times, want at least 3 (retried at 5, 15 and 35 s):\n%s", legacyCount(out), out)
	}
	if out := events("first"); count(out, synced) < 1 {
		t.Errorf("first lost its load balancer:\n%s", out)
	}
}
