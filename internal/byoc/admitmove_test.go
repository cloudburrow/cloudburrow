package byoc_test

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/byoc"
)

// TestAdmitMoveOpensTheFirewallForTheMoveOnly (#2297): a VM-to-VM move
// opens the dialed VM's firewall to the other VM's public address with a
// rule of its own, beside the user's address, and closes it after; a VM
// that admits nothing inbound (Session Manager) is not opened.
func TestAdmitMoveOpensTheFirewallForTheMoveOnly(t *testing.T) {
	f := newFixture(t)
	conn := f.connectAWS(t)
	ctx := context.Background()
	for _, n := range []string{"src", "dst"} {
		if _, err := f.m.Create(ctx, byoc.CreateRequest{Instance: n, Connection: conn.ID, Region: "us-east-1"}, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	src, _ := f.m.Machine("src")
	revoke, err := f.m.AdmitMove(ctx, "dst", "src")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.aws.MoveSource("dst"); got != src.PublicIP+"/32" {
		t.Fatalf("the move's rule admits %q; want %s/32", got, src.PublicIP)
	}
	if f.aws.Source("dst") != "203.0.113.9/32" || f.aws.MoveSource("src") != "" {
		t.Fatalf("the move changed another rule: user's %q, source VM's move rule %q", f.aws.Source("dst"), f.aws.MoveSource("src"))
	}
	if err := revoke(ctx); err != nil || f.aws.MoveSource("dst") != "" {
		t.Fatalf("revoke: %v, rule left %q", err, f.aws.MoveSource("dst"))
	}
	// A move that was killed: RevokeMoves removes what it left.
	if _, err := f.m.AdmitMove(ctx, "dst", "src"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RevokeMoves(ctx, "dst"); err != nil || f.aws.MoveSource("dst") != "" {
		t.Fatalf("RevokeMoves: %v, rule left %q", err, f.aws.MoveSource("dst"))
	}
	if f.aws.Source("dst") != "203.0.113.9/32" {
		t.Fatalf("the user's own rule went with the move's: %q", f.aws.Source("dst"))
	}
}

// TestAdmitMoveRefusesASessionManagerVM (#2297): its firewall stays closed.
func TestAdmitMoveRefusesASessionManagerVM(t *testing.T) {
	f := newFixture(t)
	f.aws.Tunnel = func(byoc.Machine, int) (byoc.Tunnel, error) { return &fakeTunnel{port: 40000}, nil }
	conn := f.connectAWS(t)
	ctx := context.Background()
	for _, n := range []string{"src", "dst"} {
		if _, err := f.m.Create(ctx, byoc.CreateRequest{Instance: n, Connection: conn.ID, Region: "us-east-1"}, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	if mc, _ := f.m.Machine("dst"); mc.ConnectMode != byoc.ConnectSSM {
		t.Fatalf("dst connects by %q", mc.ConnectMode)
	}
	if _, err := f.m.AdmitMove(ctx, "dst", "src"); err == nil || !strings.Contains(err.Error(), "Session Manager") {
		t.Fatalf("AdmitMove on a Session Manager VM = %v", err)
	}
	if f.aws.MoveSource("dst") != "" {
		t.Fatal("a Session Manager VM's firewall was opened")
	}
}
