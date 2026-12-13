package redisadmin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/lro"
)

// gatedNodes is a ClusterRuntime whose StartClusterNode records each
// node's size and blocks until gate closes, then fails: the update is
// held where it starts its first new node.
type gatedNodes struct {
	mu      sync.Mutex
	started map[string]int64 // server -> Spec.MaxMemory
	removed []string
	gate    chan struct{}
}

func (f *gatedNodes) StartClusterNode(ctx context.Context, spec Spec) (string, string, int, error) {
	f.mu.Lock()
	f.started[spec.Server] = spec.MaxMemory
	f.mu.Unlock()
	select {
	case <-f.gate:
	case <-ctx.Done():
	}
	return "", "", 0, errors.New("no node runs here")
}

func (f *gatedNodes) Remove(_ context.Context, server string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, server)
	return nil
}

// cmdLog is a ClusterNode that records the commands sent to the nodes
// there are.
type cmdLog struct {
	mu   *sync.Mutex
	cmds *[]string
	addr string
}

func (c cmdLog) Do(_ context.Context, args ...any) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*c.cmds = append(*c.cmds, c.addr+" "+fmt.Sprintln(args...))
	return "OK", nil
}

func (c cmdLog) Pipe(ctx context.Context, cmds [][]any) ([]any, error) {
	var out []any
	for _, cmd := range cmds {
		v, err := c.Do(ctx, cmd...)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (cmdLog) Close() error { return nil }

// TestClusterNodeTypeChangeReplacesNodes2713 (#2713): an UpdateCluster of
// node_type alone neither resizes the nodes there are (no CONFIG SET
// maxmemory) nor completes at once: its operation replaces the nodes,
// starting new ones of the new size first, and until then the cluster is
// UPDATING with stateInfo.updateInfo.targetNodeType over JSON, refusing
// other updates. Once the replacement ends the cluster is ACTIVE again
// without targetNodeType. A change to REDIS_SHARED_CORE_NANO is refused:
// "You can't scale your cluster down to the redis-shared-core-nano node
// type".
func TestClusterNodeTypeChangeReplacesNodes2713(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	api := NewServer(Instance{Project: "p"}, nil)
	rt := &gatedNodes{started: map[string]int64{}, gate: make(chan struct{})}
	var mu sync.Mutex
	var cmds []string
	api.clusters = &clusters{api: api, byName: map[string]*clusterRecord{}, busy: map[string]string{}, now: time.Now, bg: ctx,
		rt: rt, dial: func(addr, _, _ string) ClusterNode { return cmdLog{&mu, &cmds, addr} }}
	api.created = &instances{byID: map[string]*record{}, ops: lro.NewStore(nil)}
	const name = "projects/p/locations/us-central1/clusters/c"
	old := &clusterNode{Server: clusterServerName(name, 0), Shard: 0, Primary: true, addr: "old:1"}
	api.clusters.byName[name] = &clusterRecord{Name: name, ShardCount: 1, NodeType: "REDIS_STANDARD_SMALL", NextNode: 1,
		Nodes: []*clusterNode{old}, state: clusterpb.Cluster_ACTIVE, pendingReplicas: -1}
	cs := NewClusterServer(api)
	tr := Transcoder()
	cs.Register(tr)
	srv := httptest.NewServer(api.DiscoveryFields(v1beta1JSON(tr)))
	defer srv.Close()
	update := func(nt clusterpb.NodeType) (string, error) {
		op, err := cs.UpdateCluster(ctx, &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
			Cluster: &clusterpb.Cluster{Name: name, NodeType: nt}})
		return op.GetName(), err
	}

	if _, err := update(clusterpb.NodeType_REDIS_SHARED_CORE_NANO); err == nil || !strings.Contains(err.Error(), "redis-shared-core-nano") {
		t.Errorf("a change to REDIS_SHARED_CORE_NANO = %v, want INVALID_ARGUMENT", err)
	}
	op, err := update(clusterpb.NodeType_REDIS_HIGHMEM_MEDIUM)
	if err != nil {
		t.Fatalf("node_type update: %v", err)
	}
	// Held starting the first new node: of the new size, the old node
	// untouched.
	newServer := clusterServerName(name, 1)
	want := (&clusterRecord{NodeType: "REDIS_HIGHMEM_MEDIUM"}).maxMemory()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		rt.mu.Lock()
		got, ok := rt.started[newServer]
		rt.mu.Unlock()
		if ok {
			if got != want {
				t.Errorf("the new node %s starts with maxmemory %d, want %d (REDIS_HIGHMEM_MEDIUM)", newServer, got, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no new node started; nodes started %v", rt.started)
		}
	}
	mu.Lock()
	for _, c := range cmds {
		if strings.Contains(c, "maxmemory") && !strings.Contains(c, "maxmemory-") {
			t.Errorf("the node there was was resized in place: %s", c)
		}
	}
	mu.Unlock()
	code, body := call(t, srv, http.MethodGet, "/v1/"+name, "")
	var got struct {
		State     string `json:"state"`
		NodeType  string `json:"nodeType"`
		StateInfo struct {
			UpdateInfo struct {
				TargetNodeType string `json:"targetNodeType"`
			} `json:"updateInfo"`
		} `json:"stateInfo"`
	}
	if err := json.Unmarshal([]byte(body), &got); code != 200 || err != nil {
		t.Fatalf("GET during the update = %d %s (%v)", code, body, err)
	}
	if got.State != "UPDATING" || got.StateInfo.UpdateInfo.TargetNodeType != "REDIS_HIGHMEM_MEDIUM" {
		t.Errorf("during the update: state %q targetNodeType %q, want UPDATING REDIS_HIGHMEM_MEDIUM (%s)", got.State, got.StateInfo.UpdateInfo.TargetNodeType, body)
	}
	if cur, err := api.operation(op); err != nil || cur.GetDone() {
		t.Errorf("the update's operation is done (%v) before the nodes are replaced", err)
	}
	if _, err := update(clusterpb.NodeType_REDIS_STANDARD_LARGE); err == nil {
		t.Error("an update was taken while the cluster was UPDATING")
	}

	// The replacement ends (here, failing to start the new node): the
	// operation is done, the cluster ACTIVE, the old node kept.
	close(rt.gate)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		cur, err := api.operation(op)
		if err != nil {
			t.Fatal(err)
		}
		if cur.GetDone() {
			if cur.GetError() == nil {
				t.Error("the operation succeeded though no new node started")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the update's operation is not done")
		}
	}
	_, body = call(t, srv, http.MethodGet, "/v1/"+name, "")
	got.State, got.StateInfo.UpdateInfo.TargetNodeType = "", ""
	_ = json.Unmarshal([]byte(body), &got)
	if got.State != "ACTIVE" || got.StateInfo.UpdateInfo.TargetNodeType != "" {
		t.Errorf("after the update: %s", body)
	}
	api.clusters.mu.Lock()
	nodes := api.clusters.byName[name].Nodes
	api.clusters.mu.Unlock()
	if len(nodes) != 1 || nodes[0] != old {
		t.Errorf("after a failed start the nodes are %v, want the old node alone", nodes)
	}
}
