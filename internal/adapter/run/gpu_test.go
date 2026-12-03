package run

import (
	"strings"
	"testing"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	runv1 "google.golang.org/api/run/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// withClusterGPUs serves GPUs for one test (#2209 round 8).
func withClusterGPUs(t *testing.T, n int) {
	t.Helper()
	SetClusterGPUs(func() (int, string) { return n, "1 × NVIDIA L4" })
	t.Cleanup(func() { SetClusterGPUs(nil) })
}

func gpuService(accel string, limits map[string]string, idle bool) *runpb.Service {
	s := svc("gpu", &runpb.Container{Image: "gcr.io/p/llm:v1", Resources: &runpb.ResourceRequirements{Limits: limits, CpuIdle: idle}})
	if accel != "" {
		s.Template.NodeSelector = &runpb.NodeSelector{Accelerator: accel}
	}
	return s
}

func codeAndMessage(err error) (codes.Code, string) {
	if err == nil {
		return codes.OK, ""
	}
	return status.Code(err), err.Error()
}

// TestRunServiceGPU2209: a GPU service renders the nvidia.com/gpu limit
// onto its Knative container on a GPU cluster, and is refused as before on
// one without.
func TestRunServiceGPU2209(t *testing.T) {
	limits := map[string]string{"cpu": "4", "memory": "16Gi", "nvidia.com/gpu": "1"}
	if _, err := ToKnative(gpuService("nvidia-l4", limits, false), "cloudburrow", "test", nil); status.Code(err) != codes.Unimplemented ||
		!strings.Contains(err.Error(), "nodeSelector: this instance's cluster has no NVIDIA GPU") {
		t.Fatalf("no GPUs: %v", err)
	}
	withClusterGPUs(t, 1)
	m, err := ToKnative(gpuService("nvidia-l4", limits, false), "cloudburrow", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m, `nvidia.com/gpu: "1"`) || !strings.Contains(m, `memory: "16Gi"`) ||
		!strings.Contains(m, "requests:\n              cpu: \"10m\"\n              memory: \"256Mi\"") {
		t.Errorf("manifest has no GPU limit:\n%s", m)
	}
	if strings.Contains(m, "\n      nodeSelector") || strings.Contains(m, "        nodeSelector:") {
		t.Errorf("the node selector reached the pod (the cluster has one node):\n%s", m)
	}
	// The type and the zonal redundancy setting read back.
	in := gpuService("nvidia-l4", limits, false)
	off := true
	in.Template.GpuZonalRedundancyDisabled = &off
	k := ksvc{}
	k.Spec.Template.Metadata.Annotations = map[string]string{annPodConfig: podConfigAnnotation(in.Template)}
	back := &runpb.RevisionTemplate{}
	readPodConfig(k.Spec.Template.Metadata.Annotations, back)
	if back.GetNodeSelector().GetAccelerator() != "nvidia-l4" || !back.GetGpuZonalRedundancyDisabled() {
		t.Errorf("read back = %v", back)
	}
}

// TestRunGPURules2209: Cloud Run's GPU page's rules, each refused
// INVALID_ARGUMENT naming what is wrong.
func TestRunGPURules2209(t *testing.T) {
	withClusterGPUs(t, 1)
	ok := map[string]string{"cpu": "4", "memory": "16Gi", "nvidia.com/gpu": "1"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range ok {
			m[a] = b
		}
		if v == "" {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	for _, tc := range []struct {
		name   string
		accel  string
		limits map[string]string
		idle   bool
		want   string
	}{
		{"unknown type", "nvidia-a100", ok, false, `"nvidia-a100" is not a Cloud Run GPU type`},
		{"no GPU limit", "nvidia-l4", with("nvidia.com/gpu", ""), false, "needs a container with resources.limits nvidia.com/gpu"},
		{"two GPUs", "nvidia-l4", with("nvidia.com/gpu", "2"), false, "Cloud Run gives an instance one GPU"},
		{"3 CPU on an L4", "nvidia-l4", with("cpu", "3"), false, "needs at least 4 CPU on its container; the container has 3"},
		{"default CPU", "nvidia-l4", with("cpu", ""), false, "needs at least 4 CPU"},
		{"8Gi on an L4", "nvidia-l4", with("memory", "8Gi"), false, "needs at least 16Gi of memory on its container; the container has 8Gi"},
		{"RTX PRO 6000 needs 20 CPU", "nvidia-rtx-pro-6000", ok, false, "a nvidia-rtx-pro-6000 GPU needs at least 20 CPU"},
		{"CPU during requests only", "nvidia-l4", ok, true, "a GPU needs CPU always allocated"},
		{"a GPU limit without a type", "", ok, false, "nvidia.com/gpu needs template.nodeSelector.accelerator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ToKnative(gpuService(tc.accel, tc.limits, tc.idle), "cloudburrow", "test", nil)
			if c, msg := codeAndMessage(err); c != codes.InvalidArgument || !strings.Contains(msg, tc.want) {
				t.Errorf("ToKnative = %v; want INVALID_ARGUMENT with %q", err, tc.want)
			}
		})
	}
	big := map[string]string{"cpu": "20000m", "memory": "80Gi", "nvidia.com/gpu": "1"}
	if _, err := ToKnative(gpuService("nvidia-rtx-pro-6000", big, false), "cloudburrow", "test", nil); err != nil {
		t.Errorf("an RTX PRO 6000 service with 20 CPU and 80Gi: %v", err)
	}
	two := svc("two", &runpb.Container{Name: "a", Image: "gcr.io/p/a:v1", Resources: &runpb.ResourceRequirements{Limits: ok}})
	two.Template.Containers = append(two.Template.Containers,
		&runpb.Container{Name: "b", Image: "gcr.io/p/b:v1", Resources: &runpb.ResourceRequirements{Limits: ok}})
	two.Template.NodeSelector = &runpb.NodeSelector{Accelerator: "nvidia-l4"}
	if c, msg := codeAndMessage(Unsupported(two)); c != codes.InvalidArgument || !strings.Contains(msg, "one container of template only") {
		t.Errorf("two GPU containers = %v", msg)
	}
}

// Jobs and worker pools take a GPU too, and their zonal redundancy
// setting, on a GPU cluster; a job's CPU is always allocated.
func TestRunJobAndWorkerPoolGPU2209(t *testing.T) {
	limits := map[string]string{"cpu": "4", "memory": "16Gi", "nvidia.com/gpu": "1"}
	off := true
	job := &runpb.Job{Template: &runpb.ExecutionTemplate{Template: &runpb.TaskTemplate{
		Containers:   []*runpb.Container{{Image: "gcr.io/p/train:v1", Resources: &runpb.ResourceRequirements{Limits: limits, CpuIdle: true}}},
		NodeSelector: &runpb.NodeSelector{Accelerator: "nvidia-l4"}, GpuZonalRedundancyDisabled: &off}}}
	wp := &runpb.WorkerPool{Template: &runpb.WorkerPoolRevisionTemplate{
		Containers:   []*runpb.Container{{Image: "gcr.io/p/worker:v1", Resources: &runpb.ResourceRequirements{Limits: limits}}},
		NodeSelector: &runpb.NodeSelector{Accelerator: "nvidia-l4"}, GpuZonalRedundancyDisabled: &off}}
	if err := unsupportedJob(job); status.Code(err) != codes.Unimplemented {
		t.Errorf("job without GPUs = %v", err)
	}
	if err := unsupportedWorkerPool(wp); status.Code(err) != codes.Unimplemented {
		t.Errorf("worker pool without GPUs = %v", err)
	}
	withClusterGPUs(t, 1)
	if err := unsupportedJob(job); err != nil {
		t.Errorf("job on a GPU cluster = %v", err)
	}
	if err := unsupportedWorkerPool(wp); err != nil {
		t.Errorf("worker pool on a GPU cluster = %v", err)
	}
	wp.Template.Containers[0].Resources.Limits = map[string]string{"cpu": "2", "memory": "16Gi", "nvidia.com/gpu": "1"}
	if err := unsupportedWorkerPool(wp); status.Code(err) != codes.InvalidArgument {
		t.Errorf("worker pool with 2 CPU = %v", err)
	}
}

// gcloud's v1 deploy of a GPU service (`--gpu 1 --gpu-type nvidia-l4
// --no-cpu-throttling`): the nodeSelector and the annotations map onto v2,
// and read back.
func TestRunV1GPUService2209(t *testing.T) {
	withClusterGPUs(t, 1)
	in := &runv1.Service{Metadata: &runv1.ObjectMeta{Name: "llm", Namespace: "p"}, Spec: &runv1.ServiceSpec{Template: &runv1.RevisionTemplate{
		Metadata: &runv1.ObjectMeta{Annotations: map[string]string{"run.googleapis.com/cpu-throttling": "false",
			"run.googleapis.com/gpu-zonal-redundancy-disabled": "true", "autoscaling.knative.dev/maxScale": "1"}},
		Spec: &runv1.RevisionSpec{NodeSelector: map[string]string{"run.googleapis.com/accelerator": "nvidia-l4"},
			Containers: []*runv1.Container{{Image: "gcr.io/p/llm:v1", Resources: &runv1.ResourceRequirements{
				Limits: map[string]string{"cpu": "4", "memory": "16Gi", "nvidia.com/gpu": "1"}}}}}}}}
	s, err := fromV1Service(in, "projects/p/locations/us-central1/services/llm")
	if err != nil {
		t.Fatal(err)
	}
	if s.GetTemplate().GetNodeSelector().GetAccelerator() != "nvidia-l4" || s.GetTemplate().GetGpuZonalRedundancyDisabled() != true ||
		s.GetTemplate().GetContainers()[0].GetResources().GetCpuIdle() {
		t.Fatalf("v2 = %v", s.GetTemplate())
	}
	if err := Unsupported(s); err != nil {
		t.Fatal(err)
	}
	back := toV1Template(s)
	if back.Spec.NodeSelector["run.googleapis.com/accelerator"] != "nvidia-l4" ||
		back.Metadata.Annotations["run.googleapis.com/cpu-throttling"] != "false" ||
		back.Metadata.Annotations["run.googleapis.com/gpu-zonal-redundancy-disabled"] != "true" {
		t.Errorf("v1 read back = %+v %+v", back.Metadata.Annotations, back.Spec.NodeSelector)
	}
	in.Spec.Template.Spec.NodeSelector = map[string]string{"cloud.google.com/gke-nodepool": "x"}
	if _, err := fromV1Service(in, "projects/p/locations/us-central1/services/llm"); status.Code(err) != codes.Unimplemented {
		t.Errorf("another node selector key = %v", err)
	}
}

func TestParseMemory2209(t *testing.T) {
	for in, want := range map[string]int64{"16Gi": 16 << 30, "512Mi": 512 << 20, "1G": 1e9, "2048": 2048, "1.5Gi": 3 << 29} {
		if got, err := parseMemory(in); err != nil || got != want {
			t.Errorf("parseMemory(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := parseMemory("lots"); err == nil {
		t.Error("parseMemory(lots) succeeded")
	}
}
