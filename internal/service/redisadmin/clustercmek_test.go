package redisadmin

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	kmspb "cloud.google.com/go/kms/apiv1/kmspb"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/service/kms"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestValkeyKeyStateReportedOncePersistenceIsOff (#3186): a Valkey
// instance whose kms_key's version is disabled reports it
// (kms_key_primary_state DISABLED) only once its nodes' persistence is
// off, so a client that reads that state and then writes cannot have the
// write reach persistent storage: Memorystore "immediately stops writing
// new data to the disk". While the nodes still have it on, the state
// read is still ENABLED.
func TestValkeyKeyStateReportedOncePersistenceIsOff(t *testing.T) {
	s, _ := newHA(t)
	k := kms.NewServer(store.NewMemory())
	s.created.kms = testKMS{k}
	key := newKey(t, k, "us-central1")
	f := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f, addr} }, nil)
	ms := NewMemorystoreServer(s)
	name := haParent + "/instances/vk-keystate"
	if _, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-keystate", Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0), NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
		KmsKey: proto.String(key),
		PersistenceConfig: &memorystorepb.PersistenceConfig{Mode: memorystorepb.PersistenceConfig_AOF,
			AofConfig: &memorystorepb.PersistenceConfig_AOFConfig{AppendFsync: memorystorepb.PersistenceConfig_AOFConfig_ALWAYS}},
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}},
	}}); err != nil {
		t.Fatal(err)
	}
	get := func() *memorystorepb.Instance {
		t.Helper()
		got, err := ms.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for i := 0; get().GetState() != memorystorepb.Instance_ACTIVE; i++ {
		if i > 500 {
			t.Fatalf("not ACTIVE: %v", get().GetState())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The nodes' CONFIG SET that turns persistence off is held.
	var mu sync.Mutex
	var offAt int // the event number of the CONFIG SET appendonly no
	events := 0
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	f.mu.Lock()
	f.hook = func(_ string, args []any) error {
		if strings.EqualFold(fmt.Sprint(args[0]), "CONFIG") && strings.Contains(fmt.Sprintln(args...), " appendonly no ") {
			<-release
			mu.Lock()
			events++
			offAt = events
			mu.Unlock()
		}
		return nil
	}
	f.mu.Unlock()

	setVersion(t, k, key, kmspb.CryptoKeyVersion_DISABLED)
	s.valkey.checkKeys(ctx)
	if st := get().GetEncryptionInfo().GetKmsKeyPrimaryState(); st == memorystorepb.EncryptionInfo_DISABLED {
		t.Fatalf("kms_key_primary_state %v while the nodes' persistence is still on", st)
	}
	if got := get(); got.GetState() != memorystorepb.Instance_ACTIVE {
		t.Errorf("with the key disabled: state %v, want ACTIVE", got.GetState())
	}
	unblock()
	var reportedAt int
	for i := 0; ; i++ {
		if get().GetEncryptionInfo().GetKmsKeyPrimaryState() == memorystorepb.EncryptionInfo_DISABLED {
			mu.Lock()
			events++
			reportedAt = events
			mu.Unlock()
			break
		}
		if i > 500 {
			t.Fatalf("kms_key_primary_state never DISABLED: %v", get().GetEncryptionInfo())
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if offAt == 0 || offAt > reportedAt {
		t.Errorf("persistence turned off at event %d, the state reported at %d: want it off first", offAt, reportedAt)
	}
}
