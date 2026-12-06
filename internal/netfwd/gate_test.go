package netfwd

import (
	"bufio"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// echoServer answers each line with the same line.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

func echoes(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte("ping\n")); err != nil {
		return false
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	return err == nil && line == "ping\n"
}

// TestGateRefusesOnlyWhileRefuseSaysSo (#1524): the gate copies each
// connection to its upstream, closes the ones that arrive while Refuse
// says no, keeps a connection made before it said no, and the upstream
// (InternalAddr's) is reachable throughout.
func TestGateRefusesOnlyWhileRefuseSaysSo(t *testing.T) {
	up := echoServer(t)
	var refuse atomic.Bool
	g, err := startGate("127.0.0.1:0", nil, func() string { return up }, refuse.Load, upstreamWait)
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	addr := g.ln.Addr().String()
	if !echoes(addr) {
		t.Fatal("the gate did not carry a connection while it allowed them")
	}
	kept, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer kept.Close()
	time.Sleep(50 * time.Millisecond)
	refuse.Store(true)
	if echoes(addr) {
		t.Fatal("the gate carried a connection while Refuse said no")
	}
	if !echoes(up) {
		t.Fatal("the upstream stopped answering")
	}
	_ = kept.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := kept.Write([]byte("still\n")); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(kept).ReadString('\n'); err != nil || line != "still\n" {
		t.Fatalf("a connection made before Refuse said no was dropped: %q %v", line, err)
	}
	refuse.Store(false)
	if !echoes(addr) {
		t.Fatal("the gate did not carry a connection once Refuse allowed it again")
	}
}

// TestGateCloseDropsItsConnections: close stops the listener and every
// connection through it.
func TestGateCloseDropsItsConnections(t *testing.T) {
	up := echoServer(t)
	g, err := startGate("127.0.0.1:0", nil, func() string { return up }, nil, upstreamWait)
	if err != nil {
		t.Fatal(err)
	}
	addr := g.ln.Addr().String()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("x\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(c).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	g.close()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("a connection through a closed gate was kept")
	}
	if _, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
		t.Fatal("a closed gate still listens")
	}
}

// TestGateServesOnTheReservation (#1524): a gate given the listener New
// reserved the host port with serves on it, so the published port is never
// free for another process between the reservation and the gate.
func TestGateServesOnTheReservation(t *testing.T) {
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	go func() {
		for {
			c, err := up.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("hi"))
			_ = c.Close()
		}
	}()
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g, err := startGate("unused", held, func() string { return up.Addr().String() }, nil, upstreamWait)
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	c, err := net.Dial("tcp", held.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b, _ := io.ReadAll(c)
	if string(b) != "hi" {
		t.Errorf("through the reservation: %q", b)
	}
}

// TestGateHoldsOrResetsWhileTheTunnelIsDown: with nothing listening
// behind it, the gate holds a connection until the tunnel is back
// (upstreamWait, #2521) and then carries it; with ResetWhileDown's wait
// of 0 it closes the connection at once, so a health check sees the
// backend down rather than riding through its restart (main CI
// 47593152474, TestMemorystoreValkeyReaderAndFailover).
func TestGateHoldsOrResetsWhileTheTunnelIsDown(t *testing.T) {
	// A port nothing listens on, until the tunnel comes back on it.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	down := probe.Addr().String()
	_ = probe.Close()

	reset, err := startGate("127.0.0.1:0", nil, func() string { return down }, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reset.close()
	start := time.Now()
	c, err := net.Dial("tcp", reset.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if n, err := c.Read(make([]byte, 1)); err == nil || n != 0 {
		t.Errorf("ResetWhileDown: read %d bytes, %v; want the connection closed", n, err)
	}
	c.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("ResetWhileDown: the connection was closed after %v; want at once", d)
	}

	held, err := startGate("127.0.0.1:0", nil, func() string { return down }, nil, upstreamWait)
	if err != nil {
		t.Fatal(err)
	}
	defer held.close()
	done := make(chan bool, 1)
	go func() { done <- echoes(held.ln.Addr().String()) }()
	time.Sleep(300 * time.Millisecond)
	back, err := net.Listen("tcp", down)
	if err != nil {
		t.Skipf("the down port was taken meanwhile: %v", err)
	}
	defer back.Close()
	go func() {
		for {
			c, err := back.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	if !<-done {
		t.Error("the held connection was not carried once the tunnel was back")
	}
}
