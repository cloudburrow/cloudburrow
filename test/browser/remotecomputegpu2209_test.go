//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// TestRemoteComputeConsoleGPUs2209 (#2209 round 8): on a compute host whose
// cluster schedules an NVIDIA GPU, the Instance page's Compute card has a
// GPUs in the cluster row naming it. The stand-in host has no GPU, so the
// node advertises a fake one as Kubernetes documents for an extended
// resource (the device plugin's nvidia.com/gpu on a GPU VM), named by the
// annotation `up` writes; the row goes when the node stops advertising it.
// WCAG: the row's text meets contrast.
func TestRemoteComputeConsoleGPUs2209(t *testing.T) {
	if strings.TrimSpace(os.Getenv(envRemoteCompute)) == "" {
		t.Skipf("%s is not set: the instance's compute is this machine's Docker", envRemoteCompute)
	}
	token := strings.TrimSpace(os.Getenv(envAdminToken))
	kc := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_KUBECONFIG"))
	cluster := strings.TrimSpace(os.Getenv(envCluster))
	if token == "" || kc == "" || cluster == "" {
		t.Fatalf("%s, CLOUDBURROW_TEST_KUBECONFIG and %s are required", envAdminToken, envCluster)
	}
	node := cluster + "-control-plane"
	kubectl := func(args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kc}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("kubectl %v: %v %s", args, err, out)
		}
	}
	unadvertise := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = exec.CommandContext(ctx, "kubectl", "--kubeconfig", kc, "patch", "node", node, "--subresource=status", "--type=json", "-p",
			`[{"op":"remove","path":"/status/capacity/nvidia.com~1gpu"}]`).Run()
		_ = exec.CommandContext(ctx, "kubectl", "--kubeconfig", kc, "annotate", "node", node, "cloudburrow.dev/gpu-name-").Run()
	}
	kubectl("patch", "node", node, "--subresource=status", "--type=json", "-p",
		`[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"}]`)
	kubectl("annotate", "--overwrite", "node", node, "cloudburrow.dev/gpu-name=NVIDIA L4")
	t.Cleanup(unadvertise)

	// The API says it once the nodes' allocatable has it.
	deadline := time.Now().Add(time.Minute)
	for {
		_, body := consoleDo(t, http.MethodGet, "/api/instance/compute", "")
		var view struct {
			GPUs *struct {
				State string
				GPUs  []struct{ Name string }
			}
		}
		_ = json.Unmarshal([]byte(body), &view)
		if view.GPUs != nil && view.GPUs.State == "ready" && len(view.GPUs.GPUs) == 1 && view.GPUs.GPUs[0].Name == "NVIDIA L4" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /api/instance/compute never had the node's GPU: %s", body)
		}
		time.Sleep(2 * time.Second)
	}

	p := open(t)
	p.navigate("/instance")
	p.waitFor(`document.querySelector("#instance-token-form #instance-token") !== null`)
	p.forgive() // the page's first read is refused with 401, on purpose
	p.run(chromedp.SendKeys(chromedp.CSS(`#instance-token`), token), chromedp.KeyEvent(kb.Enter))
	p.waitFor(`document.querySelector("#instance-compute-gpus") !== null`)
	var got, label string
	p.eval(`document.getElementById("instance-compute-gpus").textContent`, &got)
	p.eval(`document.getElementById("instance-compute-gpus").previousElementSibling.textContent`, &label)
	if label != "GPUs in the cluster" || got != "1 × NVIDIA L4, schedulable as nvidia.com/gpu" {
		t.Errorf("GPUs row = %q: %q", label, got)
	}
	for _, c := range p.contrastFailures() {
		t.Errorf("the Instance page: %s", c)
	}

	unadvertise()
	deadline = time.Now().Add(time.Minute)
	for {
		if _, body := consoleDo(t, http.MethodGet, "/api/instance/compute", ""); !strings.Contains(body, `"gpus"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the GPU stayed in /api/instance/compute after the node stopped advertising it")
		}
		time.Sleep(2 * time.Second)
	}
}
