package sqladmin

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// heldProv is fakeProv whose Start waits for hold. entered is closed
// when the first Start begins.
type heldProv struct {
	*fakeProv
	hold    chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (p *heldProv) Start(ctx context.Context, s Spec) error {
	p.once.Do(func() { close(p.entered) })
	select {
	case <-p.hold:
	case <-ctx.Done():
		return ctx.Err()
	}
	return p.fakeProv.Start(ctx, s)
}

// TestResetProjectDuringACreate (#2401): an instance whose server is still
// starting when its project is reset has the server removed once the
// start is done; it was left running.
func TestResetProjectDuringACreate(t *testing.T) {
	dir := t.TempDir()
	prov := &heldProv{fakeProv: newFakeProv(), hold: make(chan struct{}), entered: make(chan struct{})}
	srv := NewServer("", newFake())
	if err := srv.EnableConnector("127.0.0.1:0", dir); err != nil {
		t.Fatal(err)
	}
	srv.EnableInstanceWrites(prov, filepath.Join(dir, "instances.json"))
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Instances.Insert("gone", &sqladmin.DatabaseInstance{Name: "db-gone", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-f1-micro"}}).Do(); err != nil {
		t.Fatal(err)
	}
	// The reset comes while the server is starting, as the test is about:
	// one reset before the start began starts nothing, and is not this
	// case (a create the reset forgot first is never brought up).
	select {
	case <-prov.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the create did not start the server")
	}
	if err := srv.ResetProject(context.Background(), "gone"); err != nil {
		t.Fatal(err)
	}
	close(prov.hold)
	deadline := time.Now().Add(10 * time.Second)
	for {
		prov.mu.Lock()
		_, running := prov.started["db-gone"]
		removed := 0
		for _, n := range prov.removed {
			if n == "db-gone" {
				removed++
			}
		}
		prov.mu.Unlock()
		if !running && removed >= 2 {
			return // by the reset, then after the start
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the reset and the start: running %v, removed %d times", running, removed)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
