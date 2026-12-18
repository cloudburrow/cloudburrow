package main

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// TestDrainedNodeAddressLeadsToItsReplacement3109 (#3109): a retired
// cluster node's address carries each connection to the node it drains
// to, at that node's tunnel address, until the drain ends; then it
// refuses, and the connections it carried are closed.
func TestDrainedNodeAddressLeadsToItsReplacement3109(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// The new node: a line echo server where its tunnel would listen.
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { up.Close() })
	go func() {
		for {
			c, err := up.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					_, _ = c.Write([]byte("new:" + l))
				}
			}()
		}
	}()
	upPort := up.Addr().(*net.TCPAddr).Port
	p := &memorystoreProvisioner{bg: ctx, tunnels: map[string]*netfwd.Forwarder{
		"new": netfwd.New(netfwd.Target{Name: "new", HostPort: upPort}, "", "127.0.0.1"),
	}}
	// The old node's address, free again once its tunnel stopped.
	hold, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	old := hold.Addr().String()
	hold.Close()

	const drain = 700 * time.Millisecond
	p.drainTo("old", "new", []string{old}, drain)
	start := time.Now()
	c, err := net.Dial("tcp", old)
	if err != nil {
		t.Fatalf("the old node's address refuses during the drain: %v", err)
	}
	defer c.Close()
	r := bufio.NewReader(c)
	if _, err := c.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	if got, err := r.ReadString('\n'); err != nil || got != "new:ping\n" {
		t.Fatalf("through the old node's address = %q, %v; want the new node's answer", got, err)
	}

	// After the drain: refused, and the carried connection closed.
	time.Sleep(time.Until(start.Add(drain + 300*time.Millisecond)))
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := r.ReadString('\n'); err == nil {
		t.Error("a connection carried during the drain is still open after it")
	}
	if c2, err := net.DialTimeout("tcp", old, time.Second); err == nil {
		c2.Close()
		t.Errorf("the old node's address %s still accepts after the drain", old)
	}
}

// TestDrainedNodePortStaysTheRanges3109 (#3109, #2376): a drained node's
// port, the instance's from its range, is held from the range for the
// drain, so nothing else is handed it, and given back when the drain ends.
func TestDrainedNodePortStaysTheRanges3109(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// A range of one free loopback port: the node's.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	// A fresh allocator, as `up` starts with (#3183): the port is one of
	// the OS's, and earlier tests of this process that took a port with
	// no range configured (portrange.Pick, netfwd's freePort) leave the
	// one the OS chose marked in use for good, which Configure keeps. When
	// the OS hands this test such a port again, it was in use before the
	// drain and stayed so after it.
	portrange.Reset()
	portrange.Configure(portrange.Range{Lo: port, Hi: port}, nil)
	t.Cleanup(portrange.Reset)
	if u := portrange.Usage(); u.Free != 1 {
		t.Fatalf("before the drain the range %s is not all free: %+v", u.Range, u)
	}
	p := &memorystoreProvisioner{bg: ctx, tunnels: map[string]*netfwd.Forwarder{}}

	const drain = 500 * time.Millisecond
	p.drainTo("old", "new", []string{net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}, drain)
	if portrange.Claim(port) {
		t.Fatalf("port %d was free in the range during the drain", port)
	}
	if _, err := portrange.Pick("127.0.0.1"); err == nil {
		t.Errorf("the range handed out a port during the drain; its one port %d is the drained node's", port)
	}
	deadline := time.Now().Add(drain + 3*time.Second)
	for !portrange.Claim(port) {
		if time.Now().After(deadline) {
			t.Fatalf("port %d was not given back to the range after the drain", port)
		}
		time.Sleep(20 * time.Millisecond)
	}
	portrange.Free(port)
}
