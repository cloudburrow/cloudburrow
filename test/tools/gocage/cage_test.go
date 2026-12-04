package main

import (
	"bufio"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildCage builds this command into a temporary directory, or is
// GOCAGE_TEST_BINARY, a build for a host without go.
func buildCage(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("GOCAGE_TEST_BINARY"); p != "" {
		return p
	}
	bin := filepath.Join(t.TempDir(), "gocage")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// TestCageBlocksAndCounts puts the block round this test binary's helper
// (TestCageHelper) on a Linux host where it can (cgroup v2, iptables, root
// or sudo -n: ci.yml's runners), and checks that the helper reaches a
// loopback listener, that a name resolves to the sink's 198.18.0.1, and
// that a connection to a TEST-NET address and the lookup are each logged
// and fail the run. No Google host is named: the escape probe with
// Google's own clients is test/compat's TestGoClientsBlockedAtTheNetworkLayer2389.
func TestCageBlocksAndCounts(t *testing.T) {
	if why := unavailable(); why != "" {
		t.Skipf("no block on this host: %s", why)
	}
	bin := buildCage(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("loopback\n"))
			c.Close()
		}
	}()
	args := []string{"-mode", "require"}
	if p := os.Getenv("GOCAGE_TEST_SINK"); p != "" {
		args = append(args, "-sink", p)
	}
	cmd := exec.Command(bin, append(args, "--", os.Args[0], "-test.run=^TestCageHelper$", "-test.v")...)
	cmd.Env = append(os.Environ(), "GOCAGE_HELPER=1", "GOCAGE_HELPER_LOOPBACK="+ln.Addr().String(), "HTTPS_PROXY=http://127.0.0.1:1")
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if code := exitCode(err); code != 1 {
		t.Errorf("the cage exited %d, want 1: the helper passed, and its attempts off the machine fail the run", code)
	}
	for _, want := range []string{
		"--- PASS: TestCageHelper",
		"gocage: a process of",
		"EGRESS tcp 198.51.100.7:443",
		"EGRESS dns cage-probe.example type 1",
		"EGRESS udp 4 bytes from ",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the output has no %q", want)
		}
	}
	// The host's own name is the machine: answered, never counted.
	if host, err := os.Hostname(); err == nil && host != "" {
		short, _, _ := strings.Cut(strings.ToLower(host), ".")
		if strings.Contains(strings.ToLower(string(out)), "egress dns "+short) {
			t.Errorf("the lookup of the host's own name %s was counted as an attempt off the machine", host)
		}
	}
}

// TestCageHelper is what TestCageBlocksAndCounts runs in the cage.
func TestCageHelper(t *testing.T) {
	if os.Getenv("GOCAGE_HELPER") != "1" {
		t.Skip("run by TestCageBlocksAndCounts, in the cage")
	}
	if p := os.Getenv("HTTPS_PROXY"); p != "" {
		t.Errorf("HTTPS_PROXY=%s went into the cage", p)
	}
	if os.Getenv(envLogPath) == "" {
		t.Errorf("%s is not set in the cage", envLogPath)
	}
	if gp := os.Getenv("GOPROXY"); !strings.HasPrefix(gp, "http://127.0.0.1:") {
		t.Errorf("GOPROXY=%q, want the relay's", gp)
	}
	c, err := net.DialTimeout("tcp", os.Getenv("GOCAGE_HELPER_LOOPBACK"), 5*time.Second)
	if err != nil {
		t.Fatalf("the loopback is not reachable from the cage: %v", err)
	}
	line, _ := bufio.NewReader(c).ReadString('\n')
	c.Close()
	if line != "loopback\n" {
		t.Errorf("the loopback listener said %q", line)
	}
	// The host's own name resolves to the host, not the sink (selfArg).
	if host, err := os.Hostname(); err == nil && host != "" {
		if a, err := net.LookupHost(host); err != nil || len(a) == 0 || a[0] == "198.18.0.1" {
			t.Errorf("the host's own name %s resolved to %v (%v), want the host's address", host, a, err)
		}
	}
	addrs, err := net.LookupHost("cage-probe.example")
	if err != nil || len(addrs) == 0 || addrs[0] != "198.18.0.1" {
		t.Errorf("cage-probe.example resolved to %v (%v), want the sink's 198.18.0.1", addrs, err)
	}
	// Refused: the sink takes the connection and closes it unread.
	if c, err := net.DialTimeout("tcp", "198.51.100.7:443", 5*time.Second); err == nil {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if n, _ := c.Read(make([]byte, 1)); n != 0 {
			t.Error("198.51.100.7:443 answered from inside the cage")
		}
		c.Close()
	}
	if u, err := net.Dial("udp", "198.51.100.7:9"); err == nil {
		_, _ = u.Write([]byte("cage"))
		u.Close()
	}
	time.Sleep(500 * time.Millisecond)
}

// TestWithoutTheBlock: where the block cannot be put up, -mode require runs
// nothing and fails, and -mode auto runs the command as it is, saying so.
func TestWithoutTheBlock(t *testing.T) {
	if unavailable() == "" {
		t.Skip("the block can be put up on this host")
	}
	bin := buildCage(t)
	marker := filepath.Join(t.TempDir(), "ran")
	out, err := exec.Command(bin, "-mode", "require", "--", "sh", "-c", "touch "+marker).CombinedOutput()
	if code := exitCode(err); code != 125 {
		t.Errorf("-mode require exited %d, want 125:\n%s", code, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("-mode require ran the command without the block")
	}
	out, err = exec.Command(bin, "--", "sh", "-c", "touch "+marker+"; exit 3").CombinedOutput()
	if code := exitCode(err); code != 3 {
		t.Errorf("-mode auto exited %d, want the command's 3:\n%s", code, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error("-mode auto did not run the command")
	}
	if !strings.Contains(string(out), "no network-layer block on this host") {
		t.Errorf("-mode auto did not say the block is missing:\n%s", out)
	}
}
