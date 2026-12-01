package remotecompute

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// twoStandIns connects to the two stand-in hosts (CLOUDBURROW_TEST_REMOTE_HOST
// and _2), or skips.
func twoStandIns(t *testing.T, ctx context.Context) (a, b *Session, ta, tb Target) {
	t.Helper()
	tg, sshConfig := standIn(t)
	raw2 := os.Getenv(envRemoteHost2)
	if raw2 == "" {
		t.Skipf("%s names no second stand-in host", envRemoteHost2)
	}
	tg2, err := ParseTarget(raw2)
	if err != nil {
		t.Fatal(err)
	}
	sa, err := Connect(ctx, Options{Target: tg, StateDir: t.TempDir(), Instance: "standin-a", SSHConfig: sshConfig})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sa.Close() })
	sb, err := Connect(ctx, Options{Target: tg2, StateDir: t.TempDir(), Instance: "standin-b", SSHConfig: sshConfig})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	return sa, sb, tg, tg2
}

// TestStandInDirectMoveFallsBackToRelay (#2297): when the source host
// cannot reach the target (here a firewall on the source drops its SSH out,
// as a cloud's would), the carry from one host to the other copies through
// this machine instead, says why in its steps, and moves the data whole;
// the move's key is gone from both hosts after.
func TestStandInDirectMoveFallsBackToRelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	sa, sb, ta, tb := twoStandIns(t, ctx)
	container := os.Getenv(envStandInContainer)
	if container == "" {
		t.Skipf("%s names no stand-in container to put the firewall in", envStandInContainer)
	}
	f := newCarryFixture(t, ctx)
	local := DockerEndpoint{Helper: f.image}
	a, b := DockerEndpoint{Host: sa.DockerHost()}, DockerEndpoint{Host: sb.DockerHost()}
	defer f.cleanup(local)
	defer f.cleanup(a)
	defer f.cleanup(b)
	f.start(local)
	// The container is stopped before each carry (its sleep would hold each
	// stop for its 30 s timeout) and started by hand after: the copy is
	// what this test is about.
	f.must(local, "kill", f.ctr)
	c, err := StartCarry(ctx, CarryOptions{Instance: f.instance, From: local, To: a, Progress: func(step, msg string) { t.Logf("%s: %s", step, msg) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveSource(ctx); err != nil {
		t.Fatal(err)
	}

	// The firewall: host a's SSH out is dropped (this machine's connection
	// to it comes in, and is not).
	rule := []string{"OUTPUT", "-p", "tcp", "--dport", "22", "-j", "DROP"}
	if out, err := exec.Command("docker", append([]string{"exec", container, "iptables", "-I"}, rule...)...).CombinedOutput(); err != nil {
		t.Fatalf("put the firewall rule in %s: %v %s", container, err, out)
	}
	defer func() {
		if out, err := exec.Command("docker", append([]string{"exec", container, "iptables", "-D"}, rule...)...).CombinedOutput(); err != nil {
			t.Errorf("remove the firewall rule from %s: %v %s", container, err, out)
		}
	}()

	var steps []string
	c, err = StartCarry(ctx, CarryOptions{Instance: f.instance, From: a, To: b, Journal: filepath.Join(t.TempDir(), "carry.json"),
		Direct: &DirectOptions{From: DirectHost{Name: "host a", Shell: sa, Addrs: []HostAddr{{Host: ta.Host, Port: ta.Port}}},
			To: DirectHost{Name: "host b", Shell: sb, Addrs: []HostAddr{{Host: tb.Host, Port: tb.Port}}}},
		Progress: func(step, msg string) { steps = append(steps, msg); t.Logf("%s: %s", step, msg) }})
	if err != nil {
		t.Fatal(err)
	}
	if c.Path() != "relay" || !strings.Contains(c.RelayReason(), "host a could not reach host b") || !strings.Contains(c.RelayReason(), "firewall") {
		t.Fatalf("with host a's SSH out dropped the carry copied %q (%q)", c.Path(), c.RelayReason())
	}
	if all := strings.Join(steps, "\n"); !strings.Contains(all, "Copying through this machine, not directly from host a to host b: host a could not reach host b") {
		t.Fatalf("the steps do not say why the copy went through this machine:\n%s", all)
	}
	f.must(b, "start", f.ctr)
	time.Sleep(time.Second)
	f.check(b, "the second host, copied through this machine")
	if err := c.RemoveSource(ctx); err != nil {
		t.Fatal(err)
	}
	noMoveCredentials(t, ctx, f.instance, sa, sb)
}

// TestStandInDirectMoveKeyRunsOnlyThePendingCopy (#2297): the move's key
// signs in to the target for the pending copy alone, once: another command,
// a wrong token or a token used before is refused and runs nothing, and
// after the move the key signs in to nothing.
func TestStandInDirectMoveKeyRunsOnlyThePendingCopy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sa, sb, ta, tb := twoStandIns(t, ctx)
	instance := "keyscope"
	c := &Carry{o: CarryOptions{Instance: instance, Direct: &DirectOptions{
		From: DirectHost{Name: "host a", Shell: sa, Addrs: []HostAddr{{Host: ta.Host, Port: ta.Port}}},
		To:   DirectHost{Name: "host b", Shell: sb, Addrs: []HostAddr{{Host: tb.Host, Port: tb.Port}}}}}}
	c.init()
	d, err := c.setupDirect(ctx)
	if err != nil {
		t.Fatalf("set up the direct link: %v", err)
	}
	defer d.teardown(context.Background())
	if !d.push {
		t.Fatal("the source does not dial the target")
	}
	// What the key may do runs as its forced command on host b.
	marker := shellQuote(d.rDir) + "/ran"
	dial := func(token string) (string, error) {
		return sa.Run(ctx, "cd "+shellQuote(d.dDir)+" && "+d.sshArgs(d.addr, token)+" 2>/dev/null </dev/null")
	}
	token, err := d.arm(ctx, "touch "+marker+"; echo copied")
	if err != nil {
		t.Fatal(err)
	}
	for _, try := range []string{"id", "cbwrongtoken", "'sh -c id'"} {
		if out, err := dial(try); err == nil || strings.Contains(out, "copied") || strings.Contains(out, "uid=") {
			t.Fatalf("the move's key ran %q: %v %q", try, err, out)
		}
	}
	// A refused attempt spends the pending copy too: armed again.
	if out, _ := sb.Run(ctx, "ls "+marker+" 2>/dev/null; true"); strings.TrimSpace(out) != "" {
		t.Fatal("a refused attempt ran the pending copy")
	}
	if token, err = d.arm(ctx, "touch "+marker+"; echo copied"); err != nil {
		t.Fatal(err)
	}
	if out, err := dial(token); err != nil || !strings.Contains(out, "copied") {
		t.Fatalf("the pending copy with its token: %v %q", err, out)
	}
	if out, err := dial(token); err == nil || strings.Contains(out, "copied") {
		t.Fatalf("a token ran twice: %v %q", err, out)
	}
	// The key's line names its restrictions.
	line, err := sb.Run(ctx, "grep -F "+shellQuote(d.id)+" ~/.ssh/authorized_keys")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"restrict,", "expiry-time=", "command=\"sh " + d.rDir + "/receive\""} {
		if !strings.Contains(line, want) {
			t.Fatalf("the move's authorized_keys line lacks %q: %s", want, line)
		}
	}
	if out, _ := sb.Run(ctx, "ls ~/.ssh/authorized_keys >/dev/null; cat "+shellQuote(d.dDir)+"/key 2>&1 | head -c 20"); strings.Contains(out, "PRIVATE") {
		t.Fatal("the move's private key is on the target host")
	}
	// After the move the key is refused by host b, even kept (a copy of it
	// made here, as one taken from host a would be).
	keep := "~/" + d.id + "-kept"
	if _, err := sa.Run(ctx, "cp -rp "+shellQuote(d.dDir)+" "+keep+" && cd "+keep+" && pwd"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = sa.Run(context.Background(), "rm -rf "+keep) }()
	if token, err = d.arm(ctx, "touch "+marker+"; echo copied"); err != nil {
		t.Fatal(err)
	}
	d.teardown(ctx)
	kept, _ := runLine(ctx, sa, "cd "+keep+" && pwd")
	d.dDir = kept
	if out, err := dial(token); err == nil || strings.Contains(out, "copied") {
		t.Fatalf("the key signed in after the move: %v %q", err, out)
	}
	noMoveCredentials(t, ctx, instance, sa, sb)
}
