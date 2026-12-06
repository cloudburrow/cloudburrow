package vertexai

import (
	"context"
	"sync"
	"testing"
	"time"

	aiplatformpb "cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	documentaipb "cloud.google.com/go/documentai/apiv1/documentaipb"
	speechpb "cloud.google.com/go/speech/apiv2/speechpb"
	"google.golang.org/grpc/codes"
)

// liveRunner is fakePipelineRunner whose containers run until their
// context ends, counted by the job they belong to.
type liveRunner struct {
	*fakePipelineRunner
	mu   sync.Mutex
	live map[string]int
}

func (r *liveRunner) RunContainer(ctx context.Context, c PipelineContainer) error {
	r.mu.Lock()
	r.live[c.Key]++
	r.mu.Unlock()
	<-ctx.Done()
	r.mu.Lock()
	r.live[c.Key]--
	r.mu.Unlock()
	return ctx.Err()
}

func (r *liveRunner) running() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, v := range r.live {
		n += v
	}
	return n
}

// TestResetProjectRemovesJobsAndData (#2405): a project's reset stops its
// running custom jobs' containers before it returns and deletes the jobs,
// datasets, Vector Search indexes and index endpoints, Document AI
// processors and Speech-to-Text recognizers; another project's stay. The
// reset left them all, the jobs' containers running.
func TestResetProjectRemovesJobsAndData(t *testing.T) {
	ctx := context.Background()
	s, base := newPipelineServer(t)
	r := &liveRunner{fakePipelineRunner: base, live: map[string]int{}}
	s.SetPipelineRunner(r)
	j := &jobService{s: s}
	jobs := map[string]string{}
	for _, p := range []string{"p", "q"} {
		parent := "projects/" + p + "/locations/us-central1"
		job, err := j.CreateCustomJob(ctx, &aiplatformpb.CreateCustomJobRequest{Parent: parent, CustomJob: &aiplatformpb.CustomJob{DisplayName: "train",
			JobSpec: &aiplatformpb.CustomJobSpec{WorkerPoolSpecs: []*aiplatformpb.WorkerPoolSpec{containerPool("sleep")}}}})
		if err != nil {
			t.Fatal(err)
		}
		jobs[p] = job.GetName()
	}
	for i := 0; r.running() < 2; i++ {
		if i > 500 {
			t.Fatalf("the jobs' containers did not start: %d running", r.running())
		}
		time.Sleep(10 * time.Millisecond)
	}
	nb, vs := s.notebooks(), s.vectors()
	for _, p := range []string{"p", "q"} {
		loc := "projects/" + p + "/locations/us-central1"
		nb.mu.Lock()
		nb.dsets().datasets[loc+"/datasets/1"] = &aiplatformpb.Dataset{Name: loc + "/datasets/1"}
		nb.mu.Unlock()
		vs.mu.Lock()
		vs.indexes[loc+"/indexes/1"] = &vsIndex{ix: &aiplatformpb.Index{Name: loc + "/indexes/1"}, points: map[string]*vsPoint{}}
		vs.endpoints[loc+"/indexEndpoints/1"] = &aiplatformpb.IndexEndpoint{Name: loc + "/indexEndpoints/1"}
		vs.mu.Unlock()
		s.mu.Lock()
		s.docAI().processors[loc+"/processors/1"] = &documentaipb.Processor{Name: loc + "/processors/1"}
		s.speechRecognizers().recognizers[loc+"/recognizers/r"] = &speechpb.Recognizer{Name: loc + "/recognizers/r"}
		s.mu.Unlock()
	}

	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.ResetProject(rctx, "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	if n := r.running(); n != 1 {
		t.Errorf("%d job containers running after p's reset, want q's one", n)
	}
	if _, err := j.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: jobs["p"]}); codeOf(err) != codes.NotFound {
		t.Errorf("p's custom job after its reset: %v, want NOT_FOUND", err)
	}
	if got, err := j.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: jobs["q"]}); err != nil || !jobRunning(got.GetState()) {
		t.Errorf("q's custom job after p's reset: %v %v", got.GetState(), err)
	}
	for _, p := range []string{"p", "q"} {
		loc := "projects/" + p + "/locations/us-central1"
		nb.mu.Lock()
		_, ds := nb.dsets().datasets[loc+"/datasets/1"]
		nb.mu.Unlock()
		vs.mu.Lock()
		_, ix := vs.indexes[loc+"/indexes/1"]
		_, ie := vs.endpoints[loc+"/indexEndpoints/1"]
		vs.mu.Unlock()
		s.mu.Lock()
		_, pr := s.docAI().processors[loc+"/processors/1"]
		_, rec := s.speechRecognizers().recognizers[loc+"/recognizers/r"]
		s.mu.Unlock()
		want := p == "q"
		if ds != want || ix != want || ie != want || pr != want || rec != want {
			t.Errorf("project %s after p's reset: dataset %v, index %v, index endpoint %v, processor %v, recognizer %v; want %v",
				p, ds, ix, ie, pr, rec, want)
		}
	}
	vs.mu.Lock()
	reset := vs.resetSince("p", 0) && !vs.resetSince("q", 0)
	vs.mu.Unlock()
	if !reset {
		t.Errorf("an index of p being created would be added after the reset")
	}
	if _, err := j.CancelCustomJob(ctx, &aiplatformpb.CancelCustomJobRequest{Name: jobs["q"]}); err != nil {
		t.Fatal(err)
	}
	_ = waitCustom(t, j, jobs["q"])
}
