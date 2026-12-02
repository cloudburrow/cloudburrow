package modelgarden

import (
	"context"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

func configureRange(t *testing.T, n int) portrange.Range {
	t.Helper()
	t.Cleanup(portrange.Reset)
	for range 200 {
		lo := 20000 + rand.IntN(11000)
		free := true
		for p := lo; p < lo+n && free; p++ {
			l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
			if err != nil {
				free = false
				continue
			}
			_ = l.Close()
		}
		if free {
			r := portrange.Range{Lo: lo, Hi: lo + n - 1}
			portrange.Configure(r, nil)
			return r
		}
	}
	t.Fatal("no free block of ports")
	return portrange.Range{}
}

// A host deployment's server port comes from the instance's range and goes
// back to it when the deployment is undeployed (#2376): a deploy and
// undeploy leave the range as they found it.
func TestHostDeploymentGivesItsPortBack(t *testing.T) {
	r := configureRange(t, 8)
	m, _, _, _ := newHostManager(t, "gguf", "text-generation", true)
	ctx := context.Background()
	p, err := m.Prepare(ctx, Request{Project: "p", Location: "us-central1", HFModelID: "acme/tiny"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Run(ctx, "p", "us-central1", p); err != nil {
		t.Fatal(err)
	}
	e, _ := m.Endpoint("p", "us-central1", p.Endpoint)
	if !r.Contains(e.Deployed.HostPort) || !slices.Contains(portrange.Usage().InUse, e.Deployed.HostPort) {
		t.Fatalf("host port %d, in use %v; want it handed out from %s", e.Deployed.HostPort, portrange.Usage().InUse, r)
	}
	if err := m.Undeploy(ctx, "p", "us-central1", p.Endpoint, ""); err != nil {
		t.Fatal(err)
	}
	if u := portrange.Usage(); len(u.InUse) != 0 {
		t.Errorf("after Undeploy, in use %v; want none", u.InUse)
	}
}

// An engine container's published port is recorded by its name and goes
// back to the range when the container is removed (#2376).
func TestEnginePortsGoBackOnRemove(t *testing.T) {
	configureRange(t, 4)
	p, err := portrange.Pick("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	recordPublished("cb-x-mg-1", []int{p})
	if u := portrange.Usage(); !slices.Equal(u.InUse, []int{p}) {
		t.Fatalf("in use %v", u.InUse)
	}
	releasePublished("cb-x-mg-1")
	releasePublished("cb-x-mg-1") // once only
	if u := portrange.Usage(); len(u.InUse) != 0 {
		t.Errorf("after release, in use %v; want none", u.InUse)
	}
}
