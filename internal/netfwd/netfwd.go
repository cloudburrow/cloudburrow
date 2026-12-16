// Package netfwd publishes in-cluster Services on host loopback addresses.
//
// Two addresses exist for every backend and they are not interchangeable
// (docs/architecture.md §4.2):
//
//   - host -> service: 127.0.0.1:<port>, established here
//   - in-cluster -> service: <name>.<namespace>.svc.cluster.local
//
// A workload running in the cluster must be given the second form. Handing it
// the host form produces a connection that cannot be made.
package netfwd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// ErrForwardFailed means the tunnel could not be established.
var ErrForwardFailed = errors.New("port-forward failed")

// Target is one Service to publish on the host.
type Target struct {
	// Name is the Kubernetes Service name.
	Name string
	// Namespace holds the Service.
	Namespace string
	// ServicePort is the port on the Service.
	ServicePort int
	// HostPort is the requested host port. 0 asks the OS to choose, which is
	// what lets two instances run without colliding.
	HostPort int
	// Label names the forwarder when it is not the only one to its Service.
	// Empty means the Service name, which is what every single-port backend
	// uses and what everything that looks a forwarder up by service expects.
	Label string
	// Guarded puts the Host check (internal/hostguard) in front of the
	// tunnel: kubectl listens on a loopback port nothing publishes, and the
	// host address is a proxy that refuses a request for any other name
	// (guard.go, #725). It is for ports that carry HTTP a browser could
	// send: raw TCP and gRPC-only ports stay a plain tunnel.
	Guarded bool
	// Gated puts a TCP gate in front of a raw tunnel (gate.go, #1524):
	// kubectl listens on a loopback port nothing publishes, and the host
	// address copies each connection to it unless the Forwarder's Refuse
	// says no. InternalAddr is kubectl's own address, which the gate never
	// refuses. It is not combined with Guarded.
	Gated bool
	// Loopback6, for an unguarded tunnel bound to 127.0.0.1, also listens
	// on [::1] at the same port: a Memorystore cluster node announces ::1
	// to the clients its tunnel brings in (#1614).
	Loopback6 bool
	// ResetWhileDown closes a connection the gate accepts while the
	// tunnel behind it is being re-established, as the tunnel did before
	// the gate held such connections (upstreamWait, #2521). It is for a
	// backend whose health check must see it down: a Memorystore node,
	// whose pod started again serves empty, as a primary, and whose
	// failover fences the primary endpoint on the first check that fails
	// (redisadmin's valkeyfailover.go). A check held across the restart
	// instead reached the new, empty server together with the clients
	// held with it, and a write was lost (main CI 47593152474,
	// TestMemorystoreValkeyReaderAndFailover). Not for a Guarded tunnel.
	ResetWhileDown bool
	// Every tunnel is a proxy of CloudBurrow's in front of kubectl (#2376):
	// the guard (Guarded), the gate that may refuse (Gated), or, for every
	// other tunnel, a gate that never does. kubectl listens on its own
	// loopback port (kubePort), which a restart may move, while the host
	// port is bound once, by the proxy, for the tunnel's whole life: a
	// kubectl that bound the host port itself had it released to it at
	// every launch and restart, and PR #2370's footprint run lost one so
	// ("listen tcp 127.0.0.1:41279: bind: address already in use").
}

// InClusterHost returns the DNS name a pod uses to reach this Service.
func (t Target) InClusterHost() string {
	return fmt.Sprintf("%s.%s.svc.cluster.local", t.Name, t.Namespace)
}

// InternalAddr is the address CloudBurrow's own clients dial: kubectl's
// own behind a Gated tunnel's gate, which never refuses them, and the host
// address otherwise; "" before Start.
func (f *Forwarder) InternalAddr() string {
	if !f.target.Gated {
		return f.HostAddr()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostPort == 0 || f.kubePort == 0 {
		return ""
	}
	return net.JoinHostPort(kubeBind, strconv.Itoa(f.kubePort))
}

// InClusterAddr returns host:port for in-cluster clients.
func (t Target) InClusterAddr() string {
	return net.JoinHostPort(t.InClusterHost(), strconv.Itoa(t.ServicePort))
}

// Forwarder maintains one host-to-Service tunnel.
type Forwarder struct {
	target   Target
	bindAddr string
	// kube runs kubectl against the Target's namespace, with the
	// kubeconfig New was given and kubectl's default context.
	kube *k8s.Runner
	// kubeconfig is New's, for the in-process tunnel to a pod (direct.go);
	// noDirect is set once the API server refused its protocol, and the
	// tunnel is kubectl's from then on.
	kubeconfig string
	noDirect   bool

	mu sync.Mutex
	// proc is the running kubectl port-forward.
	proc     k8s.Process
	hostPort int
	// kubePort is where kubectl itself listens on 127.0.0.1, and guard
	// or gate is the proxy on hostPort in front of it (gate6 on [::1] for
	// Loopback6).
	kubePort int
	// held is the listener that keeps a host port New chose free until
	// the tunnel binds it (release): closed at once, as freePort's are,
	// the port stays free for minutes while the cluster starts, and any
	// process may take it meanwhile. Main run 45147981577: a restarted
	// instance's forward:memorystore found its chosen 127.0.0.1:38031
	// another process's, on all of its retries, and the instance failed
	// to start (Docker publishes kind's API server, and kubectl
	// port-forward binds, on random ports from the same ephemeral range).
	held  net.Listener
	guard *guardProxy
	gate  *tcpGate
	gate6 *tcpGate
	// claimed is whether the fixed host port was claimed in the range.
	claimed bool
	done    chan struct{}
	// cancelSupervisor stops the goroutine that re-establishes the tunnel,
	// and supervisorDone is closed when it has stopped: Stop waits for it,
	// so nothing of a stopped tunnel runs on after Stop returns.
	cancelSupervisor context.CancelFunc
	supervisorDone   chan struct{}
	// restarts counts re-establishments, so a flapping backend is visible
	// rather than merely survivable.
	restarts int
	// pod is the pod the tunnel is bound to, "" for the Service fallback;
	// containers are its container IDs at bind time, so a restarted
	// container or a recreated sandbox (a node restart, #566) is noticed
	// though the pod's name is unchanged; stderr is kubectl's, for the
	// words behind a failure.
	pod        string
	containers string
	stderr     *syncBuffer
	// handshake, when set, is what a launch must also pass: see
	// SetHandshake.
	handshake Handshake

	// Logf, when set, receives one line per exit and re-establishment, so a
	// diagnose bundle says what the tunnel did (#526).
	Logf func(format string, args ...any)
	// Observe, when set before Start, is told about each request a Guarded
	// tunnel carries (observe.go, #1267). An unguarded tunnel copies bytes
	// and sees no request.
	Observe func(Call)
	// Local, when set before Start, is asked about each HTTP request (not
	// gRPC) a Guarded tunnel carries, after its Host and Origin checks; a
	// handler it returns serves the request in place of the backend. bq
	// sends BigQuery Data Transfer calls to BigQuery's address (#1948).
	Local func(*http.Request) http.Handler
	// Refuse, when set before Start, is asked as each connection reaches
	// a Gated tunnel's host address: true closes it at once.
	Refuse func() bool
}

// New returns a Forwarder for one target.
//
// When HostPort is 0 a free port is reserved immediately rather than at Start.
// Callers need the host address *before* the backend is deployed: a backend
// that advertises a download URL must be told the address its clients will
// use, and that cannot be discovered after the fact without replacing the pod
// and breaking this very tunnel.
func New(target Target, kubeconfig, bindAddr string) *Forwarder {
	if bindAddr == "" {
		bindAddr = "127.0.0.1"
	}
	f := &Forwarder{target: target, bindAddr: bindAddr, kube: k8s.New(kubeconfig, "", target.Namespace), kubeconfig: kubeconfig}
	f.hostPort = target.HostPort
	f.claim()
	if f.hostPort == 0 {
		if p, l, err := reservePort(bindAddr); err == nil {
			f.hostPort, f.held = p, l
		}
	}
	// Always loopback, whatever the bind: only the proxy dials it.
	if p, err := freePort(kubeBind); err == nil {
		f.kubePort = p
	}
	return f
}

// Adopt takes over the host port another Forwarder reserved (New with
// HostPort 0), with its listener, for a tunnel to that port: the port
// passes from one to the other without ever being free, where releasing
// it for this one to bind left a moment in which another process could
// (#2376). A no-op when from holds nothing or holds another port.
func (f *Forwarder) Adopt(from *Forwarder) {
	from.mu.Lock()
	held, port := from.held, from.hostPort
	if held != nil && port == f.target.HostPort {
		from.held = nil
	}
	from.mu.Unlock()
	if held == nil || port != f.target.HostPort {
		return
	}
	f.mu.Lock()
	old := f.held
	f.held = held
	f.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// claim keeps a fixed host port in the instance's range from being handed
// to anything else while the tunnel has it: a resource's port, restored
// from its state by a later `up` (portrange.Claim; Stop frees it).
func (f *Forwarder) claim() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.target.HostPort != 0 && !f.claimed {
		f.claimed = portrange.Claim(f.target.HostPort)
	}
}

// kubeBind is where kubectl listens behind a guarded tunnel.
const kubeBind = "127.0.0.1"

// Handshake is one real exchange in the backend's own protocol through
// addr, the tunnel's address: a login and a query for a database.
type Handshake func(ctx context.Context, addr string) error

// SetHandshake makes the tunnel count as up only once h succeeds through
// it, at Start and at every re-establishment (#1262). Carrying a TCP
// connection is not serving one: after stop and up, MySQL's tunnel
// carried a connection, `up` reported ready, and the first client's
// handshake ended in EOF. A launch whose handshake fails is torn down and
// tried again, binding the pod that is there by then, and Start gives up
// after HandshakeWait with the protocol's own words. Call it before Start.
func (f *Forwarder) SetHandshake(h Handshake) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handshake = h
}

func (f *Forwarder) Name() string {
	if f.target.Label != "" {
		return "forward:" + f.target.Label
	}
	return "forward:" + f.target.Name
}

// HostAddr returns the resolved host address, or "" before Start.
func (f *Forwarder) HostAddr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostPort == 0 {
		return ""
	}
	return net.JoinHostPort(f.bindAddr, strconv.Itoa(f.hostPort))
}

// InClusterAddr returns the address in-cluster clients must use.
func (f *Forwarder) InClusterAddr() string { return f.target.InClusterAddr() }

// Start establishes the tunnel and keeps it established.
//
// Readiness is confirmed by connecting, not by assuming the child process is
// ready — kubectl prints its "Forwarding from" line before the listener is
// necessarily usable.
//
// The tunnel is then supervised. `kubectl port-forward` binds one pod. When
// that pod goes away (a crash, an OOM kill, an eviction, a rollout) kubectl
// does not exit on its own: it keeps listening, fails the next connection's
// stream, and exits only then (#526, measured). Without supervision the host
// endpoint CloudBurrow told the developer to use stays dead for the life of
// the instance while the cluster looks perfectly healthy. So the supervisor
// watches the bound pod as well as the process, binds only a Ready pod when
// it re-establishes, and counts a tunnel as up only once a connection
// through it is carried, not merely accepted.
func (f *Forwarder) Start(ctx context.Context) error {
	f.claim() // again, after a Stop
	// A pod first, waiting a little for one to be Ready: a tunnel bound to
	// the Service cannot be watched, so a pod restart behind it is noticed
	// only by a failed connection (#526). The Service is the fallback when
	// none is Ready in time, as it was before.
	deadline := time.Now().Add(startPodWait)
	// A backend that carries but does not serve yet is waited for longer:
	// it is starting, and a pod is bound (#1262).
	serveDeadline := time.Now().Add(HandshakeWait)
	var err error
	for {
		err = f.launch(ctx, true)
		if err == nil || !(errors.Is(err, errNoReadyPod) || errors.Is(err, ErrForwardFailed)) {
			break
		}
		if errors.Is(err, errNotServing) {
			if time.Now().After(serveDeadline) {
				err = fmt.Errorf("tunnel %s did not serve within %s: %w", f.Name(), HandshakeWait, err)
				break
			}
		} else if time.Now().After(deadline) {
			if errors.Is(err, errNoReadyPod) {
				err = f.launch(ctx, false)
			}
			break
		}
		// A launch that bound a Ready pod and did not carry is the same
		// wait as no Ready pod: after stop and up the kubelet recreates
		// every pod's sandbox while the pod keeps its name and, for a
		// moment, its Ready condition (#566), and the next launch finds
		// the pod that is actually there (#572).
		if errors.Is(err, ErrForwardFailed) {
			f.logf("tunnel %s: %v; retrying", f.Name(), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if err != nil {
		return err
	}
	// The proxy serves on the reservation itself, when there is one: the
	// host port passes to it without a moment in which it is free.
	f.mu.Lock()
	public := net.JoinHostPort(f.bindAddr, strconv.Itoa(f.hostPort))
	held := f.held
	f.held = nil
	f.mu.Unlock()
	if f.target.Guarded {
		g, err := startObservedGuardFunc(public, held, f.kubeAddr, f.logf, f.Observe, f.Local)
		if err != nil {
			f.stopProcess(context.Background())
			return fmt.Errorf("%w: listen on %s: %w", ErrForwardFailed, public, err)
		}
		f.mu.Lock()
		f.guard = g
		f.mu.Unlock()
	} else {
		var refuse func() bool
		if f.target.Gated {
			refuse = f.Refuse
		}
		wait := upstreamWait
		if f.target.ResetWhileDown {
			wait = 0
		}
		g, err := startGate(public, held, f.kubeAddr, refuse, wait)
		if err != nil {
			f.stopProcess(context.Background())
			return fmt.Errorf("%w: listen on %s: %w", ErrForwardFailed, public, err)
		}
		var g6 *tcpGate
		if f.target.Loopback6 && f.bindAddr == "127.0.0.1" {
			public6 := net.JoinHostPort("::1", strconv.Itoa(f.hostPort))
			// As kubectl's own "127.0.0.1,::1" did, a host without [::1]
			// keeps the IPv4 listener.
			if g6, err = startGate(public6, nil, f.kubeAddr, refuse, wait); err != nil {
				f.logf("tunnel %s: no listener on %s: %v", f.Name(), public6, err)
			}
		}
		f.mu.Lock()
		f.gate, f.gate6 = g, g6
		f.mu.Unlock()
	}
	f.mu.Lock()
	bound := f.pod
	f.mu.Unlock()
	if bound == "" {
		f.logf("tunnel %s: bound to the Service, no Ready pod to bind; a pod restart is noticed only by a failed connection", f.Name())
	} else {
		f.logf("tunnel %s: bound to pod/%s", f.Name(), bound)
	}

	// The supervisor outlives the start context on purpose: ctx here bounds
	// startup, while supervision must last until Stop.
	superCtx, cancel := context.WithCancel(context.Background())
	superDone := make(chan struct{})
	f.mu.Lock()
	f.cancelSupervisor, f.supervisorDone = cancel, superDone
	f.mu.Unlock()
	go func() {
		defer close(superDone)
		f.supervise(superCtx)
	}()
	return nil
}

// launch starts one kubectl process bound to a Ready pod and proves the
// tunnel carries a connection before reporting it up.
//
// requirePod refuses the Service fallback: after a restart the Service
// would resolve to whichever pod kubectl finds, Ready or not, and a tunnel
// bound to a pod that is not listening accepts connections it cannot serve.
func (f *Forwarder) launch(ctx context.Context, requirePod bool) error {
	f.mu.Lock()
	hostPort, kubePort := f.hostPort, f.kubePort
	f.mu.Unlock()
	if hostPort == 0 {
		p, l, err := reservePort(f.bindAddr)
		if err != nil {
			return fmt.Errorf("%w: reserve host port: %w", ErrForwardFailed, err)
		}
		hostPort = p
		f.mu.Lock()
		f.held = l
		f.mu.Unlock()
	}
	// kubectl listens on its own loopback port, behind the proxy.
	if kubePort == 0 {
		p, err := freePort(kubeBind)
		if err != nil {
			return fmt.Errorf("%w: reserve kubectl port: %w", ErrForwardFailed, err)
		}
		kubePort = p
	}
	listenAddr, listenPort := kubeBind, kubePort

	// A Ready pod that is not being deleted, never one on its way out
	// (#381); the Service only at first start, when none can be resolved.
	resource, remote, pod := f.forwardTarget(ctx)
	if requirePod && pod == "" {
		return errNoReadyPod
	}
	spec := fmt.Sprintf("%d:%d", listenPort, remote)
	errOut := &syncBuffer{}
	proc, err := f.portForward(listenAddr, resource, listenPort, remote, spec, errOut)
	if err != nil {
		return fmt.Errorf("%w: start kubectl port-forward: %w", ErrForwardFailed, err)
	}

	done := make(chan struct{})
	go func() { _ = proc.Wait(); close(done) }()

	containers := ""
	if pod != "" {
		containers, _ = f.podIdentity(ctx, pod)
	}
	f.mu.Lock()
	f.proc, f.hostPort, f.kubePort, f.done, f.stderr, f.pod, f.containers = proc, hostPort, kubePort, done, errOut, pod, containers
	f.mu.Unlock()

	addr := net.JoinHostPort(listenAddr, strconv.Itoa(listenPort))
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			f.repickRefusedKubePort(errOut)
			f.directRefused(proc)
			return fmt.Errorf("%w: kubectl exited: %s", ErrForwardFailed, errOut.tail())
		case <-ctx.Done():
			f.stopProcess(context.Background())
			return ctx.Err()
		default:
		}
		err := f.carries(addr, errOut)
		f.directRefused(proc)
		if err == nil {
			// A listener on addr that is not this kubectl's is another
			// process's: a tunnel through it carries someone else's traffic.
			if msg, refused := errOut.listenRefused(); refused {
				f.stopProcess(context.Background())
				f.repickRefusedKubePort(errOut)
				return fmt.Errorf("%w: %s is another process's: %s", ErrForwardFailed, addr, msg)
			}
			return f.serves(ctx, addr)
		} else if !errors.Is(err, errNotListening) {
			f.stopProcess(context.Background())
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	f.stopProcess(context.Background())
	return fmt.Errorf("%w: %s never accepted a connection: %s", ErrForwardFailed, addr, errOut.tail())
}

// portForward starts the tunnel's process: in process for a pod
// (direct.go, #2521), where a connection the backend resets ends alone,
// and kubectl port-forward for the Service fallback, or without a
// kubeconfig.
func (f *Forwarder) portForward(listenAddr, resource string, listenPort, remote int, spec string, errOut io.Writer) (k8s.Process, error) {
	f.mu.Lock()
	noDirect := f.noDirect
	f.mu.Unlock()
	if pod, ok := strings.CutPrefix(resource, "pod/"); ok && directForward && f.kubeconfig != "" && !noDirect {
		cfg, err := directRESTConfig(f.kubeconfig, "")
		if err == nil {
			return startDirect(cfg, f.target.Namespace, pod, listenAddr, listenPort, remote, errOut)
		}
		f.logf("tunnel %s: %v; using kubectl port-forward", f.Name(), err)
	}
	return f.kube.PortForward(listenAddr, resource, spec, io.Discard, errOut)
}

// directRefused turns the in-process tunnel off for this Forwarder when
// the API server would not carry its session, so the next launch is
// kubectl's.
func (f *Forwarder) directRefused(proc k8s.Process) {
	if !directUnsupported(proc) {
		return
	}
	f.mu.Lock()
	f.noDirect = true
	f.mu.Unlock()
	f.logf("tunnel %s: the API server refused the in-process port-forward; using kubectl port-forward", f.Name())
}

// repickRefusedKubePort gives a guarded tunnel a new kubectl port when
// kubectl could not bind its own: the port is only the guard's upstream, so
// another process holding it need not stop the tunnel for good. The guard
// reads the port on each request (kubeAddr). A published hostPort is kept:
// clients were told it.
func (f *Forwarder) repickRefusedKubePort(errOut *syncBuffer) {
	if _, refused := errOut.listenRefused(); !refused {
		return
	}
	p, err := freePort(kubeBind)
	if err != nil {
		return
	}
	f.mu.Lock()
	old := f.kubePort
	f.kubePort = p
	f.mu.Unlock()
	// Back to the range: another process holds it now, and the allocator
	// tries a port before handing it out again.
	portrange.Free(old)
	f.logf("tunnel %s: kubectl could not listen on %d; using %d", f.Name(), old, p)
}

// kubeAddr is where kubectl listens behind the guard.
func (f *Forwarder) kubeAddr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return net.JoinHostPort(kubeBind, strconv.Itoa(f.kubePort))
}

// carries opens one connection through the tunnel and holds it briefly:
// kubectl opens the stream to the pod on accept, and reports on stderr when
// the pod refuses or is gone. A listener that accepts is not a tunnel that
// carries (#526): every restart failure in CI had kubectl accepting
// connections whose streams never answered.
func (f *Forwarder) carries(addr string, errOut *syncBuffer) error {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return errNotListening
	}
	defer c.Close()
	deadline := time.Now().Add(streamCheck)
	for time.Now().Before(deadline) {
		if msg, bad := errOut.streamError(); bad {
			return fmt.Errorf("%w: the tunnel accepts but does not carry: %s", ErrForwardFailed, msg)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// serves runs the handshake, when there is one, through a tunnel that
// carries, and tears the tunnel down when it fails: a stream bound to a
// sandbox that is gone hangs rather than fails (#566), so the next launch
// binds afresh rather than this one being tried again.
func (f *Forwarder) serves(ctx context.Context, addr string) error {
	f.mu.Lock()
	h := f.handshake
	f.mu.Unlock()
	if h == nil {
		return nil
	}
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	err := h(hctx, addr)
	cancel()
	if err == nil {
		return nil
	}
	f.stopProcess(context.Background())
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", errNotServing, err)
}

// HandshakeWait is how long Start waits for a tunnel with a handshake to
// serve, from its first launch: a database recovering its data after a
// restart takes seconds, and this bounds one that never will.
var HandshakeWait = 3 * time.Minute

// handshakeTimeout bounds one handshake: a login answers in milliseconds,
// and one through a stale stream never does.
var handshakeTimeout = 5 * time.Second

// streamCheck is how long a probe connection waits for kubectl to report a
// failed stream before the tunnel counts as carrying.
var streamCheck = 750 * time.Millisecond

var (
	errNotListening = errors.New("not listening yet")
	errNoReadyPod   = errors.New("no Ready pod to bind")
	// errNotServing is a tunnel that carries a connection on which the
	// handshake failed. It is an ErrForwardFailed, retried as one.
	errNotServing = fmt.Errorf("%w: the backend does not serve through the tunnel yet", ErrForwardFailed)
)

// startPodWait is how long Start waits for a Ready pod before binding the
// Service instead.
var startPodWait = 15 * time.Second

// podWatch is how often the supervisor checks that the bound pod still
// exists. kubectl does not exit when its idle pod is deleted: it notices
// on the next connection, fails it, and exits then (#526). Watching the
// pod replaces the tunnel within this interval instead of on a client's
// failure.
var podWatch = 3 * time.Second

// supervise re-establishes the tunnel whenever kubectl exits, and whenever
// the pod it is bound to is gone or terminating.
//
// The same host port is reused, because the address was already printed, may
// already be in an application's configuration, and for storage was baked into
// the backend's advertised download URL. Reconnecting on a different port
// would be a different kind of broken.
func (f *Forwarder) supervise(ctx context.Context) {
	ticker := time.NewTicker(podWatch)
	defer ticker.Stop()
	for {
		f.mu.Lock()
		done, pod, containers, errOut := f.done, f.pod, f.containers, f.stderr
		f.mu.Unlock()
		if done == nil {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-done:
			f.logf("tunnel %s: kubectl exited: %s; re-establishing", f.Name(), errOut.tail())
		case <-ticker.C:
			if pod == "" {
				continue
			}
			alive, now := f.podAlive(ctx, pod)
			switch {
			case !alive:
				f.logf("tunnel %s: pod/%s is gone; re-establishing", f.Name(), pod)
			case containers == "" && now != "":
				// The launch could not read the pod's containers (an API
				// server under load): the first identity read since is the
				// baseline, or no container restart behind this tunnel
				// would ever be noticed (#2991).
				f.mu.Lock()
				if f.pod == pod && f.containers == "" {
					f.containers = now
				}
				f.mu.Unlock()
				continue
			case containers != "" && now != "" && now != containers && !sameSandbox(containers, now):
				// The pod is back with new containers: a crash, or the node
				// restarting under `stop`/`up` (#566). The stream to the old
				// ones hangs rather than fails, so nothing else would notice.
				f.logf("tunnel %s: pod/%s restarted its containers; re-establishing", f.Name(), pod)
			case containers != "" && now != "" && now != containers:
				// Some of its containers restarted and another kept running,
				// so the pod's sandbox, and its network, are the ones the
				// tunnel is bound to: a connection made since reaches the
				// new container, and replacing the tunnel would end it
				// (#1136: an append through a new connection just after the
				// BigQuery front restarted alone ended EOF when kubectl was
				// killed under it). The new identity is the baseline.
				f.logf("tunnel %s: pod/%s restarted some of its containers in place; the tunnel is kept", f.Name(), pod)
				f.mu.Lock()
				if f.pod == pod && f.containers == containers {
					f.containers = now
				}
				f.mu.Unlock()
				continue
			default:
				continue
			}
			f.stopProcess(ctx)
		}

		// Retry until the backend comes back: at once, then every half
		// second while no pod is Ready, backing off only on a launch that
		// failed for another reason, so a backend that never returns does
		// not spin and a restart never costs a client its deadline. The
		// port is refused while this runs, which a client retries; the old
		// tunnel would have accepted and hung. Behind a guard the port
		// stays open and the proxy answers 502, or UNAVAILABLE to gRPC,
		// the code gRPC clients treat as retryable.
		backoff := time.Duration(0)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			err := f.launch(ctx, true)
			if err == nil {
				f.mu.Lock()
				f.restarts++
				n, bound := f.restarts, f.pod
				f.mu.Unlock()
				f.logf("tunnel %s: re-established to pod/%s (restart %d)", f.Name(), bound, n)
				break
			}
			if errors.Is(err, errNoReadyPod) {
				backoff = 500 * time.Millisecond
				continue
			}
			f.logf("tunnel %s: %v", f.Name(), err)
			if backoff == 0 {
				backoff = 500 * time.Millisecond
			} else if backoff < 4*time.Second {
				backoff *= 2
			}
		}
	}
}

// podAlive reports whether the bound pod exists and is not terminating, and
// its container identity now. A failed lookup (an API server under load)
// counts as alive and unchanged: a tunnel is replaced on evidence, not on a
// timeout.
func (f *Forwarder) podAlive(ctx context.Context, pod string) (alive bool, containers string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := f.kube.Get(ctx, "pod", pod, "json")
	if err != nil {
		if k8s.IsNotFound(err) {
			return false, ""
		}
		return true, ""
	}
	p, ok := parsePod([]byte(out))
	if !ok {
		return true, ""
	}
	return p.Metadata.DeletionTimestamp == nil, p.identity()
}

// podIdentity is the pod's container IDs, joined, as bound.
func (f *Forwarder) podIdentity(ctx context.Context, pod string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := f.kube.Get(ctx, "pod", pod, "json")
	if err != nil {
		return "", err
	}
	p, ok := parsePod([]byte(out))
	if !ok {
		return "", errors.New("unreadable pod")
	}
	return p.identity(), nil
}

type podJSON struct {
	Metadata struct {
		DeletionTimestamp *time.Time `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		ContainerStatuses []struct {
			Name        string `json:"name"`
			ContainerID string `json:"containerID"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

func parsePod(b []byte) (podJSON, bool) {
	var p podJSON
	if json.Unmarshal(b, &p) != nil {
		return p, false
	}
	return p, true
}

// sameSandbox reports whether a pod kept its sandbox from one container
// identity (identity), was, to the next, now: some container has the same
// ID in both. A
// new sandbox (the node restarted, #566) starts every container again, so
// one that kept its ID means only the others restarted, in the same
// network namespace, which kubectl's streams still reach. A pod of one
// container cannot tell, and counts as a new sandbox.
func sameSandbox(was, now string) bool {
	ids := map[string]bool{}
	for _, c := range strings.Split(was, ",") {
		if c != "" {
			ids[c] = true
		}
	}
	for _, c := range strings.Split(now, ",") {
		if ids[c] {
			return true
		}
	}
	return false
}

// identity is the container IDs, in name order; "" while none is running.
func (p podJSON) identity() string {
	var ids []string
	for _, c := range p.Status.ContainerStatuses {
		if c.ContainerID != "" {
			ids = append(ids, c.Name+"="+c.ContainerID)
		}
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

func (f *Forwarder) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

// syncBuffer is kubectl's stderr, readable while the process writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// tail is the last line, the one that says why.
func (s *syncBuffer) tail() string {
	lines := strings.Split(strings.TrimSpace(s.String()), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// streamError reports kubectl's own words for a stream it could not open.
func (s *syncBuffer) streamError() (string, bool) {
	for _, line := range strings.Split(s.String(), "\n") {
		if strings.Contains(line, "error forwarding port") || strings.Contains(line, "lost connection to pod") {
			return strings.TrimSpace(line), true
		}
	}
	return "", false
}

// Running reports whether the tunnel's process is up right now.
//
// Readiness latched at startup answers "did this ever work", which is a
// different question from the one a dashboard is asked. A tunnel whose pod
// went away is not ready, however well it started.
func (f *Forwarder) Running() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.proc == nil || f.done == nil {
		return false
	}
	select {
	case <-f.done:
		// The supervisor has not re-established it yet.
		return false
	default:
		return true
	}
}

// Restarts reports how many times the tunnel has been re-established.
//
// Surviving a restart and never noticing one are different states, and a
// backend that flaps should be visible as flapping.
func (f *Forwarder) Restarts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restarts
}

// Stop tears the tunnel down.
//
// Supervision is cancelled first: otherwise killing kubectl would look like
// the pod dying and the supervisor would immediately rebuild the tunnel we are
// trying to remove.
func (f *Forwarder) Stop(ctx context.Context) error {
	f.release()
	f.mu.Lock()
	cancel, superDone := f.cancelSupervisor, f.supervisorDone
	f.cancelSupervisor, f.supervisorDone = nil, nil
	f.mu.Unlock()
	if cancel != nil {
		cancel()
		// The supervisor may be mid-relaunch; let it notice the cancel and
		// return before its process is killed under it.
		select {
		case <-superDone:
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	err := f.stopProcess(ctx)
	f.mu.Lock()
	g, gate, gate6 := f.guard, f.gate, f.gate6
	f.guard, f.gate, f.gate6 = nil, nil, nil
	// kubectl is gone, so its port goes back to the range; a Start after
	// this one picks another. The host port goes back as its listener
	// closes, unless it is a fixed one.
	kubePort := f.kubePort
	f.kubePort = 0
	claimed := f.claimed
	f.claimed = false
	f.mu.Unlock()
	portrange.Free(kubePort)
	if claimed {
		portrange.Free(f.target.HostPort)
	}
	g.close()
	gate.close()
	gate6.close()
	return err
}

// stopProcess kills the current kubectl without touching supervision, so that
// a failed launch can clean up after itself and still be retried.
func (f *Forwarder) stopProcess(ctx context.Context) error {
	f.mu.Lock()
	proc, done := f.proc, f.done
	f.proc = nil
	f.mu.Unlock()

	if proc == nil {
		return nil
	}
	_ = proc.Kill()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	return nil
}

// freePort is a port for kubectl to bind on bindAddr (portrange.Pick):
// from the instance's range when it has one, else the OS's choice, and
// never one handed out already and not freed: two tunnels given one
// kubectl port carried each other's traffic (main CI run 44326182935: a
// Datastore client's "frame too large, note that the frame header looked
// like an HTTP/1.1 header").
func freePort(bindAddr string) (int, error) { return portrange.Pick(bindAddr) }

// Release frees the host port New chose and holds, for a caller that took
// the Forwarder only to reserve a port (HostAddr) and binds it through
// another: until then the port is held, and no other process, kubectl
// included, can listen on it. Start and Stop release it themselves; a no-op
// once released.
func (f *Forwarder) Release() { f.release() }

// release closes the listener holding the host port New chose, so the
// tunnel can bind it; a no-op once released.
func (f *Forwarder) release() {
	f.mu.Lock()
	l := f.held
	f.held = nil
	f.mu.Unlock()
	if l != nil {
		_ = l.Close()
	}
}

// reservePort is a port bound on bindAddr, from the instance's range when
// it has one: the listener is returned open, and is what the tunnel's
// proxy serves on. A resource's tunnel keeps its port across restarts of
// the instance, so it is taken from the top of the range
// (portrange.ReserveKept).
func reservePort(bindAddr string) (int, net.Listener, error) { return portrange.ReserveKept(bindAddr) }

// listenRefused reports kubectl's own words for a port it could not bind.
func (s *syncBuffer) listenRefused() (string, bool) {
	for _, line := range strings.Split(s.String(), "\n") {
		if strings.Contains(line, "unable to listen on") {
			return strings.TrimSpace(line), true
		}
	}
	return "", false
}
