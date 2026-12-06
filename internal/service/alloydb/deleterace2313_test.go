package alloydb

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// gatedEngine is fakeEngine whose Start waits for release: an instance
// still being created.
type gatedEngine struct {
	*fakeEngine
	started chan struct{}
	release chan struct{}
}

func (e *gatedEngine) Start(ctx context.Context, spec ServerSpec) error {
	select {
	case e.started <- struct{}{}:
	default:
	}
	<-e.release
	return e.fakeEngine.Start(ctx, spec)
}

// A cluster deleted while its primary is still being created (the browser
// test's cleanup right after Create cluster, #2313) removes the primary's
// servers only once the create has ended: removed before, the create would
// start them again, and an encrypted volume would stay open under the new
// pod, which the delete then waited on (CI run 47605371460).
func TestDeleteWaitsForTheRunningCreate(t *testing.T) {
	for _, viaInstance := range []bool{false, true} {
		f := newFixture(t, Options{})
		f.cluster(t, false)
		g := &gatedEngine{fakeEngine: f.eng, started: make(chan struct{}, 1), release: make(chan struct{})}
		var once sync.Once
		release := func() { once.Do(func() { close(g.release) }) }
		// Registered after newFixture's Wait, so it runs first: a failure
		// below must not leave the create waiting forever.
		t.Cleanup(release)
		f.s.opts.Engine = g
		ctx := context.Background()
		create, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
		if err != nil {
			t.Fatal(err)
		}
		<-g.started
		if viaInstance {
			_, err = f.s.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: cluster + "/instances/primary"})
		} else {
			_, err = f.s.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: cluster, Force: true})
		}
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if f.eng.called("remove ") {
			t.Fatalf("delete (instance %v) removed the servers while the create was running: %v", viaInstance, f.eng.calls)
		}
		in, err := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: cluster + "/instances/primary"})
		if err != nil || in.GetState() != alloydbpb.Instance_DELETING {
			t.Fatalf("the instance while its delete waits = %v, %v; want DELETING", in.GetState(), err)
		}
		release()
		f.s.Wait()
		if op, _ := f.s.Operation(create.GetName()); !op.GetDone() {
			t.Fatalf("the create is not done")
		}
		f.eng.mu.Lock()
		calls := strings.Join(f.eng.calls, "; ")
		running := len(f.eng.running)
		f.eng.mu.Unlock()
		if s, r := strings.LastIndex(calls, "start "), strings.LastIndex(calls, "remove "); r < 0 || r < s || running != 0 {
			t.Fatalf("delete (instance %v): calls %q, %d servers left running; want every start before a remove, none left", viaInstance, calls, running)
		}
		if _, err := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: cluster + "/instances/primary"}); err == nil {
			t.Fatalf("delete (instance %v): the instance is still listed", viaInstance)
		}
	}
}
