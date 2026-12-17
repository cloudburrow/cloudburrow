package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
)

// heldInvoker records how each kubectl ran: with stdin held open
// (k8s.Holder), or with Run.
type heldInvoker struct{ calls []string }

func (h *heldInvoker) Run(_ context.Context, stdin string, args ...string) (string, error) {
	h.calls = append(h.calls, "run stdin="+stdin+" "+strings.Join(args, " "))
	return "", nil
}

func (h *heldInvoker) RunHeld(_ context.Context, stdin []byte, args ...string) (string, error) {
	h.calls = append(h.calls, "held stdin="+string(stdin)+" "+strings.Join(args, " "))
	return "", nil
}

// #3124: a Memorystore server's exec that is given stdin (a file's copy)
// holds it open until the command ends, so the end of stdin cannot overtake
// the data; one without stdin runs as before, with no -i.
func TestMemorystoreExecHoldsStdin3124(t *testing.T) {
	inv := &heldInvoker{}
	var cfg config.Config
	cfg.Cluster.Namespace = "cb"
	ready := make(chan struct{})
	close(ready)
	p := &memorystoreProvisioner{cfg: cfg, ready: ready, installer: &components.Installer{Kube: inv, Kubeconfig: "/k"}}
	ctx := context.Background()
	if _, err := p.Exec(ctx, "redis-a", []byte("RDB"), "sh", "-c", "head -c 3 > /tmp/f"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, "redis-a", nil, "sh", "-c", "wc -c < /tmp/f"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"held stdin=RDB --kubeconfig /k -n cb exec deployment/redis-a -i -- sh -c head -c 3 > /tmp/f",
		"run stdin= --kubeconfig /k -n cb exec deployment/redis-a -- sh -c wc -c < /tmp/f",
	}
	if strings.Join(inv.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("kubectl ran\n%s\nwant\n%s", strings.Join(inv.calls, "\n"), strings.Join(want, "\n"))
	}
}
