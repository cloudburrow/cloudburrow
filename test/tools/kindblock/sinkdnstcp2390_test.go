package main

import (
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestSinkLogsATCPConnectionToPort53WithNoQuery (#2390): kindblock runs the
// sink with -dns-tcp, so every TCP connection to port 53 off the node is
// read as DNS. One that carries no query (HTTP to 8.8.8.8:53, or nothing)
// was refused unlogged, and check could not count it. It is now logged as
// a dns-tcp line, as catchTCP logs a connection, and a real query over TCP
// is still logged by its name alone.
func TestSinkLogsATCPConnectionToPort53WithNoQuery(t *testing.T) {
	dir := t.TempDir()
	bin := os.Getenv("KINDBLOCK_TEST_SINK") // a prebuilt linux sink
	if bin == "" {
		if runtime.GOOS != "linux" {
			t.Skip("the sink is Linux's (SO_MARK): run on Linux, or with KINDBLOCK_TEST_SINK in a Linux container")
		}
		bin = filepath.Join(dir, "sink")
		build := exec.Command("go", "build", "-o", bin, "../../compat/testdata/egress/sink")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build the sink: %v\n%s", err, out)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dnsAddr := l.Addr().String()
	l.Close()
	logPath, ready := filepath.Join(dir, "egress.log"), filepath.Join(dir, "ready")
	sink := exec.Command(bin, "-log", logPath, "-ready", ready, "-dns-listen", dnsAddr, "-dns-tcp", "-log-from",
		"-tcp-listen", "127.0.0.1:0", "-udp-listen", "127.0.0.1:0")
	if err := sink.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Process.Kill(); _ = sink.Wait() })
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the sink did not start")
		}
	}
	readLog := func() string {
		time.Sleep(200 * time.Millisecond)
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// A query over TCP: logged by its name, with no dns-tcp line.
	c, err := net.Dial("tcp", dnsAddr)
	if err != nil {
		t.Fatal(err)
	}
	q := []byte{0x12, 0x34, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, p := range strings.Split("oauth2.googleapis.com", ".") {
		q = append(q, byte(len(p)))
		q = append(q, p...)
	}
	q = append(q, 0, 0, 1, 0, 1)
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(q))), q...)); err != nil {
		t.Fatal(err)
	}
	var n [2]byte
	if _, err := c.Read(n[:]); err != nil {
		t.Fatalf("no answer over TCP: %v", err)
	}
	c.Close()
	if log := readLog(); !strings.Contains(log, "EGRESS dns oauth2.googleapis.com type 1") || strings.Contains(log, "EGRESS dns-tcp") {
		t.Fatalf("a query over TCP is not logged by its name alone:\n%s", log)
	}

	// HTTP to port 53, and a connection that sends nothing: one line each.
	for _, send := range []string{"GET / HTTP/1.1\r\nHost: 8.8.8.8\r\n\r\n", ""} {
		c, err := net.Dial("tcp", dnsAddr)
		if err != nil {
			t.Fatal(err)
		}
		if send != "" {
			_, _ = c.Write([]byte(send))
		}
		_ = c.(*net.TCPConn).CloseWrite()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Read(n[:])
		c.Close()
	}
	log := readLog()
	if got := strings.Count(log, "EGRESS dns-tcp "); got != 2 {
		t.Fatalf("%d dns-tcp lines for two connections that carried no query, want 2:\n%s", got, log)
	}
	if !strings.Contains(log, "EGRESS dns-tcp ? from 127.0.0.1") && !strings.Contains(log, "EGRESS dns-tcp 127.0.0.1:") {
		t.Errorf("the dns-tcp lines name neither the original destination nor the source:\n%s", log)
	}
}
