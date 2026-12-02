//go:build compat

package compat

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestRemoteComputeServesACloudRunGPUService2209 (#2209 round 8): a Cloud
// Run service with nodeSelector.accelerator nvidia-l4 and an nvidia.com/gpu
// limit, refused UNIMPLEMENTED while the host's cluster has no GPU, is
// served once the node advertises one, its pod asking Kubernetes for the
// GPU; Cloud Run's GPU rules (4 CPU with an L4) are INVALID_ARGUMENT.
//
// The stand-in host has no NVIDIA GPU, so the node advertises a fake one
// the way Kubernetes documents advertising an extended resource (a patch of
// the node's status capacity), with the annotation `up` writes for the
// GPU's name: what NVIDIA's device plugin would advertise on a GPU VM.
// The sample container runs on it (no device plugin claims the resource,
// so the kubelet admits the pod without a device). That the real device
// plugin hands the GPU to the container on a GPU VM is UNVERIFIED
// (re-read 2026-12-02): no GPU host here.
func TestRemoteComputeServesACloudRunGPUService2209(t *testing.T) {
	_, cluster := remoteStandIn(t)
	kc := strings.TrimSpace(os.Getenv(envKubeconfig))
	ingressAddr := strings.TrimSpace(os.Getenv(envRemoteIngress))
	if kc == "" || ingressAddr == "" {
		t.Skipf("%s and %s are needed", envKubeconfig, envRemoteIngress)
	}
	node := cluster + "-control-plane"
	kubectl := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kc}, args...)...).CombinedOutput()
		return string(out), err
	}

	h := New(t)
	c := runClient(t, h)
	rctx := runWait(t)
	id := "remote-gpu"
	name := runParent(h) + "/services/" + id
	gpuService := func(cpu string) *runpb.Service {
		return &runpb.Service{Template: &runpb.RevisionTemplate{
			NodeSelector: &runpb.NodeSelector{Accelerator: "nvidia-l4"},
			Scaling:      &runpb.RevisionScaling{MaxInstanceCount: 1},
			Containers: []*runpb.Container{{Image: sampleImage,
				Env: []*runpb.EnvVar{{Name: "TARGET", Values: &runpb.EnvVar_Value{Value: "the GPU host"}}},
				Resources: &runpb.ResourceRequirements{CpuIdle: false,
					Limits: map[string]string{"cpu": cpu, "memory": "16Gi", "nvidia.com/gpu": "1"}}}}}}
	}
	create := func(cpu string) (*run.CreateServiceOperation, error) {
		return c.CreateService(rctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id, Service: gpuService(cpu)})
	}

	if _, err := create("4"); status.Code(err) != codes.Unimplemented || !strings.Contains(err.Error(), "has no NVIDIA GPU") {
		t.Fatalf("a GPU service on a cluster without GPUs = %v; want UNIMPLEMENTED naming the missing GPU", err)
	}

	// The node advertises one NVIDIA L4.
	if out, err := kubectl("patch", "node", node, "--subresource=status", "--type=json", "-p",
		`[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"}]`); err != nil {
		t.Fatalf("advertising the GPU: %v %s", err, out)
	}
	if out, err := kubectl("annotate", "--overwrite", "node", node, "cloudburrow.dev/gpu-name=NVIDIA L4"); err != nil {
		t.Fatalf("naming the GPU: %v %s", err, out)
	}
	t.Cleanup(func() {
		_, _ = kubectl("patch", "node", node, "--subresource=status", "--type=json", "-p",
			`[{"op":"remove","path":"/status/capacity/nvidia.com~1gpu"}]`)
		_, _ = kubectl("annotate", "node", node, "cloudburrow.dev/gpu-name-")
	})

	// Cloud Run's rule: an L4 needs 4 CPU. The gate reads the node again
	// within a few seconds.
	var err error
	deadline := time.Now().Add(time.Minute)
	for {
		_, err = create("2")
		if status.Code(err) != codes.Unimplemented || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "needs at least 4 CPU") {
		t.Fatalf("an L4 service with 2 CPU = %v; want INVALID_ARGUMENT", err)
	}

	op, err := create("4")
	if err != nil {
		t.Fatalf("CreateService on the GPU cluster: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: name}) })
	svc, err := waitLRO(rctx, op)
	if err != nil {
		t.Fatalf("waiting for the GPU service: %v", err)
	}
	if svc.GetTemplate().GetNodeSelector().GetAccelerator() != "nvidia-l4" {
		t.Errorf("the service reads back without its accelerator: %v", svc.GetTemplate())
	}

	// Its pod asks for the GPU: the only one in the cluster that does (the
	// Knative Service's name is the adapter's scoped one, not the ID).
	var limits string
	for deadline := time.Now().Add(time.Minute); ; {
		limits, err = kubectl("get", "pods", "-A", "-o",
			`jsonpath={range .items[*].spec.containers[*]}{.resources.limits.nvidia\.com/gpu}{"\n"}{end}`)
		if err == nil && strings.Contains(limits, "1") || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil || !strings.Contains(limits, "1") {
		t.Fatalf("no pod of the cluster asks for the GPU: %v %q", err, limits)
	}

	req, err := http.NewRequestWithContext(rctx, http.MethodGet, "http://"+ingressAddr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = hostOf(t, svc.GetUri())
	var body []byte
	deadline = time.Now().Add(2 * time.Minute)
	for {
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			body, _ = io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK && strings.Contains(string(body), "the GPU host") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("invoking the GPU service %s: %v %q", svc.GetUri(), err, body)
		}
		time.Sleep(time.Second)
	}
}
