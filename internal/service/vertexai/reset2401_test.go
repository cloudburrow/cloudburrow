package vertexai

import (
	"context"
	"path/filepath"
	"testing"

	aiplatformpb "cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	nbpb "cloud.google.com/go/notebooks/apiv2/notebookspb"
)

// TestResetProjectRemovesWorkloads (#2401): a project's reset removes its
// endpoints' deployed model workloads, its Workbench instances' runtimes
// and disks and its Colab Enterprise runtimes, and leaves another
// project's; there was no Agent Platform reset at all.
func TestResetProjectRemovesWorkloads(t *testing.T) {
	ctx := context.Background()
	s := NewServer(nil)
	run := &fakeRunner{}
	s.SetRegistry(filepath.Join(t.TempDir(), "registry.json"), run, &fakeArtifacts{})
	host := outputsHost{newFakeHost()}
	s.SetNotebookRuntimes(host, "")
	s.SetWorkbench(host, "")
	r, nb, wb := s.registry(), s.notebooks(), s.workbench()
	for _, p := range []string{"p", "q"} {
		loc := "projects/" + p + "/locations/us-central1"
		wl := "aip-dm-" + p
		if _, err := run.Run(ctx, p, ContainerRun{ID: wl}); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		r.endpoints[key3(p, "us-central1", "1")] = &regEndpoint{Project: p, Location: "us-central1", ID: "1",
			Endpoint: &aiplatformpb.Endpoint{Name: loc + "/endpoints/1"}, Serving: map[string]*serving{"d": {Workload: wl}}}
		r.mu.Unlock()
		rt, tmpl := loc+"/notebookRuntimes/rt", loc+"/notebookRuntimeTemplates/t"
		nb.mu.Lock()
		nb.runtimes[rt] = &runtimeEntry{RT: &aiplatformpb.NotebookRuntime{Name: rt}, Running: true}
		nb.templates[tmpl] = &aiplatformpb.NotebookRuntimeTemplate{Name: tmpl}
		nb.mu.Unlock()
		host.Start(runtimeKey(rt), p, NotebookRuntimeOptions{})
		in := "projects/" + p + "/locations/us-central1-a/instances/wb"
		wb.mu.Lock()
		wb.instances[in] = &workbenchEntry{I: &nbpb.Instance{Name: in, Id: "id-" + p}, Running: true}
		wb.mu.Unlock()
		host.Start(workbenchKey(in), p, NotebookRuntimeOptions{})
	}

	if err := s.ResetProject(ctx, "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	run.mu.Lock()
	_, pRuns := run.runs["aip-dm-p"]
	_, qRuns := run.runs["aip-dm-q"]
	run.mu.Unlock()
	if pRuns || !qRuns {
		t.Errorf("deployed model workloads after p's reset: p's %v, q's %v; want q's only", pRuns, qRuns)
	}
	for _, p := range []string{"p", "q"} {
		loc := "projects/" + p + "/locations/us-central1"
		rtState, _ := host.State(runtimeKey(loc + "/notebookRuntimes/rt"))
		wbState, _ := host.State(workbenchKey("projects/" + p + "/locations/us-central1-a/instances/wb"))
		want := "CONNECTED"
		if p == "p" {
			want = "DISCONNECTED"
		}
		if rtState != want || wbState != want {
			t.Errorf("project %s: runtime %s, Workbench instance %s; want %s", p, rtState, wbState, want)
		}
	}
	host.mu.Lock()
	ran := append([]string(nil), host.ran...)
	host.mu.Unlock()
	if len(ran) != 1 || ran[0] != "delete-disk cb-workbench-id-p" {
		t.Errorf("disks deleted = %v, want p's Workbench instance's", ran)
	}
	r.mu.Lock()
	_, pEp := r.endpoints[key3("p", "us-central1", "1")]
	_, qEp := r.endpoints[key3("q", "us-central1", "1")]
	r.mu.Unlock()
	nb.mu.Lock()
	nRT, nTmpl := len(nb.runtimes), len(nb.templates)
	nb.mu.Unlock()
	if pEp || !qEp || nRT != 1 || nTmpl != 1 {
		t.Errorf("records after p's reset: p endpoint %v, q endpoint %v, %d runtimes, %d templates", pEp, qEp, nRT, nTmpl)
	}
}
