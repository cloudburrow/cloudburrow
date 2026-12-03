//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestGKELoadBalancerServiceThroughTheBrowser2365 (#2365, round 4), in the
// served shard with Compute Engine: a served cluster's LoadBalancer
// Service, made with kubectl, is on Gateways, Services & Ingress's
// Services tab once the cluster is picked in its Cluster picker, as
// Google's list shows it: Type External load balancer, its Endpoints the
// load balancer's address (one of its own, round 5) and port. Round 5: a
// mixed-protocol Service of GKE's internal class
// (networking.gke.io/l4-regional-internal) shows as an Internal load
// balancer at its address on the network.
func TestGKELoadBalancerServiceThroughTheBrowser2365(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	endpoint(t, "CLOUDBURROW_TEST_COMPUTE") // the cluster's network and load balancer
	project := uniqueProject(t)
	name := fmt.Sprintf("gkelb-%d", time.Now().UnixNano()%1e6)
	const zone = "us-central1-a"
	base := "http://" + gkeAddr + "/v1/projects/" + project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		deadline := time.Now().Add(4 * time.Minute)
		for time.Now().Before(deadline) {
			if code, _ := do(t, http.MethodGet, base, "", ""); code == http.StatusNotFound {
				return
			}
			do(t, http.MethodDelete, base, "", "")
			time.Sleep(3 * time.Second)
		}
		t.Errorf("cluster %s survived its cleanup", name)
	})
	if code, body := do(t, http.MethodPost, "http://"+gkeAddr+"/v1/projects/"+project+"/locations/"+zone+"/clusters",
		`{"cluster":{"name":"`+name+`","initialNodeCount":1,"masterAuth":{"clientCertificateConfig":{"issueClientCertificate":true}}}}`, ""); code != http.StatusOK {
		t.Fatalf("create the cluster: %d %s", code, body)
	}
	gkeIdle(t, project, name, 8*time.Minute)
	_, body := do(t, http.MethodGet, base, "", "")
	var c struct {
		Endpoint   string `json:"endpoint"`
		MasterAuth struct {
			ClusterCaCertificate string `json:"clusterCaCertificate"`
			ClientCertificate    string `json:"clientCertificate"`
			ClientKey            string `json:"clientKey"`
		} `json:"masterAuth"`
	}
	if err := json.Unmarshal([]byte(body), &c); err != nil || c.Endpoint == "" || c.MasterAuth.ClientKey == "" {
		t.Fatalf("the cluster has no endpoint or client certificate: %v %s", err, body)
	}
	kc := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kc, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://`+c.Endpoint+`", certificate-authority-data: `+c.MasterAuth.ClusterCaCertificate+`}}]
users: [{name: u, user: {client-certificate-data: `+c.MasterAuth.ClientCertificate+`, client-key-data: `+c.MasterAuth.ClientKey+`}}]
contexts: [{name: c, context: {cluster: c, user: u}}]
current-context: c
`), 0o600); err != nil {
		t.Fatal(err)
	}
	gkeKubectl(t, kc, "create", "deployment", "web", "--image=busybox:1.36", "-n", "default", "--", "sh", "-c", "sleep 100000")
	gkeKubectl(t, kc, "expose", "deployment", "web", "--type=LoadBalancer", "--port=80", "--target-port=8080", "-n", "default")
	deadline := time.Now().Add(3 * time.Minute)
	ip := ""
	for ip == "" {
		ip = gkeKubectl(t, kc, "get", "service", "web", "-n", "default", "-o", "jsonpath={.status.loadBalancer.ingress[0].ip}")
		if ip == "" && time.Now().After(deadline) {
			t.Fatalf("the Service has no load balancer address: %s", gkeKubectl(t, kc, "get", "service", "web", "-o", "yaml"))
		}
		time.Sleep(2 * time.Second)
	}

	if !strings.HasPrefix(ip, "203.0.113.") {
		t.Errorf("the external Service's address %s is not one of its own", ip)
	}
	mixed := filepath.Join(t.TempDir(), "mixed.yaml")
	if err := os.WriteFile(mixed, []byte(`apiVersion: v1
kind: Service
metadata: {name: mixi, namespace: default}
spec:
  type: LoadBalancer
  loadBalancerClass: networking.gke.io/l4-regional-internal
  selector: {app: web}
  ports: [{name: t, protocol: TCP, port: 53, targetPort: 8053}, {name: u, protocol: UDP, port: 53, targetPort: 8053}]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	gkeKubectl(t, kc, "apply", "--server-side", "-f", mixed)
	mixIP := ""
	for deadline := time.Now().Add(3 * time.Minute); mixIP == ""; time.Sleep(2 * time.Second) {
		mixIP = gkeKubectl(t, kc, "get", "service", "mixi", "-n", "default", "-o", "jsonpath={.status.loadBalancer.ingress[0].ip}")
		if mixIP == "" && time.Now().After(deadline) {
			t.Fatalf("the mixed-protocol Service has no load balancer address: %s", gkeKubectl(t, kc, "get", "service", "mixi", "-o", "yaml"))
		}
	}

	page := "/kubernetes/services?project=" + project + "&cluster=" + name
	ready := `[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("web") && r.textContent.includes("` + ip + `:80"))`
	p := open(t)
	p.navigate(page)
	p.waitFor(ready)
	var row string
	p.eval(`[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes("`+ip+`:80")).textContent`, &row)
	if !strings.Contains(row, "External load balancer") || !strings.Contains(row, name) {
		t.Errorf("the Service's row: %q", row)
	}
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("` + mixIP + `:53"))`)
	p.eval(`[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes("`+mixIP+`:53")).textContent`, &row)
	if !strings.Contains(row, "mixi") || !strings.Contains(row, "Internal load balancer") {
		t.Errorf("the mixed-protocol Service's row: %q", row)
	}
	var picker string
	p.eval(`[...document.querySelectorAll("#view select option")].map((o) => o.textContent).join(",")`, &picker)
	if !strings.Contains(picker, name) {
		t.Errorf("the Cluster picker's options: %q", picker)
	}
	auditScreens(t, []a11yPage{{"Services of a served cluster, a LoadBalancer Service", page, ready, ""}})
	gkeKubectl(t, kc, "delete", "service", "web", "mixi", "-n", "default", "--wait=true")
}
