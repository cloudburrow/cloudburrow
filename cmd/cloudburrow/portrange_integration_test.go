//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// TestEveryListenerIsInThePortRange is #2376: an instance started with
// --port-base listens only on ports of its range, base to base+999. Every
// endpoint is set to 0 (everyPortZero), so the range must hold those too:
// Compute Engine's API and Managed Kafka's mTLS listener bound the OS's
// choice of port at 0, in its ephemeral range (round 3). AlloyDB is
// enabled, whose connectors' listener used to bind 5433 whatever the
// range. Every listening socket of `up`'s process and its children (the
// tunnels' kubectl) and every port Docker publishes for the instance (its
// kind node's API server and ingress, and any helper container of it) is
// listed, and any outside the range fails the test, by port and owner:
// the local mail sink, the Local AI endpoint, kubectl behind the guards,
// the kind API server and the AlloyDB connectors' listener all used to be
// outside it. They are listed again once a firewall rule and a TCP and a
// UDP forwarding rule exist (round 4).
//
// Then a Kubernetes Engine cluster is created and deleted, whose kind
// configuration takes two ports of the range (its API server's and the
// spare API port a rotation moves to), and the ports the instance has
// handed out (GET /admin/ports) must be the same set after as before:
// they used to stay taken after the delete.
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
	// A base whose 1000 ports nothing holds now, from 20000 to 31899:
	// below Linux's ephemeral range (32768 and up), and clear of the
	// defaults and of upArgs' blocks (10000 to 19990).
	base := 0
	for range 50 {
		b := 20000 + rand.IntN(110)*100
		if blockFree(b, config.DefaultRangeSpan) {
			base = b
			break
		}
	}
	if base == 0 {
		t.Fatal("no free block of 1000 ports between 20000 and 31899")
	}
	lo, hi := base, base+config.DefaultRangeSpan-1

	name := fmt.Sprintf("pr-%d", time.Now().UnixNano()%1e6)
	stateDir := t.TempDir()
	flags := []string{"--name", name, "--state-dir", stateDir, "--port-base", strconv.Itoa(base),
		"--services", "storage,pubsub,alloydb,gke,compute,managedkafka", "--mode", "ephemeral"}
	// Every endpoint set to 0 (round 4): each listener that takes a port
	// of its own then has to take it from the range, as Compute Engine's
	// API and Managed Kafka's mTLS listener did not (round 3).
	flags = append(flags, everyPortZero(t, bin)...)
	// The Kubernetes Engine cluster's kind cluster is named
	// cloudburrow-<name>-gke-<hash>.
	gkePrefix := "cloudburrow-" + name + "-gke-"
	t.Cleanup(func() {
		_ = exec.Command(bin, append([]string{"delete"}, flags...)...).Run()
		_ = exec.Command("kind", "delete", "cluster", "--name", "cloudburrow-"+name).Run()
		if out, err := exec.Command("kind", "get", "clusters").Output(); err == nil {
			for _, c := range strings.Fields(string(out)) {
				if strings.HasPrefix(c, gkePrefix) {
					_ = exec.Command("kind", "delete", "cluster", "--name", c).Run()
				}
			}
		}
	})
	args := append([]string{"up", "--detach", "--detach-timeout", "10m"}, flags...)
	if out, err := exec.Command(bin, args...).CombinedOutput(); err != nil {
		t.Fatalf("up: %v\n%s", err, out)
	}
	var info struct {
		PID       int               `json:"pid"`
		Control   string            `json:"control"`
		Endpoints map[string]string `json:"endpoints"`
	}
	b, err := os.ReadFile(filepath.Join(stateDir, name, "up.json"))
	if err == nil {
		err = json.Unmarshal(b, &info)
	}
	if err != nil || info.PID == 0 {
		t.Fatalf("the running instance's pid: %v (%s)", err, b)
	}

	socks := instanceSockets(t, info.PID, name)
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
	// Compute Engine's firewall rules and load balancers (round 4: the
	// 2026-12-02 report of two listeners at 54867 and 54868 came from an
	// instance with Compute Engine): a forwarding rule's TCP and UDP
	// listeners are host listeners of the instance too.
	computeAddr := info.Endpoints["compute"]
	if computeAddr == "" {
		t.Fatalf("no compute endpoint in up.json: %v", info.Endpoints)
	}
	cred := credentialOf(t, flags...)
	cc := portRangeClient{t: t, api: cred.client()}
	cbase := "http://" + computeAddr + "/compute/v1/projects/" + config.ProjectForName(name)
	cc.do(http.MethodPost, cbase+"/global/firewalls", `{"name":"ports-fw","network":"global/networks/default","sourceRanges":["0.0.0.0/0"],"allowed":[{"IPProtocol":"tcp","ports":["80"]},{"IPProtocol":"udp","ports":["53"]}]}`, http.StatusOK)
	cc.do(http.MethodPost, cbase+"/regions/us-central1/targetPools", `{"name":"ports-pool"}`, http.StatusOK)
	cc.do(http.MethodPost, cbase+"/regions/us-central1/forwardingRules", `{"name":"ports-tcp","target":"regions/us-central1/targetPools/ports-pool","IPProtocol":"TCP","portRange":"80"}`, http.StatusOK)
	cc.do(http.MethodPost, cbase+"/regions/us-central1/forwardingRules", `{"name":"ports-udp","target":"regions/us-central1/targetPools/ports-pool","IPProtocol":"UDP","portRange":"53"}`, http.StatusOK)
	withLB := instanceSockets(t, info.PID, name)
	if len(withLB) <= len(socks) {
		t.Errorf("%d sockets with two forwarding rules, %d without: want their listeners", len(withLB), len(socks))
	}
	for _, s := range withLB {
		if s.port < lo || s.port > hi {
			t.Errorf("with a firewall rule and two forwarding rules, a listener outside %d-%d: %s", lo, hi, s.owner)
		}
	}

	// The AlloyDB connectors' listener is one of them, recorded for `env`.
	var conn struct {
		Address string `json:"address"`
	}
	if b, err := os.ReadFile(filepath.Join(stateDir, name, "alloydb-connector.json")); err != nil || json.Unmarshal(b, &conn) != nil {
		t.Errorf("the AlloyDB connectors' listener was not recorded: %v", err)
	} else if _, ps, _ := net.SplitHostPort(conn.Address); !slices.ContainsFunc(socks, func(s socket) bool { return strconv.Itoa(s.port) == ps }) {
		t.Errorf("the AlloyDB connectors' listener %s is not one of the instance's sockets", conn.Address)
	}

	// A create and delete leaves the ports handed out as it found them.
	ctl := portRangeClient{t: t, api: cred.client(), addr: info.Control, token: readToken(filepath.Join(stateDir, name, "admin-token"))}
	before := ctl.usage()
	t.Logf("before: %d of %d ports of %s handed out, %d free", len(before.InUse), before.Size, before.Range, before.Free)
	gkeAddr := info.Endpoints["gke"]
	if gkeAddr == "" {
		t.Fatalf("no gke endpoint in up.json: %v", info.Endpoints)
	}
	project := config.ProjectForName(name)
	clusters := "http://" + gkeAddr + "/v1/projects/" + project + "/locations/us-central1/clusters"
	ctl.do(http.MethodPost, clusters, `{"cluster":{"name":"ports","autopilot":{"enabled":true}}}`, http.StatusOK)
	ctl.waitCluster(clusters+"/ports", "RUNNING")
	during := ctl.usage()
	if len(during.InUse) < len(before.InUse)+2 {
		t.Errorf("with a cluster, %d ports handed out; want at least %d (its API server's and spare port)", len(during.InUse), len(before.InUse)+2)
	}
	for _, s := range instanceSockets(t, info.PID, name) {
		if s.port < lo || s.port > hi {
			t.Errorf("with a cluster, a listener outside %d-%d: %s", lo, hi, s.owner)
		}
	}
	nodes, err := exec.Command("docker", "ps", "--filter", "label=io.x-k8s.kind.role=control-plane", "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	published := 0
	for _, node := range strings.Fields(string(nodes)) {
		if !strings.HasPrefix(node, gkePrefix) {
			continue
		}
		out, err := exec.Command("docker", "port", node).Output()
		if err != nil {
			t.Fatalf("the cluster's node %s: %v", node, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if _, host, ok := strings.Cut(line, " -> "); ok {
				if _, ps, err := net.SplitHostPort(strings.TrimSpace(host)); err == nil {
					published++
					if p, _ := strconv.Atoi(ps); p < lo || p > hi {
						t.Errorf("the cluster's node %s publishes %s outside %d-%d", node, line, lo, hi)
					}
				}
			}
		}
	}
	if published < 2 {
		t.Errorf("found %d ports published by a node named %s*; want its API server's and spare port", published, gkePrefix)
	}
	ctl.do(http.MethodDelete, clusters+"/ports", "", http.StatusOK)
	ctl.waitCluster(clusters+"/ports", "")
	after := ctl.usage()
	t.Logf("with a cluster: %d handed out; after its delete: %d", len(during.InUse), len(after.InUse))
	if !slices.Equal(before.InUse, after.InUse) {
		t.Errorf("a create and delete left the ports handed out changed:\n  before %v\n  after  %v", before.InUse, after.InUse)
	}
}

type socket struct {
	port  int
	owner string
}

// instanceSockets are the listening sockets of pid and its children, and
// the ports Docker publishes for the instance's kind node and labelled
// containers.
func instanceSockets(t *testing.T, pid int, name string) []socket {
	t.Helper()
	var socks []socket
	pids := descendants(t, pid)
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
	return socks
}

func readToken(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// portRangeClient calls the instance's control API with its admin token,
// and its service APIs through api, with the instance's credential (#3413).
type portRangeClient struct {
	t     *testing.T
	api   *http.Client
	addr  string
	token string
}

func (c portRangeClient) do(method, url, body string, want int) []byte {
	c.t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.api
	if strings.Contains(url, "/admin/") {
		req.Header.Set("Authorization", "Bearer "+c.token)
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if want != 0 && resp.StatusCode != want {
		c.t.Fatalf("%s %s: %d %s", method, url, resp.StatusCode, b)
	}
	return b
}

func (c portRangeClient) usage() portrange.Use {
	c.t.Helper()
	var u portrange.Use
	if err := json.Unmarshal(c.do(http.MethodGet, "http://"+c.addr+"/admin/ports", "", http.StatusOK), &u); err != nil {
		c.t.Fatal(err)
	}
	return u
}

// waitCluster waits for the cluster's status, or for it to be gone when
// status is "".
func (c portRangeClient) waitCluster(url, status string) {
	c.t.Helper()
	deadline := time.Now().Add(6 * time.Minute)
	for {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		resp, err := c.api.Do(req)
		if err == nil {
			var cl struct {
				Status        string `json:"status"`
				StatusMessage string `json:"statusMessage"`
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			_ = json.Unmarshal(b, &cl)
			switch {
			case status == "" && resp.StatusCode == http.StatusNotFound:
				return
			case status != "" && cl.Status == status:
				return
			case cl.Status == "ERROR":
				c.t.Fatalf("cluster %s: ERROR: %s", url, cl.StatusMessage)
			}
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("cluster %s did not reach %q", url, status)
		}
		time.Sleep(3 * time.Second)
	}
}

// notZeroed are the --port-* flags everyPortZero leaves alone: the range's
// own. Resource Manager's is zeroed too: its 0 used to fail `up`, the
// fronts and their NetworkPolicies being told cloudburrow-host:0 (#2399).
var notZeroed = []string{"port-base", "port-range"}

// everyPortZero is "--port-X 0" for every --port-* flag `up` has, from its
// help, but notZeroed's: a new endpoint is covered without being named.
func everyPortZero(t *testing.T, bin string) []string {
	t.Helper()
	out, _ := exec.Command(bin, "up", "--help").CombinedOutput()
	var flags []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasPrefix(f[0], "-port-") {
			continue
		}
		name := strings.TrimPrefix(f[0], "-")
		if !slices.Contains(notZeroed, name) {
			flags = append(flags, "--"+name, "0")
		}
	}
	if len(flags) < 2*40 {
		t.Fatalf("found %d --port-* flags in `up --help`; want every endpoint's:\n%s", len(flags)/2, out)
	}
	return flags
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
