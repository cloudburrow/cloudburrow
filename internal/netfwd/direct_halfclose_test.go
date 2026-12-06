package netfwd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	xwebsocket "golang.org/x/net/websocket"
	"k8s.io/client-go/rest"
)

// containerdPortForward serves the portforward subresource as containerd's
// CRI streaming server does (internal/cri/streamingserver/portforward and
// server/sandbox_portforward_linux.go, v2.2): wsstream over
// golang.org/x/net/websocket, one frame per message, the port first on
// each channel; then two copies between the data channel and a connection
// to the backend, and when either copy ends, a second's grace for the
// other before the backend connection and the session are closed. The v4
// protocol has no half-close, so the copy to the backend ends only when
// the session does; and containerd never half-closes the backend
// connection. A copy's error goes on the error channel, in the streaming
// server's words, before the session closes.
func containerdPortForward(t *testing.T, backend string) *httptest.Server {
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

			// The data channel's read side: what the client sends, until
			// the session ends.
			pr, pw := io.Pipe()
			go func() {
				for {
					var msg []byte
					if err := xwebsocket.Message.Receive(ws, &msg); err != nil {
						_ = pw.Close()
						return
					}
					if len(msg) > 1 && msg[0] == dataChannel {
						if _, err := pw.Write(msg[1:]); err != nil {
							return
						}
					}
				}
			}()
			defer pr.Close()
			stream := writerFunc(func(b []byte) (int, error) {
				if err := send(dataChannel, b); err != nil {
					return 0, err
				}
				return len(b), nil
			})

			fail := func(err error) {
				_ = send(errorChannel, []byte(fmt.Sprintf("error forwarding port %d to pod node-0, uid : failed to execute portforward in network namespace %q: %v", port, "/var/run/netns/cni-test", err)))
			}
			conn, err := net.Dial("tcp4", backend)
			if err != nil {
				fail(fmt.Errorf("failed to connect to localhost:%d inside namespace %q, IPv4: %v IPv6 <nil> ", port, "sandbox", err))
				return
			}
			defer conn.Close()
			errCh := make(chan error, 2)
			go func() {
				_, err := io.Copy(stream, conn)
				errCh <- err
			}()
			go func() {
				_, err := io.Copy(conn, pr)
				errCh <- err
			}()
			errFwd := <-errCh
			select {
			case e := <-errCh:
				if errFwd == nil {
					errFwd = e
				}
			case <-time.After(time.Second):
			}
			if errFwd != nil {
				fail(errFwd)
			}
		},
	})
	t.Cleanup(srv.Close)
	return srv
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// serveBackend runs handle on every connection to a new loopback
// listener.
func serveBackend(t *testing.T, handle func(c *net.TCPConn)) string {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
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
				handle(c)
			}()
		}
	}()
	return ln.Addr().String()
}

// startHalfCloseTunnel starts an in-process tunnel to backend through
// containerdPortForward, and, when the test ends, checks that killing it
// leaves none of its goroutines behind.
func startHalfCloseTunnel(t *testing.T, backend string) (addr string, stderr *syncBuffer, exited <-chan struct{}) {
	t.Helper()
	srv := containerdPortForward(t, backend)
	local, err := freePort(kubeBind)
	if err != nil {
		t.Fatal(err)
	}
	stderr = &syncBuffer{}
	proc, err := startDirect(&rest.Config{Host: srv.URL}, "ns", "node-0", kubeBind, local, 6379, stderr)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = proc.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = proc.Kill()
		<-done
		noTunnelGoroutines(t)
	})
	return net.JoinHostPort(kubeBind, strconv.Itoa(local)), stderr, done
}

// noTunnelGoroutines fails the test when a goroutine of an in-process
// tunnel is still running a few seconds after every tunnel was killed.
func noTunnelGoroutines(t *testing.T) {
	t.Helper()
	var stacks string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		buf := make([]byte, 1<<20)
		stacks = string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, "netfwd.(*directProcess)") {
			return
		}
	}
	var leaked []string
	for _, g := range strings.Split(stacks, "\n\n") {
		if strings.Contains(g, "netfwd.(*directProcess)") {
			leaked = append(leaked, g)
		}
	}
	t.Errorf("%d in-process tunnel goroutines outlived the tunnel:\n%s", len(leaked), strings.Join(leaked, "\n\n"))
}

func pattern(n, seed int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*7 + seed) % 251)
	}
	return b
}

func dialTunnel(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial the tunnel: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	return c.(*net.TCPConn)
}

// A client that half-closes once it has sent its request reads the whole
// answer (#2537), however long the pod takes to send it: the tunnel gave
// the pod one second from the client's half-close and then ended the
// session, cutting short an answer still arriving, where a TCP connection
// (and the backend directly) carries it to its end. The answer here takes
// about one and a half seconds, in pieces of more than a frame's 32 KiB.
func TestDirectTunnelHalfClosedClientReadsTheWholeAnswer(t *testing.T) {
	const pieces, piece = 48, 33 * 1024
	want := pattern(pieces*piece, 3)
	backend := serveBackend(t, func(c *net.TCPConn) {
		line := make([]byte, 4)
		if _, err := io.ReadFull(c, line); err != nil || string(line) != "GET\n" {
			return
		}
		for i := 0; i < pieces; i++ {
			if _, err := c.Write(want[i*piece : (i+1)*piece]); err != nil {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
	})
	addr, stderr, exited := startHalfCloseTunnel(t, backend)
	c := dialTunnel(t, addr)
	if _, err := io.WriteString(c, "GET\n"); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read %d of %d bytes, then %v (stderr %q)", len(got), len(want), err, stderr.String())
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("read %d bytes in %v after the half-close, want all %d, unchanged (stderr %q)", len(got), time.Since(start), len(want), stderr.String())
	}
	select {
	case <-exited:
		t.Fatalf("the tunnel ended: %s", stderr.String())
	default:
	}
}

// A backend that closes first: the client reads everything it sent, then
// EOF (not a reset), and can send right up to the close.
func TestDirectTunnelBackendClosesFirst(t *testing.T) {
	want := pattern(200*1024+17, 5)
	got := make(chan []byte, 1)
	backend := serveBackend(t, func(c *net.TCPConn) {
		line := make([]byte, 6)
		if _, err := io.ReadFull(c, line); err != nil {
			got <- nil
			return
		}
		got <- line
		_, _ = c.Write(want)
	})
	addr, stderr, _ := startHalfCloseTunnel(t, backend)
	for i := 0; i < 3; i++ {
		c := dialTunnel(t, addr)
		if _, err := io.WriteString(c, "HELLO\n"); err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(c)
		if err != nil {
			t.Fatalf("connection %d: read %d bytes, then %v; want the answer, then EOF (stderr %q)", i, len(b), err, stderr.String())
		}
		if !bytes.Equal(b, want) {
			t.Fatalf("connection %d: read %d bytes, want all %d, unchanged", i, len(b), len(want))
		}
		if line := <-got; string(line) != "HELLO\n" {
			t.Fatalf("connection %d: the backend read %q", i, line)
		}
		c.Close()
	}
	if s := stderr.String(); strings.Contains(s, "error occurred") {
		t.Errorf("a clean close reported an error: %q", s)
	}
}

// Megabytes both ways at once, in writes larger than a frame, with the
// client half-closing while the backend's echo is still on its way: every
// byte arrives, in order, in each direction, then EOF.
func TestDirectTunnelLargeTransfersBothWaysAcrossAHalfClose(t *testing.T) {
	const n = 3<<20 + 12345
	backend := serveBackend(t, func(c *net.TCPConn) {
		// Echo exactly n bytes, then close.
		_, _ = io.CopyN(c, c, n)
	})
	addr, stderr, _ := startHalfCloseTunnel(t, backend)
	for i := 0; i < 2; i++ {
		c := dialTunnel(t, addr)
		want := pattern(n, i)
		werr := make(chan error, 1)
		go func() {
			// Writes of 100 KiB: each spans several of the tunnel's 32 KiB
			// messages.
			for off := 0; off < n; off += 100 * 1024 {
				end := min(off+100*1024, n)
				if _, err := c.Write(want[off:end]); err != nil {
					werr <- err
					return
				}
			}
			werr <- c.CloseWrite()
		}()
		got, err := io.ReadAll(c)
		if err != nil {
			t.Fatalf("connection %d: read %d of %d bytes, then %v (stderr %q)", i, len(got), n, err, stderr.String())
		}
		if err := <-werr; err != nil {
			t.Fatalf("connection %d: write: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("connection %d: read %d bytes back, want all %d, unchanged", i, len(got), n)
		}
		c.Close()
	}
}

// A client half-closes and the backend, waiting for an EOF the v4
// protocol cannot carry, sends nothing: the session ends once the pod has
// been silent for directHalfCloseIdle (just over the second containerd
// itself gives the other direction), and the backend's connection is
// closed, rather than both waiting for ever.
func TestDirectTunnelHalfClosedSilentPodEnds(t *testing.T) {
	closed := make(chan error, 1)
	backend := serveBackend(t, func(c *net.TCPConn) {
		b, err := io.ReadAll(c)
		if err == nil && string(b) != "QUIT\n" {
			err = fmt.Errorf("read %q", b)
		}
		closed <- err
	})
	addr, stderr, exited := startHalfCloseTunnel(t, backend)
	c := dialTunnel(t, addr)
	if _, err := io.WriteString(c, "QUIT\n"); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	b, err := io.ReadAll(c)
	if err != nil || len(b) != 0 {
		t.Fatalf("read %q, %v; want EOF", b, err)
	}
	if d := time.Since(start); d < directHalfCloseIdle/2 || d > 5*time.Second {
		t.Errorf("EOF after %v, want about %v", d, directHalfCloseIdle)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("the backend: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the backend's connection was not closed")
	}
	select {
	case <-exited:
		t.Fatalf("the tunnel ended: %s", stderr.String())
	default:
	}
}

// What the pod reports on the error channel is surfaced, in kubectl's
// words, also for a session the client half-closed: a backend that resets
// the connection after part of its answer. The client reads that part,
// and the tunnel goes on (the error is about the one connection).
func TestDirectTunnelSurfacesPodErrorsAfterAHalfClose(t *testing.T) {
	partial := pattern(40*1024, 9)
	backend := serveBackend(t, func(c *net.TCPConn) {
		line := make([]byte, 4)
		if _, err := io.ReadFull(c, line); err != nil {
			return
		}
		_, _ = c.Write(partial)
		time.Sleep(200 * time.Millisecond)
		_ = c.SetLinger(0) // a reset, not a FIN
	})
	addr, stderr, exited := startHalfCloseTunnel(t, backend)
	c := dialTunnel(t, addr)
	if _, err := io.WriteString(c, "GET\n"); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(c)
	if !bytes.Equal(got, partial) {
		t.Errorf("read %d bytes, want the %d the backend sent before its reset", len(got), len(partial))
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "an error occurred forwarding 6379") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	s := stderr.String()
	if !strings.Contains(s, "an error occurred forwarding 6379: error forwarding port 6379 to pod node-0") || !strings.Contains(s, "connection reset by peer") {
		t.Fatalf("stderr %q does not carry the pod's error", s)
	}
	select {
	case <-exited:
		t.Fatalf("the tunnel ended on a connection-scoped error: %s", s)
	default:
	}
	// The next connection is carried.
	c2 := dialTunnel(t, addr)
	if _, err := io.WriteString(c2, "GET\n"); err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(c2); !bytes.Equal(got, partial) {
		t.Errorf("the next connection read %d bytes, want %d", len(got), len(partial))
	}
}
