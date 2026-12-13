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
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// fakeRuntime answers the docker and kubectl calls clusterHost makes.
type fakeRuntime struct {
	desktopIP string // what host.docker.internal resolves to in the node; "" on Linux
	gateway   string
	info      string // `docker info` JSON; "" fails the call
	applied   string
	calls     []string
}

// Run answers the docker calls.
func (f *fakeRuntime) Run(_ context.Context, name string, args ...string) (string, error) {
	return f.answer("", name, args)
}

// kubeVia is the fake's kubectl, which clusterHost runs through internal/k8s.
type kubeVia struct{ f *fakeRuntime }

func (k kubeVia) Run(_ context.Context, stdin string, args ...string) (string, error) {
	return k.f.answer(stdin, "kubectl", args)
}

// use makes f h's docker and kubectl.
func (f *fakeRuntime) use(h *clusterHost) { h.docker, h.kube = f, kubeVia{f} }

func (f *fakeRuntime) answer(stdin, name string, args []string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	switch {
	case strings.Contains(call, "getent ahostsv4 host.docker.internal"):
		if f.desktopIP == "" {
			return "", errors.New("exit status 2")
		}
		return f.desktopIP + "     STREAM host.docker.internal\n", nil
	case strings.HasPrefix(call, "docker info "):
		if f.info == "" {
			return "", errors.New("exit status 1")
		}
		return f.info, nil
	case strings.Contains(call, "network inspect kind"):
		return f.gateway + " fc00:f853:ccd:e793::1 \n", nil
	case strings.HasPrefix(call, "kubectl ") && strings.Contains(call, "apply -f -"):
		f.applied = stdin
		return "", nil
	}
	return "", errors.New("unexpected " + call)
}

func hostCfg() config.Config {
	var c config.Config
	c.Name, c.Cluster.Namespace = "demo", "cloudburrow"
	return c
}

// On Docker Desktop the node resolves host.docker.internal to the host, whose
// loopback listeners pods already reach (#553): the Service points there and
// nothing more is bound. Admin is never published (ADR-0004).
func TestClusterHostOnDockerDesktop(t *testing.T) {
	f := &fakeRuntime{desktopIP: "192.168.65.254"}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string {
		return map[string]string{"secretmanager": "127.0.0.1:9006", "tasks": "127.0.0.1:9003", "metadata": "127.0.0.1:9005"}
	})
	f.use(h)
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer h.Stop(context.Background())
	if got := h.InCluster("secretmanager"); got != "cloudburrow-host.cloudburrow.svc.cluster.local:9006" {
		t.Errorf("InCluster(secretmanager) = %q", got)
	}
	if h.InCluster("control") != "" {
		t.Error("control was published")
	}
	for _, want := range []string{"kind: Service", "name: cloudburrow-host", "kind: EndpointSlice", "kubernetes.io/service-name: cloudburrow-host",
		`addresses: ["192.168.65.254"]`, "name: secretmanager\n    port: 9006", "name: tasks\n    port: 9003", "name: metadata\n    port: 9005"} {
		if !strings.Contains(f.applied, want) {
			t.Errorf("manifest lacks %q:\n%s", want, f.applied)
		}
	}
	if strings.Contains(f.applied, "control") || strings.Contains(f.applied, "admin") {
		t.Errorf("the admin port reached the manifest:\n%s", f.applied)
	}
	if len(h.relays) != 0 {
		t.Errorf("%d relays on Docker Desktop; want none", len(h.relays))
	}
	// The Service is applied through internal/k8s with the instance's
	// kubeconfig and the arguments it always had (#599).
	want := "kubectl --kubeconfig " + hostCfg().KubeconfigPath() + " apply -f -"
	if last := f.calls[len(f.calls)-1]; last != want {
		t.Errorf("applied with %q, want %q", last, want)
	}
}

// On Docker Engine the host is the kind gateway: a relay there forwards to
// the service's loopback listener, and the Service points at the gateway.
// 127.0.0.2 stands in for the gateway, so the relay is really bound and used.
func TestClusterHostOnDockerEngineRelays(t *testing.T) {
	if ln, err := net.Listen("tcp", "127.0.0.2:0"); err != nil {
		t.Skip("127.0.0.2 is not bindable here (it is on Linux)")
	} else {
		ln.Close()
	}
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("secret manager")) }))
	defer svc.Close()
	addr := strings.TrimPrefix(svc.URL, "http://")
	f := &fakeRuntime{gateway: "127.0.0.2"}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return map[string]string{"secretmanager": addr} })
	f.use(h)
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer h.Stop(context.Background())
	if !strings.Contains(f.applied, `addresses: ["127.0.0.2"]`) {
		t.Errorf("the EndpointSlice does not point at the gateway:\n%s", f.applied)
	}
	_, port, _ := net.SplitHostPort(addr)
	resp, err := http.Get("http://127.0.0.2:" + port + "/")
	if err != nil {
		t.Fatalf("through the gateway relay: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "secret manager" {
		t.Errorf("relayed answer %q", b)
	}
	h.Stop(context.Background())
	if _, err := net.Dial("tcp", "127.0.0.2:"+port); err == nil {
		t.Error("the relay still listens after Stop")
	}
}

// With no way to find the host the start fails with the reason, rather than
// publishing a Service that points nowhere.
func TestClusterHostWithoutAGatewayFails(t *testing.T) {
	f := &fakeRuntime{gateway: "fc00::1"}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return map[string]string{"tasks": "127.0.0.1:9003"} })
	f.use(h)
	if err := h.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "IPv4 gateway") {
		t.Errorf("Start = %v; want an error naming the missing gateway", err)
	}
	if f.applied != "" {
		t.Error("a Service was applied with no address to point at")
	}
}

// An engine whose kind gateway is not an address on this host fails before
// anything is bound or applied, naming the engine and the way round it,
// rather than with a bare listen error (#712). The fixtures are the
// constructed `docker info` of each engine in internal/doctor/testdata.
func TestClusterHostGatewayNotOnThisHostNamesTheEngine(t *testing.T) {
	notHere := func(string, string) (net.Listener, error) {
		return nil, errors.New("listen tcp 172.18.0.1:0: bind: cannot assign requested address")
	}
	for _, c := range []struct {
		fixture, goos string
		want          []string
	}{
		{"rootless-docker-linux.json", "linux", []string{"rootless Docker", "rootless daemon's network namespace", "--services"}},
		{"colima-macos.json", "darwin", []string{"colima (in a VM)", "use Docker Desktop", "--services"}},
		{"podman-machine-macos.json", "darwin", []string{"Podman (in a VM, rootless)", "Podman is unsupported", "--services"}},
		{"", "linux", []string{"not identified", "--services"}},
	} {
		t.Run(c.fixture, func(t *testing.T) {
			f := &fakeRuntime{gateway: "172.18.0.1"}
			if c.fixture != "" {
				b, err := os.ReadFile(filepath.Join("..", "..", "internal", "doctor", "testdata", "dockerinfo", c.fixture))
				if err != nil {
					t.Fatal(err)
				}
				f.info = string(b)
			}
			h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return map[string]string{"tasks": "127.0.0.1:9003"} })
			f.use(h)
			h.listen, h.goos = notHere, c.goos
			err := h.Start(context.Background())
			if err == nil {
				t.Fatal("Start succeeded with a gateway that cannot be bound")
			}
			for _, w := range append([]string{"172.18.0.1", "not an address on this host", "cannot assign requested address"}, c.want...) {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error lacks %q:\n%v", w, err)
				}
			}
			if f.applied != "" || len(h.relays) != 0 {
				t.Error("a Service was applied or a relay bound for a gateway pods cannot use")
			}
		})
	}
}

// Docker Desktop never gets as far as the gateway: host.docker.internal
// resolves, so nothing is bound and the probe is not asked.
func TestClusterHostOnDockerDesktopDoesNotProbeTheGateway(t *testing.T) {
	f := &fakeRuntime{desktopIP: "192.168.65.254"}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return map[string]string{"tasks": "127.0.0.1:9003"} })
	f.use(h)
	h.listen = func(string, string) (net.Listener, error) {
		t.Error("the gateway was probed on Docker Desktop")
		return nil, errors.New("unexpected")
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer h.Stop(context.Background())
}

// On Docker Engine on this Linux host host.docker.internal is not defined in
// the kind node, and asking for it there sent the lookup through Docker's
// embedded resolver to the host's upstream DNS server, off the machine
// (main run 49154379545: three LOCALNAME lines to 168.63.129.16 from the
// node, in every instance's part). The node is never asked: the relay on
// the kind gateway is used straight away. 127.0.0.2 stands in for the
// gateway, as in TestClusterHostOnDockerEngineRelays.
func TestClusterHostOnDockerEngineNeverLooksUpHostDockerInternal(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "internal", "doctor", "testdata", "dockerinfo", "docker-engine-linux.json"))
	if err != nil {
		t.Fatal(err)
	}
	// desktopIP is set so that a lookup, were it made, would win.
	f := &fakeRuntime{gateway: "127.0.0.2", desktopIP: "192.168.65.254", info: string(b)}
	h := newClusterHost(hostCfg(), io.Discard, func() map[string]string { return map[string]string{"tasks": "127.0.0.1:9003"} })
	f.use(h)
	h.goos = "linux"
	h.listen = func(string, string) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	address, relay, err := h.discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if address != "127.0.0.2" || !relay {
		t.Errorf("discover = %q, relay %v; want the gateway 127.0.0.2 with a relay", address, relay)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "host.docker.internal") {
			t.Errorf("the node was asked for host.docker.internal on Docker Engine: %s", c)
		}
	}

	// Docker Desktop still asks, and uses the answer (#553).
	b, err = os.ReadFile(filepath.Join("..", "..", "internal", "doctor", "testdata", "dockerinfo", "docker-desktop-macos.json"))
	if err != nil {
		t.Fatal(err)
	}
	f = &fakeRuntime{gateway: "172.18.0.1", desktopIP: "192.168.65.254", info: string(b)}
	h = newClusterHost(hostCfg(), io.Discard, nil)
	f.use(h)
	h.goos = "darwin"
	if address, relay, err = h.discover(context.Background()); err != nil || address != "192.168.65.254" || relay {
		t.Errorf("discover on Docker Desktop = %q, relay %v, %v; want host.docker.internal's 192.168.65.254", address, relay, err)
	}
}
