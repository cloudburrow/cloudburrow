//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestEveryListenerIsInThePortRange is #2376: an instance started with
// --port-base listens only on ports of its range, base to base+99. Its
// control port is set to 0, so the range must hold that too. Every
// listening socket of `up`'s process and its children (the tunnels'
// kubectl) and every port Docker publishes for the instance (its kind
// node's API server and ingress, and any helper container of it) is
// listed, and any outside the range fails the test, by port and owner:
// the local mail sink, the Local AI endpoint, kubectl behind the guards
// and the kind API server all used to be the OS's choice.
//
// It runs the built CLI, detached, as a user does, so the process whose
// sockets are listed is the instance alone.
func TestEveryListenerIsInThePortRange(t *testing.T) {
	bin := integrationCLI(t)
	for _, tool := range []string{"lsof", "pgrep", "docker"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is needed to list the instance's sockets: %v", tool, err)
		}
	}
	// A block of the 100 from 20000 to 31899 that nothing holds now: below
	// Linux's ephemeral range (32768 and up), and clear of the defaults
	// and of upArgs' blocks (10000 to 19990).
	base := 0
	for range 50 {
		b := 20000 + rand.IntN(119)*100
		if blockFree(b, 100) {
			base = b
			break
		}
	}
	if base == 0 {
		t.Fatal("no free block of 100 ports between 20000 and 31899")
	}
	lo, hi := base, base+99

	name := fmt.Sprintf("pr-%d", time.Now().UnixNano()%1e6)
	stateDir := t.TempDir()
	flags := []string{"--name", name, "--state-dir", stateDir, "--port-base", strconv.Itoa(base),
		"--port-control", "0", "--services", "storage,pubsub", "--mode", "ephemeral"}
	t.Cleanup(func() {
		_ = exec.Command(bin, append([]string{"delete"}, flags...)...).Run()
		_ = exec.Command("kind", "delete", "cluster", "--name", "cloudburrow-"+name).Run()
	})
	args := append([]string{"up", "--detach", "--detach-timeout", "10m"}, flags...)
	if out, err := exec.Command(bin, args...).CombinedOutput(); err != nil {
		t.Fatalf("up: %v\n%s", err, out)
	}
	var info struct {
		PID int `json:"pid"`
	}
	b, err := os.ReadFile(filepath.Join(stateDir, name, "up.json"))
	if err == nil {
		err = json.Unmarshal(b, &info)
	}
	if err != nil || info.PID == 0 {
		t.Fatalf("the running instance's pid: %v (%s)", err, b)
	}

	type socket struct {
		port  int
		owner string
	}
	var socks []socket
	pids := descendants(t, info.PID)
	for _, proto := range []string{"-iTCP", "-iUDP"} {
		args := []string{"-nP", "-a", "-p", strings.Join(pids, ","), proto, "-F", "pcn"}
		if proto == "-iTCP" {
			args = append(args, "-sTCP:LISTEN")
		}
		// lsof exits 1 when it finds nothing, which is not an error here.
		out, _ := exec.Command("lsof", args...).Output()
		cmd := ""
		for _, line := range strings.Split(string(out), "\n") {
			switch {
			case strings.HasPrefix(line, "c"):
				cmd = line[1:]
			case strings.HasPrefix(line, "n"):
				addr := line[1:]
				if strings.Contains(addr, "->") {
					continue // a connected UDP socket's peer: not a listener
				}
				_, ps, err := net.SplitHostPort(addr)
				if err != nil || ps == "*" {
					continue
				}
				p, _ := strconv.Atoi(ps)
				socks = append(socks, socket{p, fmt.Sprintf("%s %s (%s)", strings.TrimPrefix(proto, "-i"), addr, cmd)})
			}
		}
	}
	if len(socks) == 0 {
		t.Fatalf("lsof found no listening socket of pids %v", pids)
	}
	// Docker's published ports: the kind node's, and any container
	// labelled the instance's.
	names := []string{"cloudburrow-" + name + "-control-plane"}
	if out, err := exec.Command("docker", "ps", "--filter", "label=io.cloudburrow.instance="+name, "--format", "{{.Names}}").Output(); err == nil {
		names = append(names, strings.Fields(string(out))...)
	}
	slices.Sort(names)
	for _, c := range slices.Compact(names) {
		out, err := exec.Command("docker", "port", c).Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			inner, host, ok := strings.Cut(line, " -> ")
			if !ok {
				continue
			}
			_, ps, err := net.SplitHostPort(strings.TrimSpace(host))
			if err != nil {
				continue
			}
			p, _ := strconv.Atoi(ps)
			socks = append(socks, socket{p, fmt.Sprintf("docker %s %s -> %s", c, inner, host)})
		}
	}

	var outside []string
	for _, s := range socks {
		if s.port < lo || s.port > hi {
			outside = append(outside, s.owner)
		}
	}
	t.Logf("%d listening sockets and published ports of instance %s at --port-base %d", len(socks), name, base)
	if len(outside) > 0 {
		slices.Sort(outside)
		t.Errorf("%d listener(s) outside the instance's range %d-%d:\n  %s", len(outside), lo, hi,
			strings.Join(slices.Compact(outside), "\n  "))
	}
}

// blockFree reports whether none of n ports from base is held now.
func blockFree(base, n int) bool {
	for p := base; p < base+n; p++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			return false
		}
		_ = l.Close()
	}
	return true
}

// descendants are pid and every process under it.
func descendants(t *testing.T, pid int) []string {
	t.Helper()
	all := []string{strconv.Itoa(pid)}
	for i := 0; i < len(all); i++ {
		out, _ := exec.Command("pgrep", "-P", all[i]).Output()
		all = append(all, strings.Fields(string(out))...)
	}
	return all
}
