package run

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/lro"
)

// The revision's failure as compat part run 22/31 of main run 50936363148
// saw it: the scheduler's refusal of the first pod while the NFS volume's
// claim was not bound yet (#3356).
const unboundClaimFailure = `Revision "console-nfs-8503ea72-00001" failed with message: ` +
	`0/1 nodes are available: pod has unbound immediate PersistentVolumeClaims. not found.`

func TestUnboundClaim3356(t *testing.T) {
	t.Parallel()
	for msg, want := range map[string]bool{
		unboundClaimFailure: true,
		`0/1 nodes are available: pod has unbound immediate PersistentVolumeClaims. preemption: 0/1 nodes are available: 1 Preemption is not helpful for scheduling.`: true,
		// Other scheduling failures are the revision's own.
		`0/1 nodes are available: 1 Insufficient memory. preemption: 0/1 nodes are available: 1 No preemption victims found for incoming pod.`: false,
		`Revision "s-00001" failed with message: Container failed with: exit status 1.`:                                                        false,
		"": false,
	} {
		if got := unboundClaim(msg); got != want {
			t.Errorf("unboundClaim(%q) = %v, want %v", msg, got, want)
		}
	}
}

// A revision Knative failed on the unbound claim is not the deployment's
// failure: once the claim binds the pod runs, Knative marks the revision
// ready, and the operation succeeds.
func TestAwaitReadyWaitsOutAnUnboundClaim3356(t *testing.T) {
	ready := `{"metadata":{"name":"s","generation":1},"status":{"observedGeneration":1,` +
		`"latestReadyRevisionName":"s-00001","latestCreatedRevisionName":"s-00001","conditions":[{"type":"Ready","status":"True"}]}}`
	op := awaitOp(t, []string{failedKsvc(unboundClaimFailure), failedKsvc(unboundClaimFailure), ready}, 30*time.Second)
	if op.Error != nil || op.State != lro.StateSucceeded {
		t.Fatalf("operation = %v, %v; want the deployment to succeed once the claim binds", op.State, op.Error)
	}
}

// A claim that never binds fails the deployment at the bound, with the
// scheduler's reason rather than a bare "did not become ready".
func TestAwaitReadyReportsAClaimThatNeverBinds3356(t *testing.T) {
	op := awaitOp(t, []string{failedKsvc(unboundClaimFailure)}, 1500*time.Millisecond)
	if op.Error == nil || !strings.Contains(op.Error.Error(), "unbound immediate PersistentVolumeClaims") {
		t.Fatalf("operation error = %v, want the unbound claim", op.Error)
	}
}

// lateBind is a cluster whose PersistentVolume controller binds each claim
// only on the bindAfter'th read of its phase. It wraps a ksvcStore, which
// takes the Knative Service, and records the order things happened in.
type lateBind struct {
	store     *ksvcStore
	bindAfter int

	mu     sync.Mutex
	claims string         // the claims-only manifest applied
	reads  map[string]int // phase reads, by claim
	events []string
}

func (f *lateBind) Run(ctx context.Context, stdin string, args ...string) (string, error) {
	a := args[4:] // --kubeconfig k -n ns
	f.mu.Lock()
	switch {
	case a[0] == "apply" && strings.Contains(stdin, "kind: PersistentVolumeClaim") && !strings.Contains(stdin, "serving.knative.dev"):
		f.claims = stdin
		f.events = append(f.events, "claims")
		f.mu.Unlock()
		return "", nil
	case a[0] == "get" && a[1] == resPVC:
		if !strings.Contains(f.claims, "name: "+a[2]+"\n") {
			f.mu.Unlock()
			return "", errors.New("Error from server (NotFound): persistentvolumeclaims \"" + a[2] + "\" not found")
		}
		f.reads[a[2]]++
		phase := "Pending"
		if f.reads[a[2]] >= f.bindAfter {
			phase = "Bound"
		}
		f.events = append(f.events, a[2]+"="+phase)
		f.mu.Unlock()
		return phase, nil
	case a[0] == "apply" && strings.Contains(stdin, "serving.knative.dev"):
		f.events = append(f.events, "service")
	}
	f.mu.Unlock()
	return f.store.Run(ctx, stdin, args...)
}

func nfsService3356() *runpb.Service {
	s := service3297("gcr.io/p/app:v1")
	s.Template.Containers[0].VolumeMounts = []*runpb.VolumeMount{{Name: "share", MountPath: "/mnt/share"}, {Name: "ro", MountPath: "/mnt/ro"}}
	s.Template.Volumes = []*runpb.Volume{
		{Name: "share", VolumeType: &runpb.Volume_Nfs{Nfs: &runpb.NFSVolumeSource{Server: "10.0.0.2"}}},
		{Name: "ro", VolumeType: &runpb.Volume_Nfs{Nfs: &runpb.NFSVolumeSource{Server: "10.0.0.2", ReadOnly: true}}},
	}
	return s
}

// The issue's repro (#3356): the NFS volumes' claims bind only some time
// after they are applied. The Knative Service, whose revision's first pod
// mounts them, is applied only once both are Bound, so the scheduler never
// sees the pod with an unbound claim.
func TestCreateServiceBindsLateClaimsFirst3356(t *testing.T) {
	ctx := context.Background()
	f := &lateBind{store: &ksvcStore{applied: map[string]string{}}, bindAfter: 3, reads: map[string]int{}}
	s := NewServer(&Knative{Kube: k8s.NewWith(f, "k", "", "default")}, "inst", time.Second)
	svc := nfsService3356()
	rw, ro := nfsClaimName(svc.Template.Volumes[0].GetNfs()), nfsClaimName(svc.Template.Volumes[1].GetNfs())
	op, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: "projects/proj-3356/locations/us-central1", ServiceId: "nfs", Service: svc})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	if op.GetError() != nil {
		t.Fatalf("operation failed: %v", op.GetError())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, want := range []string{"kind: PersistentVolume\n", "name: " + rw + "\n", "name: " + ro + "\n", "volumeName: " + rw} {
		if !strings.Contains(f.claims, want) {
			t.Errorf("the claims applied first lack %q:\n%s", want, f.claims)
		}
	}
	want := []string{"claims", rw + "=Pending", rw + "=Pending", rw + "=Bound", ro + "=Pending", ro + "=Pending", ro + "=Bound", "service"}
	if strings.Join(f.events, " ") != strings.Join(want, " ") {
		t.Errorf("events = %v\nwant     %v (both claims Bound before the Knative Service)", f.events, want)
	}
}

// The same on an update: a new revision that adds an NFS volume.
func TestUpdateServiceBindsLateClaimsFirst3356(t *testing.T) {
	ctx := context.Background()
	f := &lateBind{store: &ksvcStore{applied: map[string]string{}}, bindAfter: 2, reads: map[string]int{}}
	s := NewServer(&Knative{Kube: k8s.NewWith(f, "k", "", "default")}, "inst", time.Second)
	// As on an instance: the pass after an update waits for the update's
	// hold on the volumes, which an in-request pass would deadlock on.
	s.CollectVolumesInTheBackground()
	const parent = "projects/proj-3356/locations/us-central1"
	if _, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "nfs", Service: service3297("gcr.io/p/app:v1")}); err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	svc := nfsService3356()
	svc.Name = parent + "/services/nfs"
	if _, err := s.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: svc}); err != nil {
		t.Fatalf("UpdateService: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rw, ro := nfsClaimName(svc.Template.Volumes[0].GetNfs()), nfsClaimName(svc.Template.Volumes[1].GetNfs())
	want := []string{"service", "claims", rw + "=Pending", rw + "=Bound", ro + "=Pending", ro + "=Bound", "service"}
	if strings.Join(f.events, " ") != strings.Join(want, " ") {
		t.Errorf("events = %v\nwant     %v", f.events, want)
	}
}

// A claim still Pending at claimBindTimeout does not fail the deployment
// there: the Knative Service is applied, and awaitReady waits for the
// claim with the revision.
func TestBindClaimsGivesUpQuietly3356(t *testing.T) {
	old := claimBindTimeout
	claimBindTimeout = 300 * time.Millisecond
	t.Cleanup(func() { claimBindTimeout = old })
	f := &lateBind{store: &ksvcStore{applied: map[string]string{}}, bindAfter: 1 << 30, reads: map[string]int{}}
	s := NewServer(&Knative{Kube: k8s.NewWith(f, "k", "", "default")}, "inst", time.Second)
	start := time.Now()
	if err := s.bindClaims(context.Background(), "proj-3356", "", nfsService3356().Template.Volumes); err != nil {
		t.Fatalf("bindClaims: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("bindClaims took %s past its bound", d)
	}
	// No volumes, nothing applied or read.
	f.events = nil
	if err := s.bindClaims(context.Background(), "proj-3356", "", nil); err != nil || len(f.events) != 0 {
		t.Errorf("bindClaims without volumes = %v, events %v", err, f.events)
	}
}
