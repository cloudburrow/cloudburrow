package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"google.golang.org/grpc/codes"
)

// fakeImageLoader records each load and fails those its err names.
type fakeImageLoader struct {
	mu    sync.Mutex
	loads []string
	err   map[string]error // by source
}

func (f *fakeImageLoader) LoadImage(_ context.Context, source, local string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads = append(f.loads, source+" -> "+local)
	return f.err[source]
}

func service3297(images ...string) *runpb.Service {
	svc := &runpb.Service{Template: &runpb.RevisionTemplate{}}
	for _, im := range images {
		svc.Template.Containers = append(svc.Template.Containers, &runpb.Container{Image: im})
	}
	return svc
}

// Which containers' images run from the nodes' own store, as the caller
// named them and as the workload runs them.
func TestLocalImagesOf3297(t *testing.T) {
	t.Parallel()
	got := localImagesOf(service3297("myapp:v1", "gcr.io/p/app:v1", "dev.local/other:v2", "myapp:v1",
		"us-central1-docker.pkg.dev/p/r/app:v1", "ko.local/k@sha256:"+strings.Repeat("a", 64)).GetTemplate().GetContainers())
	want := [][2]string{
		{"myapp:v1", "dev.local/myapp:v1"},
		{"dev.local/other:v2", "dev.local/other:v2"},
		{"ko.local/k@sha256:" + strings.Repeat("a", 64), "ko.local/k@sha256:" + strings.Repeat("a", 64)},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("localImagesOf = %v, want %v", got, want)
	}
}

// The issue's repro (#3297): a service created over REST with a bare local
// image has the image loaded into the nodes, as dev.local/name:tag, before
// its Knative Service is applied.
func TestCreateServiceLoadsLocalImage3297(t *testing.T) {
	ctx := context.Background()
	store := &ksvcStore{applied: map[string]string{}}
	loader := &fakeImageLoader{}
	s := NewServer(&Knative{Kube: k8s.NewWith(store, "k", "", "default")}, "inst", time.Second).WithImageLoader(loader)
	const parent = "projects/demo-local/locations/us-central1"
	op, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "hello",
		Service: service3297("myapp:v1", "gcr.io/p/sidecar:v1")})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	if op.GetError() != nil {
		t.Fatalf("operation failed: %v", op.GetError())
	}
	if want := []string{"myapp:v1 -> dev.local/myapp:v1"}; fmt.Sprint(loader.loads) != fmt.Sprint(want) {
		t.Errorf("loads = %v, want %v (a registry's image is pulled, not loaded)", loader.loads, want)
	}
	if len(store.applied) != 1 {
		t.Errorf("Knative Services applied = %d, want 1", len(store.applied))
	}
	// validate_only loads nothing.
	loader.loads = nil
	if _, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "dry",
		Service: service3297("myapp:v1"), ValidateOnly: true}); err != nil {
		t.Fatalf("CreateService validate_only: %v", err)
	}
	if len(loader.loads) != 0 {
		t.Errorf("validate_only loaded %v", loader.loads)
	}
}

// An image that cannot be loaded fails the operation with Cloud Run's
// "Image '...' not found", or the architecture and its --platform fix,
// instead of a revision that waits in ErrImageNeverPull for ever; nothing
// is applied.
func TestCreateServiceImageLoadFailure3297(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{"missing", fmt.Errorf("%w: myapp:v1: No such image", images.ErrNotPresent), []string{"Image 'myapp:v1' not found", "dev.local/myapp:v1"}},
		{"arch", fmt.Errorf("%w: image myapp:v1 is amd64 but the cluster nodes are arm64; rebuild with --platform linux/arm64", images.ErrArchMismatch),
			[]string{"Image 'myapp:v1'", "--platform linux/arm64"}},
		{"other", errors.New("kind: exit status 1"), []string{"Image 'myapp:v1' could not be loaded", "kind: exit status 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &ksvcStore{applied: map[string]string{}}
			loader := &fakeImageLoader{err: map[string]error{"myapp:v1": tc.err}}
			s := NewServer(&Knative{Kube: k8s.NewWith(store, "k", "", "default")}, "inst", time.Second).WithImageLoader(loader)
			op, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: "projects/proj-3297/locations/us-central1", ServiceId: "hello",
				Service: service3297("myapp:v1")})
			if err != nil {
				t.Fatalf("CreateService: %v, want a failed operation", err)
			}
			if !op.GetDone() || op.GetError() == nil {
				t.Fatalf("operation = %v, want done with an error", op)
			}
			if c := codes.Code(op.GetError().GetCode()); c != codes.FailedPrecondition {
				t.Errorf("code = %v, want FailedPrecondition", c)
			}
			for _, w := range tc.want {
				if !strings.Contains(op.GetError().GetMessage(), w) {
					t.Errorf("message %q lacks %q", op.GetError().GetMessage(), w)
				}
			}
			if len(store.applied) != 0 {
				t.Errorf("a service was applied though its image was not loaded")
			}
			// The operation reads back failed, as a poller sees it.
			got, err := s.toProtoOperation(op.GetName())
			if err != nil || got.GetError() == nil {
				t.Errorf("GetOperation = %v, %v; want the failure", got, err)
			}
			// v1's synchronous write refuses with the same error.
			if e := failedAtOnce(op); e == nil || !strings.Contains(e.Error(), tc.want[0]) {
				t.Errorf("failedAtOnce = %v", e)
			}
		})
	}
}

// An update loads the new revision's image too; one that cannot be loaded
// fails the update's operation and leaves the service as it was.
func TestUpdateServiceLoadsLocalImage3297(t *testing.T) {
	ctx := context.Background()
	store := &ksvcStore{applied: map[string]string{}}
	loader := &fakeImageLoader{err: map[string]error{"broken:v3": fmt.Errorf("%w: broken:v3", images.ErrNotPresent)}}
	s := NewServer(&Knative{Kube: k8s.NewWith(store, "k", "", "default")}, "inst", time.Second).WithImageLoader(loader)
	const parent = "projects/proj-3297/locations/us-central1"
	if _, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "hello",
		Service: service3297("myapp:v1")}); err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	upd := service3297("myapp:v2")
	upd.Name = parent + "/services/hello"
	if _, err := s.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: upd}); err != nil {
		t.Fatalf("UpdateService: %v", err)
	}
	if want := "myapp:v2 -> dev.local/myapp:v2"; loader.loads[len(loader.loads)-1] != want {
		t.Errorf("loads = %v, want the last %q", loader.loads, want)
	}
	before := fmt.Sprint(store.applied)
	bad := service3297("broken:v3")
	bad.Name = parent + "/services/hello"
	op, err := s.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: bad})
	if err != nil {
		t.Fatalf("UpdateService: %v", err)
	}
	if op.GetError() == nil || !strings.Contains(op.GetError().GetMessage(), "Image 'broken:v3' not found") {
		t.Errorf("operation = %v, want Image 'broken:v3' not found", op)
	}
	if fmt.Sprint(store.applied) != before {
		t.Errorf("the failed update changed the service")
	}
}

// RunJob loads the tasks' local image before the execution's batch Job
// exists, and refuses an image that cannot be loaded with its reason.
func TestRunJobLoadsLocalImage3297(t *testing.T) {
	ctx := context.Background()
	f := newFakeKube()
	loader := &fakeImageLoader{}
	s := NewServer(&Knative{Kube: k8s.NewWith(f, "k", "", "default")}, "inst", 5*time.Second).WithImageLoader(loader)
	jobs := s.Jobs()
	job := sampleJob()
	job.Template.Template.Containers[0].Image = "migrate:v1"
	job.Template.Template.Containers[0].Env = nil
	op, err := jobs.CreateJob(ctx, &runpb.CreateJobRequest{Parent: jobParent, JobId: "nightly", Job: job})
	if err != nil || op.GetError() != nil {
		t.Fatalf("CreateJob: %v %v", err, op.GetError())
	}
	name := jobParent + "/jobs/nightly"
	if _, err := jobs.RunJob(ctx, &runpb.RunJobRequest{Name: name}); err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if want := []string{"migrate:v1 -> dev.local/migrate:v1"}; fmt.Sprint(loader.loads) != fmt.Sprint(want) {
		t.Errorf("loads = %v, want %v", loader.loads, want)
	}
	executions := len(f.jobs)
	loader.err = map[string]error{"migrate:v1": fmt.Errorf("%w: migrate:v1", images.ErrNotPresent)}
	_, err = jobs.RunJob(ctx, &runpb.RunJobRequest{Name: name})
	if err == nil || !strings.Contains(err.Error(), "Image 'migrate:v1' not found") {
		t.Errorf("RunJob = %v, want Image 'migrate:v1' not found", err)
	}
	if len(f.jobs) != executions {
		t.Errorf("an execution was created though its image was not loaded")
	}
}
