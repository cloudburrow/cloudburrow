//go:build compat

package compat

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// loopbackNetwork is internalNetwork for an instance port bound on the
// host's loopback alone, such as Cloud Storage's, a forward to its
// in-cluster server (forward:storage). internalNetwork's relay dials the
// kind network's gateway on Docker Engine, where `up` relays only the
// services it publishes to the cluster (cmd/cloudburrow/clusterhost.go):
// nothing listens there at Cloud Storage's port, and the relay's close of
// an accepted connection reached the SDK as a reset (#2623, run
// 47749768980). Docker Desktop's host.docker.internal is the host's
// loopback, which is why it passed on a Mac.
//
// This is the tools container's design (toolscontainer_test.go): a
// listener of the test process's own, on Docker's default bridge gateway
// (Linux) or the loopback (Docker Desktop), carries a connection to addr
// and nowhere else, and only one that names this call's token; the relay is
// the one container on both the default bridge and the internal network,
// where it is host.docker.internal. A container on the network reaches addr
// and nothing else: no other host port, no internet and no Google. It
// returns the network's name.
func loopbackNetwork(t *testing.T, ctx context.Context, relayImage, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	arch, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker version: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(loopbackRelaySource), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module relay\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(ctx, "go", "build", "-o", "relay", ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0", "GOFLAGS=")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the relay: %v\n%s", err, b)
	}

	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(tok)
	hostIP := "127.0.0.1"
	if runtime.GOOS == "linux" {
		if hostIP, err = bridgeGatewayIP(ctx); err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(hostIP, "0"))
	if err != nil {
		t.Fatalf("listen on %s for the relay: %v", hostIP, err)
	}
	var (
		mu      sync.Mutex
		refused []string
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
				r := bufio.NewReader(c)
				line, err := r.ReadString('\n')
				if err != nil || strings.TrimSpace(line) != "CBRELAY "+token {
					mu.Lock()
					refused = append(refused, c.RemoteAddr().String())
					mu.Unlock()
					return
				}
				_ = c.SetReadDeadline(time.Time{})
				u, err := net.Dial("tcp", addr)
				if err != nil {
					return
				}
				defer u.Close()
				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(u, r)
					if tc, ok := u.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
					done <- struct{}{}
				}()
				go func() {
					_, _ = io.Copy(c, u)
					if tc, ok := c.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
					done <- struct{}{}
				}()
				<-done
				<-done
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		if len(refused) > 0 {
			t.Errorf("the relay's host end refused connections without the token, from %s", strings.Join(refused, ", "))
		}
	})
	_, muxPort, _ := net.SplitHostPort(ln.Addr().String())

	suffix := fmt.Sprint(time.Now().UnixNano() % 1e9)
	network, relay := "cb-net-"+suffix, "cb-relay-"+suffix
	if b, err := exec.CommandContext(ctx, "docker", "network", "create", "--internal", network).CombinedOutput(); err != nil {
		t.Fatalf("create the internal network: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
	if err := checkInternal(ctx, network); err != nil {
		t.Fatal(err)
	}
	// relayImage is one the caller has in Docker already (built, or a
	// prebuilt test image, #3203): never pulled here.
	args := []string{"run", "-d", "--pull=never", "--name", relay, "-v", dir + ":/relay:ro", "-e", "CB_RELAY_TOKEN=" + token, "--entrypoint", "/relay/relay"}
	if runtime.GOOS == "linux" {
		args = append(args, "--add-host", "host.docker.internal:"+hostIP)
	}
	args = append(args, relayImage, ":"+port, "host.docker.internal:"+muxPort)
	if b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("start the relay: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", relay).Run() })
	for deadline := time.Now().Add(30 * time.Second); ; {
		logs, _ := exec.CommandContext(ctx, "docker", "logs", relay).CombinedOutput()
		if strings.Contains(string(logs), "ready") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the relay did not start:\n%s", logs)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if b, err := exec.CommandContext(ctx, "docker", "network", "connect", "--alias", "host.docker.internal", network, relay).CombinedOutput(); err != nil {
		t.Fatalf("connect the relay: %v\n%s", err, b)
	}
	return network
}

// loopbackRelaySource is loopbackNetwork's relay: it listens on its first
// argument and carries each connection to its second, the test process's
// listener, after a line naming the token (CB_RELAY_TOKEN).
const loopbackRelaySource = `package main

import (
	"fmt"
	"io"
	"net"
	"os"
)

func main() {
	token := os.Getenv("CB_RELAY_TOKEN")
	// The target's address is resolved once, before the relay joins the
	// network where its own alias would shadow the target's name.
	host, port, err := net.SplitHostPort(os.Args[2])
	if err != nil {
		panic(err)
	}
	addrs, err := net.LookupHost(host)
	if err != nil {
		panic(err)
	}
	target := net.JoinHostPort(addrs[0], port)
	ln, err := net.Listen("tcp", os.Args[1])
	if err != nil {
		panic(err)
	}
	println("ready", target)
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer c.Close()
			u, err := net.Dial("tcp", target)
			if err != nil {
				return
			}
			defer u.Close()
			if _, err := fmt.Fprintf(u, "CBRELAY %s\n", token); err != nil {
				return
			}
			go io.Copy(u, c)
			io.Copy(c, u)
		}()
	}
}
`
