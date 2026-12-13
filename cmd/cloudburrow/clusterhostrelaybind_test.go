package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/hostrelay"
)

// relayHosts are a loopback address for the service's listener and another
// that stands in for the kind gateway: 127.0.0.1 and 127.0.0.2 where the
// second is bindable (Linux), else ::1 and 127.0.0.1 (macOS, which has no
// 127.0.0.2 without an alias). Either way the two are different addresses
// of this machine, so a port can be held on both at once, as 127.0.0.1 and
// 172.18.0.1 are on a CI runner.
func relayHosts(t *testing.T) (service, gateway string) {
	t.Helper()
	if ln, err := net.Listen("tcp", "127.0.0.2:0"); err == nil {
		ln.Close()
		return "127.0.0.1", "127.0.0.2"
	}
	if ln, err := net.Listen("tcp", "[::1]:0"); err == nil {
		ln.Close()
		return "::1", "127.0.0.1"
	}
	t.Skip("neither 127.0.0.2 nor ::1 is bindable here")
	return "", ""
}

// serveOn is an HTTP server on host:0 that answers body, and its address.
func serveOn(t *testing.T, host, body string) string {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	svc := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	_ = svc.Listener.Close()
	svc.Listener = ln
	svc.Start()
	t.Cleanup(svc.Close)
	return ln.Addr().String()
}

// dockerEngine is the recorded `docker info` of Docker Engine on Linux, on
// which clusterHost.discover goes straight to the gateway's relay (#2870).
func dockerEngine(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "internal", "doctor", "testdata", "dockerinfo", "docker-engine-linux.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func get(t *testing.T, addr string) string {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET %s: %v", addr, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// Main run 49165304090 (Landing 212): `up` failed "start cluster-host:
// publish timesfm to the cluster: relay 172.18.0.1:41533 -> 127.0.0.1:41533:
// listen tcp 172.18.0.1:41533: bind: address already in use". The metadata
// server's relay (clusterMetadata) listens on the gateway at a port the OS
// chose, 41533, which the kernel is free to give again for another address,
// and had given the TimesFM broker on 127.0.0.1. The cluster host's relay
// for the broker, at the broker's own port on the gateway, could not bind.
//
// Here a listener on the gateway at the service's port stands in for the
// metadata server's relay. The relay at that port fails as it did in the
// run; Start publishes the service anyway, through a relay at another port
// that the EndpointSlice names, with the Service's port unchanged, and the
// other socket keeps its port.
func TestClusterHostRelayWhereTheGatewayPortIsTaken(t *testing.T) {
	svcHost, gw := relayHosts(t)
	addr := serveOn(t, svcHost, "timesfm")
	_, port, _ := net.SplitHostPort(addr)
	squatter, err := net.Listen("tcp", net.JoinHostPort(gw, port))
	if err != nil {
		t.Skipf("the gateway's %s is taken here already: %v", port, err)
	}
	defer squatter.Close()

	// What Start did before: the relay at the service's own port.
	old := &hostrelay.Relay{Listen: net.JoinHostPort(gw, port), Target: addr}
	if err := old.Start(context.Background()); err == nil {
		old.Close()
		t.Fatal("a relay bound the gateway's port another socket holds")
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("relay at the taken port: %v; want address already in use", err)
	}

	f := &fakeRuntime{gateway: gw, desktopIP: "192.168.65.254", info: dockerEngine(t)}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return map[string]string{"timesfm": addr} })
	f.use(h)
	h.goos = "linux"
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start with the gateway's %s taken: %v", port, err)
	}
	defer h.Stop(context.Background())

	at := h.HostAddr("timesfm")
	host, relayPort, err := net.SplitHostPort(at)
	if err != nil || host != gw || relayPort == port || relayPort == "0" {
		t.Fatalf("HostAddr(timesfm) = %q; want the gateway %s at a port other than the taken %s", at, gw, port)
	}
	if got := get(t, at); got != "timesfm" {
		t.Errorf("through the relay at %s: %q", at, got)
	}
	// Pods dial the Service at the bound port, as the front was told
	// (comps.SetTimesFM); the Service sends it to the relay's.
	if got, want := h.InCluster("timesfm"), "cloudburrow-host.cloudburrow.svc.cluster.local:"+port; got != want {
		t.Errorf("InCluster(timesfm) = %q, want %q", got, want)
	}
	for _, want := range []string{
		"name: timesfm\n      port: " + port + "\n      targetPort: " + relayPort + "\n",
		"  - name: timesfm\n    port: " + relayPort + "\n",
		`addresses: ["` + gw + `"]`,
	} {
		if !strings.Contains(f.applied, want) {
			t.Errorf("manifest lacks %q:\n%s", want, f.applied)
		}
	}
	rp, _ := strconv.Atoi(relayPort)
	found := false
	for _, p := range h.PublishedPorts() {
		found = found || p == rp
	}
	if !found {
		t.Errorf("PublishedPorts %v lacks the relay's %d, which AlloyDB's egress policy must allow", h.PublishedPorts(), rp)
	}
	// The other socket still has its port.
	c, err := net.Dial("tcp", net.JoinHostPort(gw, port))
	if err != nil {
		t.Fatalf("the gateway's %s lost its listener: %v", port, err)
	}
	c.Close()
	// Reach uses the service's relay for its listener; it starts no other.
	if got := h.Reach(addr); got != at || len(h.relays) != 1 {
		t.Errorf("Reach(%s) = %q with %d relays; want %q and the one relay", addr, got, len(h.relays), at)
	}
}

// Two services on one listener get one relay: before, the second relay at
// the same gateway port failed "address already in use" against the
// first.
func TestClusterHostOneRelayPerListener(t *testing.T) {
	svcHost, gw := relayHosts(t)
	addr := serveOn(t, svcHost, "shared")
	_, port, _ := net.SplitHostPort(addr)
	f := &fakeRuntime{gateway: gw, info: dockerEngine(t)}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string {
		return map[string]string{"logging": addr, "monitoring": addr}
	})
	f.use(h)
	h.goos = "linux"
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start with two services on one listener: %v", err)
	}
	defer h.Stop(context.Background())
	if len(h.relays) != 1 {
		t.Errorf("%d relays for one listener; want 1", len(h.relays))
	}
	a, b := h.HostAddr("logging"), h.HostAddr("monitoring")
	if a != net.JoinHostPort(gw, port) || b != a {
		t.Errorf("HostAddr = %q and %q; want both %s", a, b, net.JoinHostPort(gw, port))
	}
	if got := get(t, a); got != "shared" {
		t.Errorf("through the relay: %q", got)
	}
}

// A listener on the unspecified address already listens on the gateway:
// binding the gateway at its port could only fail, so no relay is started
// and the EndpointSlice names its own port.
func TestClusterHostNoRelayForAnUnspecifiedListener(t *testing.T) {
	f := &fakeRuntime{gateway: "172.18.0.1", info: dockerEngine(t)}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return map[string]string{"tasks": "0.0.0.0:9003"} })
	f.use(h)
	h.goos = "linux"
	h.listen = func(string, string) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer h.Stop(context.Background())
	if len(h.relays) != 0 {
		t.Errorf("%d relays for a listener on 0.0.0.0; want none", len(h.relays))
	}
	if got := h.HostAddr("tasks"); got != "172.18.0.1:9003" {
		t.Errorf("HostAddr(tasks) = %q", got)
	}
	if !strings.Contains(f.applied, "name: tasks\n      port: 9003\n      targetPort: 9003\n") {
		t.Errorf("manifest:\n%s", f.applied)
	}
}
