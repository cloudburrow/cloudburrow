package alloydb

import (
	"context"
	"slices"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// namedEngine is fakeEngine whose servers answer each at its own name, so
// a test sees which node a connection is handed to.
type namedEngine struct{ *fakeEngine }

func (e namedEngine) Addr(server string) string {
	if e.fakeEngine.Addr(server) == "" {
		return ""
	}
	return server
}

func (e *fakeEngine) runningServers(prefix string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for k := range e.running {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func TestReadPoolNodes2277(t *testing.T) {
	f := newFixture(t, Options{})
	ctx := context.Background()
	f.cluster(t, false)
	f.primary(t)
	f.s.opts.Engine = namedEngine{f.eng}
	name := cluster + "/instances/pool"
	op, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "pool",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 3}}})
	wait(t, f.s, op, err)
	base := ServerOf(name)
	want := []string{base, base + "-1", base + "-2"}
	if got := f.eng.runningServers(base); !slices.Equal(got, want) {
		t.Fatalf("servers = %v, want %v", got, want)
	}
	for _, srv := range want {
		f.eng.mu.Lock()
		spec := f.eng.running[srv]
		f.eng.mu.Unlock()
		if spec.ReplicaOf != ServerOf(cluster+"/instances/primary") {
			t.Fatalf("%s replicates %q", srv, spec.ReplicaOf)
		}
	}
	in, _ := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if ids := NodeIDs(in); len(ids) != 3 || ids[0] == ids[1] {
		t.Fatalf("node IDs = %v", ids)
	}
	if mi := f.s.MetricInstances("p1"); len(mi) != 2 || !slices.Equal(mi[0].Servers, want) || len(mi[0].NodeIDs) != 3 {
		t.Fatalf("metric instances = %+v", mi)
	}

	// The instance's address hands connections to each node in turn.
	seen := map[string]int{}
	for i := 0; i < 6; i++ {
		a, err := f.s.serverAddr(in, false, false)
		if err != nil {
			t.Fatal(err)
		}
		seen[a]++
	}
	for _, srv := range want {
		if seen[srv] != 2 {
			t.Fatalf("connections by node = %v", seen)
		}
	}
	// A node that does not serve is passed over.
	_ = f.eng.Stop(ctx, base+"-1")
	for i := 0; i < 4; i++ {
		if a, _ := f.s.serverAddr(in, false, false); a == base+"-1" {
			t.Fatal("a stopped node was handed a connection")
		}
	}
	_ = f.eng.Start(ctx, ServerSpec{Server: base + "-1"})

	// Restarting one node restarts its server alone.
	f.eng.mu.Lock()
	f.eng.calls = nil
	f.eng.mu.Unlock()
	op, err = f.s.RestartInstance(ctx, &alloydbpb.RestartInstanceRequest{Name: name, NodeIds: []string{in.GetNodes()[2].GetId()}})
	wait(t, f.s, op, err)
	f.eng.mu.Lock()
	calls := slices.Clone(f.eng.calls)
	f.eng.mu.Unlock()
	if !slices.Equal(calls, []string{"restart " + base + "-2"}) {
		t.Fatalf("restart calls = %v", calls)
	}

	update := func(n int32) error {
		op, err := f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name,
			ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: n}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"read_pool_config.node_count"}}})
		if err != nil {
			return err
		}
		wait(t, f.s, op, err)
		return nil
	}
	// Scaling up starts the added nodes' servers and keeps the others.
	f.eng.mu.Lock()
	f.eng.calls = nil
	f.eng.mu.Unlock()
	if err := update(5); err != nil {
		t.Fatal(err)
	}
	f.eng.mu.Lock()
	calls = slices.Clone(f.eng.calls)
	f.eng.mu.Unlock()
	if !slices.Equal(calls, []string{"start " + base + "-3", "start " + base + "-4"}) {
		t.Fatalf("scale-up calls = %v", calls)
	}
	in, _ = f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if in.GetState() != alloydbpb.Instance_READY || in.GetReconciling() || len(in.GetNodes()) != 5 {
		t.Fatalf("after scale-up: %v", in)
	}
	// Scaling down removes the last nodes' servers.
	if err := update(2); err != nil {
		t.Fatal(err)
	}
	if got := f.eng.runningServers(base); !slices.Equal(got, want[:2]) {
		t.Fatalf("after scale-down servers = %v", got)
	}
	if got := f.s.Servers(); len(got) != 3 || !slices.Contains(got, base+"-1") {
		t.Fatalf("Servers() = %v", got)
	}

	// A cluster's read pools have at most 20 nodes between them.
	if err := update(21); code(err) != codes.InvalidArgument {
		t.Fatalf("21 nodes: %v", err)
	}
	if err := update(20); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "pool2",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1}}}); code(err) != codes.InvalidArgument {
		t.Fatalf("a 21st node in the cluster: %v", err)
	}
	if err := update(2); err != nil {
		t.Fatal(err)
	}

	// Stopping stops every node; deleting removes every node's server.
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name,
		ActivationPolicy: alloydbpb.Instance_NEVER}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"activation_policy"}}})
	wait(t, f.s, op, err)
	if got := f.eng.runningServers(base); len(got) != 0 {
		t.Fatalf("stopped pool still runs %v", got)
	}
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name,
		ActivationPolicy: alloydbpb.Instance_ALWAYS}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"activation_policy"}}})
	wait(t, f.s, op, err)
	if got := f.eng.runningServers(base); !slices.Equal(got, want[:2]) {
		t.Fatalf("started pool runs %v", got)
	}
	op, err = f.s.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: name})
	wait(t, f.s, op, err)
	if got := f.eng.runningServers(base); len(got) != 0 {
		t.Fatalf("deleted pool still runs %v", got)
	}
	if !f.eng.called("remove " + base + "-1") {
		t.Fatal("node 1's server was not removed")
	}
}
