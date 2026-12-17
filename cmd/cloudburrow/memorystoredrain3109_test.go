package main

import (
	"bufio"
	"context"
	"net"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/netfwd"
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
