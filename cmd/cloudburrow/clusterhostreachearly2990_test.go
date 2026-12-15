package main

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// On Docker Engine, the relay to Cloud DNS's server, which the instance's
// CoreDNS forwards every name to first (#2986), listens before the
// cluster host starts (#2990). The cluster host starts after Knative is
// Ready; on a warm restart the restarted CoreDNS forwarded to a gateway
// port no relay listened on yet, every lookup of a name outside the
// cluster took CoreDNS's 5 seconds, and the activator never reached the
// autoscaler (main runs 49527542965 and 49563218583). Reach before Start
// now relays at the listener's own port, the one the persisted Corefile
// names; Start keeps that relay, a service on the same listener uses it,
// and Stop closes it.
func TestReachRelaysBeforeTheClusterHostStarts2990(t *testing.T) {
	svcHost, gw := relayHosts(t)
	dns := serveOn(t, svcHost, "cloud dns")
	other := serveOn(t, svcHost, "logging")
	_, port, _ := net.SplitHostPort(dns)
	f := &fakeRuntime{gateway: gw, info: dockerEngine(t)}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string {
		return map[string]string{"logging": other, "dnsfront": dns}
	})
	f.use(h)
	h.goos = "linux"

	at := h.Reach(dns)
	if want := net.JoinHostPort(gw, port); at != want {
		t.Fatalf("Reach(%s) before Start = %q; want the gateway at the listener's port, %s", dns, at, want)
	}
	if got := get(t, at); got != "cloud dns" {
		t.Errorf("through the early relay: %q", got)
	}
	if h.Address() != "" || h.HostAddr("logging") != "" {
		t.Errorf("before Start, Address = %q and HostAddr = %q; want both empty", h.Address(), h.HostAddr("logging"))
	}
	// Asked again, the same relay.
	if again := h.Reach(dns); again != at || len(h.relays) != 1 {
		t.Errorf("Reach again = %q with %d relays", again, len(h.relays))
	}

	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start after an early relay: %v", err)
	}
	// One relay for Cloud DNS's listener, shared with the service on it,
	// and one for the other service's.
	if len(h.relays) != 2 {
		t.Errorf("%d relays after Start; want 2", len(h.relays))
	}
	if got := h.HostAddr("dnsfront"); got != at {
		t.Errorf("HostAddr(dnsfront) = %q; want the early relay's %s", got, at)
	}
	if got := h.Reach(dns); got != at {
		t.Errorf("Reach after Start = %q; want %s", got, at)
	}
	if got := get(t, h.HostAddr("logging")); got != "logging" {
		t.Errorf("through Start's relay: %q", got)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", at, time.Second); err == nil {
		c.Close()
		t.Errorf("the early relay at %s still listens after Stop", at)
	}
}

// On Docker Desktop, Reach before Start names host.docker.internal's
// address at the listener's port, as after Start, and starts no relay.
func TestReachOnDockerDesktopBeforeStart2990(t *testing.T) {
	f := &fakeRuntime{gateway: "172.18.0.1", desktopIP: "192.168.65.254", info: ""}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return nil })
	f.use(h)
	h.goos = "darwin"
	if got := h.Reach("127.0.0.1:9077"); got != "192.168.65.254:9077" || len(h.relays) != 0 {
		t.Errorf("Reach = %q with %d relays", got, len(h.relays))
	}
}

// Before the kind network exists Reach answers "" and asks Docker again
// only after reachRetry, not on every call.
func TestReachBeforeTheKindNetworkExists2990(t *testing.T) {
	f := &fakeRuntime{gateway: "", info: dockerEngine(t)}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return nil })
	f.use(h)
	h.goos = "linux"
	if got := h.Reach("127.0.0.1:9077"); got != "" {
		t.Fatalf("Reach without a gateway = %q", got)
	}
	n := len(f.calls)
	if got := h.Reach("127.0.0.1:9077"); got != "" || len(f.calls) != n {
		t.Errorf("Reach asked Docker again at once: %q, calls %s", got, strings.Join(f.calls[n:], "; "))
	}
	h.mu.Lock()
	h.earlyTried = time.Now().Add(-reachRetry)
	h.mu.Unlock()
	h.Reach("127.0.0.1:9077")
	if len(f.calls) == n {
		t.Error("Reach did not ask again after reachRetry")
	}
}
