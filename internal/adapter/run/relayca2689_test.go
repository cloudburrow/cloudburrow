package run

import (
	"strings"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	"sigs.k8s.io/yaml"

	"github.com/cloudburrow/cloudburrow/internal/workloadca"
)

// relayCAEnv is the CLI's environment once the relay's CA is applied.
func relayCAEnv() map[string]string {
	env := workloadca.Env(workloadca.MountPath)
	env["STORAGE_EMULATOR_HOST"] = "x"
	return env
}

// podOf decodes the pod spec of a rendered manifest's last document.
func podOf(t *testing.T, manifest string, path ...string) map[string]any {
	t.Helper()
	docs := strings.Split(manifest, "\n---\n")
	var obj map[string]any
	if err := yaml.Unmarshal([]byte(docs[len(docs)-1]), &obj); err != nil {
		t.Fatalf("%v\n%s", err, manifest)
	}
	for _, p := range path {
		obj, _ = obj[p].(map[string]any)
	}
	return obj
}

// checkRelayCA requires the pod to mount the CA's ConfigMap (optional) into
// every container, and each container to carry the trust variables unless
// it set them itself.
func checkRelayCA(t *testing.T, what string, pod map[string]any, want bool, own map[string]string) {
	t.Helper()
	vols, _ := pod["volumes"].([]any)
	found := false
	for _, v := range vols {
		m := v.(map[string]any)
		if m["name"] == workloadca.VolumeName {
			cm, _ := m["configMap"].(map[string]any)
			if cm["name"] != workloadca.ConfigMapName || cm["optional"] != true {
				t.Errorf("%s: the CA volume is %v", what, m)
			}
			found = true
		}
	}
	if found != want {
		t.Fatalf("%s: CA volume present = %v, want %v", what, found, want)
	}
	for _, c := range pod["containers"].([]any) {
		cm := c.(map[string]any)
		mounted := false
		mounts, _ := cm["volumeMounts"].([]any)
		for _, m := range mounts {
			mm := m.(map[string]any)
			if mm["name"] == workloadca.VolumeName && mm["mountPath"] == workloadca.MountPath && mm["readOnly"] == true {
				mounted = true
			}
		}
		if mounted != want {
			t.Errorf("%s: container %v mounts the CA = %v", what, cm["image"], mounted)
		}
		env := map[string]string{}
		envs, _ := cm["env"].([]any)
		for _, e := range envs {
			em := e.(map[string]any)
			v, _ := em["value"].(string)
			if _, dup := env[em["name"].(string)]; dup {
				t.Errorf("%s: %s is set twice", what, em["name"])
			}
			env[em["name"].(string)] = v
		}
		for k, v := range workloadca.Env(workloadca.MountPath) {
			if !want {
				if _, ok := env[k]; ok {
					t.Errorf("%s: %s set without the CA", what, k)
				}
				continue
			}
			if o, ok := own[k]; ok && cm["image"] == "example.com/app:1" {
				v = o
			}
			if env[k] != v {
				t.Errorf("%s: %s = %q, want %q", what, k, env[k], v)
			}
		}
	}
}

// Every Cloud Run render path (a service's revision, a job's execution, a
// worker pool's Deployment; Cloud Functions deploy through the service's)
// gives each container the relay's CA when the runtime's environment names
// it, beside the container's own volumes and over none of its own variables
// (#2689).
func TestRunWorkloadsTrustTheRelayCA2689(t *testing.T) {
	s := NewServer(&Knative{}, "inst", time.Second).WithEnvironment(relayCAEnv)
	own := map[string]string{"JAVA_TOOL_OPTIONS": "-Xmx1g"}
	containers := []*runpb.Container{
		{Image: "example.com/app:1", Env: []*runpb.EnvVar{{Name: "JAVA_TOOL_OPTIONS", Values: &runpb.EnvVar_Value{Value: "-Xmx1g"}}},
			VolumeMounts: []*runpb.VolumeMount{{Name: "scratch", MountPath: "/scratch"}}},
		{Image: "example.com/sidecar:1"},
	}
	vols := []*runpb.Volume{{Name: "scratch", VolumeType: &runpb.Volume_EmptyDir{EmptyDir: &runpb.EmptyDirVolumeSource{}}}}

	svc := &runpb.Service{Name: "projects/proj-1/locations/us-central1/services/web",
		Template: &runpb.RevisionTemplate{Containers: containers, Volumes: vols}}
	m, err := renderService(svc, serviceKName(svc.GetName()), "cloudburrow", "inst", nil, s.injectedFor("proj-1", ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkRelayCA(t, "service", podOf(t, m, "spec", "template", "spec"), true, own)
	if !strings.Contains(m, "- name: scratch\n") {
		t.Error("the service's own volume is gone")
	}

	job := &runpb.Job{Name: "projects/proj-1/locations/us-central1/jobs/j"}
	tt := &runpb.TaskTemplate{Containers: containers, Volumes: vols}
	m, err = renderExecution(job, "j", "j-abc", tt, 1, "cloudburrow", "inst", nil, s.injectedFor("proj-1", ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkRelayCA(t, "job", podOf(t, m, "spec", "template", "spec"), true, own)

	w := workload{kind: kindWorkerPool, id: "wp", name: "projects/proj-1/locations/us-central1/workerPools/wp"}
	m, err = s.deployment(w, podSpec{containers: containers[1:]}, 1)
	if err != nil {
		t.Fatal(err)
	}
	checkRelayCA(t, "worker pool", podOf(t, m, "spec", "template", "spec"), true, nil)

	// Before the CA is applied (or with no relay), nothing is added.
	plain := NewServer(&Knative{}, "inst", time.Second).WithEnvironment(func() map[string]string {
		return map[string]string{"STORAGE_EMULATOR_HOST": "x"}
	})
	svc.Template.Volumes, svc.Template.Containers = nil, []*runpb.Container{{Image: "example.com/app:1"}}
	m, err = renderService(svc, serviceKName(svc.GetName()), "cloudburrow", "inst", nil, plain.injectedFor("proj-1", ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkRelayCA(t, "service without the CA", podOf(t, m, "spec", "template", "spec"), false, nil)
}
