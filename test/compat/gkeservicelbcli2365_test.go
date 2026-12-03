//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/api/iterator"
)

// gkeInternalService is an internal LoadBalancer Service of a Deployment
// that answers on 8080.
const gkeInternalService = `apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  replicas: 1
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      terminationGracePeriodSeconds: 1
      containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "mkdir -p /w && echo hi > /w/index.html && httpd -f -p 8080 -h /w"]}]
---
apiVersion: v1
kind: Service
metadata: {name: web, annotations: {networking.gke.io/load-balancer-type: Internal}}
spec:
  type: LoadBalancer
  selector: {app: web}
  loadBalancerSourceRanges: ["10.0.0.0/8"]
  ports: [{port: 80, targetPort: 8080}]
`

// gkeServiceAddress waits for the Service's load balancer address.
func gkeServiceAddress(t *testing.T, kc, name string) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Minute)
	for {
		ip, _ := kubectlRun(kc, "", time.Minute, "get", "service", name, "-o", "jsonpath={.status.loadBalancer.ingress[0].ip}")
		if ip = strings.TrimSpace(ip); ip != "" {
			return ip
		}
		if time.Now().After(deadline) {
			out, _ := kubectlRun(kc, "", time.Minute, "get", "service", name, "-o", "yaml")
			t.Fatalf("Service %s has no load balancer address:\n%s", name, out)
		}
		time.Sleep(3 * time.Second)
	}
}

// TestGcloudContainerLoadBalancerService2365 (#2365, round 4): gcloud
// makes a cluster with --enable-l4-ilb-subsetting; an internal
// LoadBalancer Service made with kubectl is seen through gcloud compute
// as GKE makes it: forwarding-rules list (k8s2-tcp-…, INTERNAL, the
// Service's address), backend-services describe (GCE_VM_IP network
// endpoint groups), firewall-rules list (the allow rule's sources are
// loadBalancerSourceRanges, the deny rule, the shared health check's
// rule), network-endpoint-groups list; deleting the Service empties them.
//
// covers: compute.forwardingRules.list, compute.regionBackendServices.get, compute.networkEndpointGroups.aggregatedList
func TestGcloudContainerLoadBalancerService2365(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	computeOpts(t, h)        // skips without CLOUDBURROW_TEST_COMPUTE
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	gc := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name,
			"CLOUDSDK_CONTAINER_USE_CLIENT_CERTIFICATE=true", "KUBECONFIG="+filepath.Join(t.TempDir(), "kubeconfig"))
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, b)
		}
		return strings.TrimSpace(string(b))
	}
	const zone, region = "us-central1-c", "us-central1"
	cluster := fmt.Sprintf("gc-lb-%d", time.Now().UnixNano()%1e6)
	full := "projects/" + h.Project() + "/locations/" + zone + "/clusters/" + cluster
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, g, h.Project(), zone, op)
		}
	})
	gc("container", "clusters", "create", cluster, "--zone", zone, "--num-nodes", "1", "--issue-client-certificate", "--enable-l4-ilb-subsetting")
	if v := gc("container", "clusters", "describe", cluster, "--zone", zone, "--format=value(networkConfig.enableL4ilbSubsetting)"); v != "True" {
		t.Errorf("networkConfig.enableL4ilbSubsetting = %q", v)
	}
	c, err := g.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: full})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, c)
	if out, err := kubectlRun(kc, gkeInternalService, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	ip := gkeServiceAddress(t, kc, "web")

	rules := gc("compute", "forwarding-rules", "list", "--regions", region, "--filter", "name~^k8s2-tcp-.*-default-web-",
		"--format=value(name,IPAddress,loadBalancingScheme,backendService.basename())")
	f := strings.Split(rules, "\t")
	if len(f) != 4 || f[1] != ip || f[2] != "INTERNAL" || !strings.HasPrefix(f[3], "k8s2-") {
		t.Fatalf("forwarding-rules list: %q", rules)
	}
	backend := f[3]
	var bs struct {
		LoadBalancingScheme string
		Backends            []struct{ Group string }
		HealthChecks        []string
	}
	if err := json.Unmarshal([]byte(gc("compute", "backend-services", "describe", backend, "--region", region, "--format=json")), &bs); err != nil ||
		bs.LoadBalancingScheme != "INTERNAL" || len(bs.Backends) != 1 || !strings.Contains(bs.Backends[0].Group, "/networkEndpointGroups/"+backend) ||
		len(bs.HealthChecks) != 1 || !strings.HasSuffix(bs.HealthChecks[0], "-l4-shared-hc") {
		t.Errorf("backend-services describe: %+v %v", bs, err)
	}
	fws := gc("compute", "firewall-rules", "list", "--filter", "name~^k8s2-", "--format=value(name,sourceRanges.list(),destinationRanges.list(),priority)", "--sort-by=name")
	want := []string{backend + "\t10.0.0.0/8\t" + ip + "\t999", backend + "-deny\t0.0.0.0/0\t" + ip + "\t1000"}
	for _, w := range want {
		if !strings.Contains(fws, w) {
			t.Errorf("firewall-rules list has no %q:\n%s", w, fws)
		}
	}
	if !strings.Contains(fws, "-l4-shared-hc-fw\t130.211.0.0/22,35.191.0.0/16,209.85.152.0/22,209.85.204.0/22") {
		t.Errorf("firewall-rules list has no shared health check rule:\n%s", fws)
	}
	if negs := gc("compute", "network-endpoint-groups", "list", "--filter", "name="+backend, "--format=value(networkEndpointType,size)"); negs != "GCE_VM_IP\t1" {
		t.Errorf("network-endpoint-groups list: %q", negs)
	}

	if out, err := kubectlRun(kc, "", 3*time.Minute, "delete", "service", "web", "--wait=true"); err != nil {
		t.Fatalf("deleting the Service: %v\n%s", err, out)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		left := gc("compute", "forwarding-rules", "list", "--regions", region, "--filter", "name~^k8s2-", "--format=value(name)") +
			gc("compute", "firewall-rules", "list", "--filter", "name~^k8s2-", "--format=value(name)")
		// An empty list's filter warning is not a resource.
		var names []string
		for _, l := range strings.Split(left, "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "WARNING:") {
				names = append(names, l)
			}
		}
		if len(names) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the Service's deletion: %s", left)
		}
		time.Sleep(3 * time.Second)
	}
}

// TestTerraformContainerLoadBalancerService2365 (#2365, round 4):
// Terraform's google_container_cluster with enable_l4_ilb_subsetting, an
// internal LoadBalancer Service made with kubectl (the kubernetes provider
// is not in the tools image), and the google provider's
// google_compute_forwarding_rule and google_compute_region_backend_service
// data sources reading the load balancer GKE made; the plan stays clean.
func TestTerraformContainerLoadBalancerService2365(t *testing.T) {
	h := New(t)
	c, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	computeOpts(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	name := fmt.Sprintf("tflb-%d", time.Now().UnixNano()%1e6)
	const zone, region = "us-central1-a", "us-central1"
	clusterName := "projects/" + m.project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
			if op, err := c.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
				gkeWait(t, c, m.project, zone, op)
			}
		}
	})
	cluster := fmt.Sprintf(`
resource "google_container_cluster" "c" {
  project                  = %q
  name                     = %q
  location                 = %q
  initial_node_count       = 1
  deletion_protection      = false
  enable_l4_ilb_subsetting = true
  master_auth {
    client_certificate_config {
      issue_client_certificate = true
    }
  }
}
`, m.project, name, zone)
	m.write(cluster)
	m.must("init", "-input=false", "-no-color")
	m.apply()
	got, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetNetworkConfig().GetEnableL4IlbSubsetting() {
		t.Errorf("enable_l4_ilb_subsetting did not reach networkConfig: %v", got.GetNetworkConfig())
	}
	kc := gkeKubeconfig(t, got)
	if out, err := kubectlRun(kc, gkeInternalService, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	ip := gkeServiceAddress(t, kc, "web")
	out, _ := kubectlRun(kc, "", time.Minute, "get", "service", "web", "-o", "jsonpath={.metadata.finalizers}")
	if !strings.Contains(out, "gke.networking.io/l4-ilb-v2") {
		t.Errorf("the Service's finalizers: %s", out)
	}
	// The rule's name, from the API, for the data sources.
	rule := ""
	for _, line := range strings.Split(regionRuleNames(t, h, m.project, region), "\n") {
		if strings.HasPrefix(line, "k8s2-tcp-") && strings.Contains(line, "-default-web-") {
			rule = line
		}
	}
	if rule == "" {
		t.Fatalf("no k8s2-tcp- rule of default/web")
	}
	m.write(cluster + fmt.Sprintf(`
data "google_compute_forwarding_rule" "web" {
  project = %[1]q
  region  = %[2]q
  name    = %[3]q
}
data "google_compute_region_backend_service" "web" {
  project = %[1]q
  region  = %[2]q
  name    = basename(data.google_compute_forwarding_rule.web.backend_service)
}
output "ip" { value = data.google_compute_forwarding_rule.web.ip_address }
output "scheme" { value = data.google_compute_forwarding_rule.web.load_balancing_scheme }
output "backend_scheme" { value = data.google_compute_region_backend_service.web.load_balancing_scheme }
`, m.project, region, rule))
	m.apply()
	for k, want := range map[string]string{"ip": ip, "scheme": "INTERNAL", "backend_scheme": "INTERNAL"} {
		if v := strings.TrimSpace(m.must("output", "-raw", k)); v != want {
			t.Errorf("output %s = %q, want %q", k, v, want)
		}
	}
	gkePlanClean(t, m)
	if out, err := kubectlRun(kc, "", 3*time.Minute, "delete", "service", "web", "--wait=true"); err != nil {
		t.Fatalf("deleting the Service: %v\n%s", err, out)
	}
	m.write(cluster)
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}

// regionRuleNames are the names of a region's forwarding rules, one a
// line, read through the Go client.
func regionRuleNames(t *testing.T, h *Harness, project, region string) string {
	t.Helper()
	ctx := context.Background()
	frs, err := computeapi.NewForwardingRulesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer frs.Close()
	var names []string
	it := frs.List(ctx, &computepb.ListForwardingRulesRequest{Project: project, Region: region})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("forwardingRules.list: %v", err)
		}
		names = append(names, r.GetName())
	}
	return strings.Join(names, "\n")
}
