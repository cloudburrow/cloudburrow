package netfwd

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	xwebsocket "golang.org/x/net/websocket"
	"k8s.io/client-go/rest"
)

// tlsOnlyBackend is a server that, like a TLS-only Memorystore node, resets
// a connection whose first byte is not a TLS handshake record's (0x16), and
// otherwise answers "hello" and echoes each line.
func tlsOnlyBackend(t *testing.T) *net.TCPListener {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.AcceptTCP()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				b, err := r.ReadByte()
				if err != nil {
					return
				}
				if b != 0x16 {
					_ = c.SetLinger(0) // a reset, not a FIN
					return
				}
				_, _ = io.WriteString(c, "hello\n")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					_, _ = io.WriteString(c, line)
				}
			}()
		}
	}()
	return ln
}

// fakeKubeletPortForward serves the pod portforward subresource as the
// kubelet's streaming server does over a WebSocket (v4.channel.k8s.io),
// connecting each session to backend, and reporting on the error channel,
// in the kubelet's words, a connection the backend reset.
func fakeKubeletPortForward(t *testing.T, backend string, sessions *int, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	up := websocket.Upgrader{Subprotocols: []string{portForwardProtocol}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api/v1/namespaces/ns/pods/node-0/portforward") {
			http.NotFound(w, r)
			return
		}
		port, err := strconv.Atoi(r.URL.Query().Get("ports"))
		if err != nil {
			http.Error(w, "ports", http.StatusBadRequest)
			return
		}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		mu.Lock()
		*sessions++
		mu.Unlock()
		var pb [2]byte
		binary.LittleEndian.PutUint16(pb[:], uint16(port))
		var wmu sync.Mutex
		send := func(ch byte, b []byte) error {
			wmu.Lock()
			defer wmu.Unlock()
			return ws.WriteMessage(websocket.BinaryMessage, append([]byte{ch}, b...))
		}
		_ = send(dataChannel, pb[:])
		_ = send(errorChannel, pb[:])
		pc, err := net.Dial("tcp", backend)
		if err != nil {
			_ = send(errorChannel, []byte(fmt.Sprintf("error forwarding port %d to pod node-0, uid : %v", port, err)))
			return
		}
		defer pc.Close()
		go func() {
			for {
				_, msg, err := ws.ReadMessage()
				if err != nil {
					_ = pc.(*net.TCPConn).CloseWrite()
					return
				}
				if len(msg) > 1 && msg[0] == dataChannel {
					if _, err := pc.Write(msg[1:]); err != nil {
						return
					}
				}
			}
		}()
		buf := make([]byte, 4096)
		for {
			n, err := pc.Read(buf)
			if n > 0 {
				if send(dataChannel, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					_ = send(errorChannel, []byte(fmt.Sprintf("error forwarding port %d to pod node-0, uid : failed to execute portforward in network namespace: %v", port, err)))
				}
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A connection the backend resets ends alone (#2521): kubectl
// port-forward ended the whole tunnel on it, so the TLS clients that came
// next were reset before any ServerHello, and so was every client
// connected at the time. Through the in-process tunnel the connection
// made before the reset goes on, and every connection made after it is
// carried at once.
func TestDirectTunnelSurvivesAConnectionTheBackendResets(t *testing.T) {
	backend := tlsOnlyBackend(t)
	var mu sync.Mutex
	sessions := 0
	srv := fakeKubeletPortForward(t, backend.Addr().String(), &sessions, &mu)
	local, err := freePort(kubeBind)
	if err != nil {
		t.Fatal(err)
	}
	stderr := &syncBuffer{}
	proc, err := startDirect(&rest.Config{Host: srv.URL}, "ns", "node-0", kubeBind, local, 6379, stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Kill()
	exited := make(chan struct{})
	go func() { _ = proc.Wait(); close(exited) }()
	addr := net.JoinHostPort(kubeBind, strconv.Itoa(local))

	tlsClient := func() (net.Conn, *bufio.Reader) {
		t.Helper()
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial the tunnel: %v", err)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Write([]byte{0x16}); err != nil {
			t.Fatalf("write: %v", err)
		}
		r := bufio.NewReader(c)
		if line, err := r.ReadString('\n'); err != nil || line != "hello\n" {
			t.Fatalf("a TLS client's first answer = %q, %v; want the server's hello (stderr: %s)", line, err, stderr.String())
		}
		return c, r
	}
	// A client connected before the reset.
	before, beforeR := tlsClient()
	defer before.Close()

	// A plain-TCP client: the backend resets it, and the client sees its
	// connection end with nothing read.
	plain, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = plain.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(plain, "PING\r\n")
	if b, err := io.ReadAll(plain); len(b) != 0 {
		t.Errorf("the plain client read %q, %v; want its connection ended", b, err)
	}
	plain.Close()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "connection reset by peer") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(stderr.String(), "connection reset by peer") {
		t.Fatalf("the pod's reset was not reported: %q", stderr.String())
	}

	// The tunnel is still up, and carries the next clients at once.
	select {
	case <-exited:
		t.Fatalf("the tunnel ended on a reset connection: %s", stderr.String())
	default:
	}
	for i := 0; i < 5; i++ {
		c, _ := tlsClient()
		c.Close()
	}
	// The client from before the reset is still connected.
	if _, err := io.WriteString(before, "still there\n"); err != nil {
		t.Fatalf("the earlier client's write: %v", err)
	}
	if line, err := beforeR.ReadString('\n'); err != nil || line != "still there\n" {
		t.Fatalf("the earlier client read %q, %v after the reset; want its echo", line, err)
	}
	mu.Lock()
	n := sessions
	mu.Unlock()
	if n != 7 {
		t.Errorf("%d port-forward sessions, want one per connection (7)", n)
	}
}

// An error from the pod side that is not about the one connection ends
// the tunnel, as kubectl's did, so the supervisor binds again; and a port
// already taken is refused in kubectl's words, which launch reads.
func TestDirectTunnelEndsOnAPodError(t *testing.T) {
	// Nothing listens at the backend's address: the pod refuses.
	var mu sync.Mutex
	sessions := 0
	srv := fakeKubeletPortForward(t, refusingAddr(t), &sessions, &mu)
	local, err := freePort(kubeBind)
	if err != nil {
		t.Fatal(err)
	}
	stderr := &syncBuffer{}
	proc, err := startDirect(&rest.Config{Host: srv.URL}, "ns", "node-0", kubeBind, local, 6379, stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Kill()
	exited := make(chan struct{})
	go func() { _ = proc.Wait(); close(exited) }()
	c, err := net.DialTimeout("tcp", net.JoinHostPort(kubeBind, strconv.Itoa(local)), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case <-exited:
	case <-time.After(refusalWait):
		t.Fatalf("the tunnel did not end on a refused stream: %s", stderr.String())
	}
	if msg, bad := stderr.streamError(); !bad {
		t.Errorf("stderr %q has no failed stream for launch to read", stderr.String())
	} else if !strings.Contains(msg, "connection refused") {
		t.Errorf("failed stream %q, want the pod's words", msg)
	}

	// A port another process holds.
	held, err := net.Listen("tcp", net.JoinHostPort(kubeBind, "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := held.Addr().(*net.TCPAddr).Port
	stderr2 := &syncBuffer{}
	proc2, err := startDirect(&rest.Config{Host: srv.URL}, "ns", "node-0", kubeBind, port, 6379, stderr2)
	if err != nil {
		t.Fatal(err)
	}
	if proc2.Wait() == nil {
		t.Error("a tunnel on a taken port did not fail")
	}
	// The supervisor may Kill a tunnel that never listened: a no-op, where
	// it panicked closing the ended tunnel again (#3107).
	_ = proc2.Kill()
	if proc2.Wait() == nil {
		t.Error("a tunnel on a taken port did not fail after Kill")
	}
	if _, refused := stderr2.listenRefused(); !refused {
		t.Errorf("stderr %q does not say the port was taken", stderr2.String())
	}
}

// refusalWait is how long a tunnel has to end on a stream the pod refused:
// the session's handshake, which directDialTimeout bounds, and then the
// pod's refusal, which ends the tunnel at once. Under -race on a loaded
// runner the whole takes milliseconds; the bound is what the tunnel
// guarantees, not a guess at the runner's speed (#3107).
var refusalWait = directDialTimeout + 5*time.Second

// refusingAddr is a loopback address that refuses every connection, and
// that stays so while the test runs: the local end of a connection the
// test holds, which listens on nothing, and whose port the OS hands no
// other socket bound to port 0 while it is in use. A port listened on and
// closed again was free for any process to take, other test binaries
// running beside this one included, before the fake kubelet dialed it; the
// kubelet's dial was then taken, not refused, and the tunnel rightly
// carried the session on (#3107).
func refusingAddr(t *testing.T) string {
	t.Helper()
	addr, _ := holdRefusingAddr(t)
	return addr
}

// holdRefusingAddr is refusingAddr, and release, which frees the port for
// a listener of the test's own.
func holdRefusingAddr(t *testing.T) (addr string, release func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	client, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	var once sync.Once
	release = func() {
		once.Do(func() {
			// The server's end closes first, so the time-wait is its
			// port's and not addr's.
			if server != nil {
				_ = server.Close()
			}
			_ = client.Close()
		})
	}
	t.Cleanup(release)
	addr = client.LocalAddr().String()
	if c, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
		c.Close()
		t.Fatalf("%s took a connection; want it refused", addr)
	} else if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("a connection to %s: %v; want it refused", addr, err)
	}
	return addr, release
}

// A refusal the pod reports after the client reset its connection still
// ends the tunnel (#3107). The session closed at once on a local reset, so
// a refusal that had not arrived by then was lost, and the tunnel stayed
// up on a pod that refuses: a client that gives up on a connection (a TCP
// probe, a timeout) kept the supervisor from ever binding again. The fake
// kubelet holds its refusal until the tunnel has closed the session, which
// the old tunnel did on the reset, or until well after the reset; the
// tunnel now waits for the pod's verdict, as kubectl waits for the error
// stream's end, so the refusal reaches it in every interleaving.
func TestDirectTunnelEndsOnARefusalAfterTheClientReset(t *testing.T) {
	saved := directHalfCloseIdle
	directHalfCloseIdle = time.Minute // only the pod's refusal ends the wait
	t.Cleanup(func() { directHalfCloseIdle = saved })
	reset := make(chan struct{})
	sessionClosed := make(chan struct{}, 1)
	up := websocket.Upgrader{Subprotocols: []string{portForwardProtocol}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}()
		var pb [2]byte
		binary.LittleEndian.PutUint16(pb[:], 6379)
		_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{dataChannel}, pb[:]...))
		_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{errorChannel}, pb[:]...))
		<-reset
		select {
		case <-closed:
			// The tunnel gave the session up before the pod's verdict.
			sessionClosed <- struct{}{}
			return
		case <-time.After(200 * time.Millisecond):
		}
		_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{errorChannel}, "error forwarding port 6379 to pod node-0, uid : failed to execute portforward in network namespace: dial tcp4 127.0.0.1:6379: connect: connection refused"...))
	}))
	t.Cleanup(srv.Close)
	local, err := freePort(kubeBind)
	if err != nil {
		t.Fatal(err)
	}
	stderr := &syncBuffer{}
	proc, err := startDirect(&rest.Config{Host: srv.URL}, "ns", "node-0", kubeBind, local, 6379, stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Kill()
	exited := make(chan struct{})
	go func() { _ = proc.Wait(); close(exited) }()
	c, err := net.DialTimeout("tcp", net.JoinHostPort(kubeBind, strconv.Itoa(local)), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// The client resets as soon as it is connected, whether or not the
	// session is open yet: the fake holds its refusal until after the
	// reset either way.
	_ = c.(*net.TCPConn).SetLinger(0)
	_ = c.Close()
	close(reset)
	select {
	case <-exited:
	case <-sessionClosed:
		t.Fatalf("the session was closed on the client's reset, before the pod's refusal: %s", stderr.String())
	case <-time.After(refusalWait):
		t.Fatalf("the tunnel did not end on a refusal after the client's reset: %s", stderr.String())
	}
	if msg, bad := stderr.streamError(); !bad {
		t.Errorf("stderr %q has no failed stream for launch to read", stderr.String())
	} else if !strings.Contains(msg, "connection refused") {
		t.Errorf("failed stream %q, want the pod's words", msg)
	}
}

func TestConnectionScoped(t *testing.T) {
	for msg, want := range map[string]bool{
		"error forwarding port 6379 to pod p, uid : failed to execute portforward in network namespace: read tcp4 127.0.0.1:1->127.0.0.1:6379: read: connection reset by peer": true,
		"error forwarding port 6379 to pod p, uid : write tcp4 127.0.0.1:1->127.0.0.1:6379: write: broken pipe":                                                                true,
		"error forwarding port 6379 to pod p, uid : failed to execute portforward in network namespace: dial tcp4 127.0.0.1:6379: connect: connection refused":                 false,
		"failed to find sandbox \"abc\" in store: not found": false,
	} {
		if got := connectionScoped(msg); got != want {
			t.Errorf("connectionScoped(%q) = %v, want %v", msg, got, want)
		}
	}
}

// An API server that will not upgrade the session (an older one, or one
// without the kubelet's WebSocket protocol) marks the tunnel unsupported,
// and the Forwarder goes back to kubectl; a pod that is gone (404) does not.
func TestDirectTunnelRefusedUpgradeIsUnsupported(t *testing.T) {
	for status, want := range map[int]bool{http.StatusBadRequest: true, http.StatusNotFound: false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", status)
		}))
		local, err := freePort(kubeBind)
		if err != nil {
			t.Fatal(err)
		}
		stderr := &syncBuffer{}
		proc, err := startDirect(&rest.Config{Host: srv.URL}, "ns", "node-0", kubeBind, local, 6379, stderr)
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.DialTimeout("tcp", net.JoinHostPort(kubeBind, strconv.Itoa(local)), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = proc.Wait()
		c.Close()
		srv.Close()
		if got := directUnsupported(proc); got != want {
			t.Errorf("HTTP %d: unsupported = %v, want %v (stderr %q)", status, got, want, stderr.String())
		}
		f := New(Target{Name: "x", Namespace: "ns", ServicePort: 1}, "/nonexistent/kubeconfig", "")
		f.directRefused(proc)
		if f.noDirect != want {
			t.Errorf("HTTP %d: noDirect = %v, want %v", status, f.noDirect, want)
		}
		f.Release()
	}
}

// echoBackend echoes every byte it reads.
func echoBackend(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln
}

// streamingServerPortForward serves the portforward subresource as the
// kubelet's, and containerd's, streaming server does: through
// golang.org/x/net/websocket and wsstream, which takes each WebSocket
// frame for a whole message (websocket.Message.Receive reads one frame)
// and its first byte for the channel. A message the client split into
// frames reaches it as several messages, the later ones on whatever
// channel their first byte names.
func streamingServerPortForward(t *testing.T, backend string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(xwebsocket.Server{
		Handshake: func(c *xwebsocket.Config, r *http.Request) error {
			for _, p := range c.Protocol {
				if p == portForwardProtocol {
					c.Protocol = []string{p}
					return nil
				}
			}
			return errors.New("no supported protocol")
		},
		Handler: func(ws *xwebsocket.Conn) {
			defer ws.Close()
			port, _ := strconv.Atoi(ws.Request().URL.Query().Get("ports"))
			var pb [2]byte
			binary.LittleEndian.PutUint16(pb[:], uint16(port))
			var wmu sync.Mutex
			send := func(ch byte, b []byte) error {
				wmu.Lock()
				defer wmu.Unlock()
				return xwebsocket.Message.Send(ws, append([]byte{ch}, b...))
			}
			_ = send(dataChannel, pb[:])
			_ = send(errorChannel, pb[:])
			pc, err := net.Dial("tcp", backend)
			if err != nil {
				_ = send(errorChannel, []byte(err.Error()))
				return
			}
			defer pc.Close()
			go func() {
				for {
					var msg []byte
					if err := xwebsocket.Message.Receive(ws, &msg); err != nil {
						_ = pc.(*net.TCPConn).CloseWrite()
						return
					}
					if len(msg) > 1 && msg[0] == dataChannel {
						if _, err := pc.Write(msg[1:]); err != nil {
							return
						}
					}
				}
			}()
			buf := make([]byte, 32*1024)
			for {
				n, err := pc.Read(buf)
				if n > 0 && send(dataChannel, buf[:n]) != nil {
					return
				}
				if err != nil {
					return
				}
			}
		},
	})
	t.Cleanup(srv.Close)
	return srv
}

// Every write of the local side reaches the pod whole (#2521): the
// streaming server takes one WebSocket frame for one message, so a
// message split into frames lost its later frames, or put them on the
// error channel, and the client waited for an answer to bytes the backend
// never got (Cloud SQL's users.insert of an IAM service account, a
// Memorystore cluster's slot migration: reads timed out).
func TestDirectTunnelCarriesLargeWritesWhole(t *testing.T) {
	backend := echoBackend(t)
	srv := streamingServerPortForward(t, backend.Addr().String())
	local, err := freePort(kubeBind)
	if err != nil {
		t.Fatal(err)
	}
	stderr := &syncBuffer{}
	proc, err := startDirect(&rest.Config{Host: srv.URL}, "ns", "node-0", kubeBind, local, 5432, stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Kill()
	c, err := net.DialTimeout("tcp", net.JoinHostPort(kubeBind, strconv.Itoa(local)), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	want := make([]byte, 1<<20)
	for i := range want {
		want[i] = byte(i % 251)
	}
	go func() { _, _ = c.Write(want) }()
	got := make([]byte, len(want))
	if n, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read %d of %d bytes back through the tunnel: %v (stderr %q)", n, len(want), err, stderr.String())
	}
	if string(got) != string(want) {
		t.Fatal("the bytes read back differ from those written")
	}
}

// A PodDialer's connection carries bytes to the pod's port and back, each
// over a session of its own (#3374).
func TestPodDialerCarries(t *testing.T) {
	backend := echoBackend(t)
	srv := streamingServerPortForward(t, backend.Addr().String())
	d := &PodDialer{cfg: &rest.Config{Host: srv.URL}}
	for i := 0; i < 2; i++ {
		c, err := d.Dial(context.Background(), "ns", "ws-0", 22)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		want := []byte(fmt.Sprintf("SSH-2.0-test-%d\r\n", i))
		go func() { _, _ = c.Write(want) }()
		got := make([]byte, len(want))
		if _, err := io.ReadFull(c, got); err != nil || string(got) != string(want) {
			t.Fatalf("read %q %v", got, err)
		}
		_ = c.Close()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.Dial(ctx, "ns", "ws-0", 22); err == nil {
		t.Fatal("a cancelled dial connected")
	}
}
