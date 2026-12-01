package sparkproc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSplitSubnet (#2296): the nodes' fixed addresses are in the upper
// half of the network's IPv4 subnet, outside the --ip-range Docker hands
// out to the other containers.
func TestSplitSubnet(t *testing.T) {
	for _, tc := range []struct {
		in, subnet, lower, base string
		max                     uint32
	}{
		{"172.21.0.0/16", "172.21.0.0/16", "172.21.0.0/17", "172.21.128.0", 32766},
		{"fd00::/64 192.168.32.0/20", "192.168.32.0/20", "192.168.32.0/21", "192.168.40.0", 2046},
		{"10.9.8.0/24", "10.9.8.0/24", "10.9.8.0/25", "10.9.8.128", 126},
	} {
		subnet, lower, base, max, err := splitSubnet(tc.in)
		if err != nil || subnet != tc.subnet || lower != tc.lower || ipString(base) != tc.base || max != tc.max {
			t.Errorf("splitSubnet(%q) = %q, %q, %s, %d, %v; want %q, %q, %s, %d", tc.in, subnet, lower, ipString(base), max, err,
				tc.subnet, tc.lower, tc.base, tc.max)
		}
	}
	for _, in := range []string{"", "fd00::/64", "10.0.0.0/29"} {
		if _, _, _, _, err := splitSubnet(in); err == nil {
			t.Errorf("splitSubnet(%q): no error", in)
		}
	}
}

// TestNodeAddresses (#2296): masters have their fixed slots, other nodes
// the lowest free address, kept while the node exists and freed (its
// name gone from the hosts file) once it is removed.
func TestNodeAddresses(t *testing.T) {
	dir := t.TempDir()
	c := &Cluster{spec: ClusterSpec{Name: "c", Masters: 3}}
	_, _, base, max, err := splitSubnet("10.9.8.0/24")
	if err != nil {
		t.Fatal(err)
	}
	c.addrs = &nodeAddrs{base: base, max: max, byAlias: map[string]uint32{}, hosts: filepath.Join(dir, "hosts")}
	hosts := func() string {
		b, err := os.ReadFile(filepath.Join(dir, "hosts"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	ip := func(alias string, master int) string {
		t.Helper()
		args, err := c.allocNode(alias, master)
		if err != nil {
			t.Fatalf("allocNode(%s): %v", alias, err)
		}
		if len(args) != 4 || args[0] != "--ip" || args[2] != "-v" || args[3] != filepath.Join(dir, "hosts")+":/etc/hosts:ro" {
			t.Fatalf("allocNode(%s) = %q", alias, args)
		}
		return args[1]
	}
	for i, want := range []string{"10.9.8.130", "10.9.8.131", "10.9.8.132"} {
		if got := ip(c.masterAlias(i), i); got != want {
			t.Errorf("master %d: %s; want %s", i, got, want)
		}
	}
	if got := ip("c-w-0", -1); got != "10.9.8.133" {
		t.Errorf("c-w-0: %s", got)
	}
	if got := ip("c-w-1", -1); got != "10.9.8.134" {
		t.Errorf("c-w-1: %s", got)
	}
	// Started again, a node keeps its address.
	if got := ip("c-w-0", -1); got != "10.9.8.133" {
		t.Errorf("c-w-0 again: %s", got)
	}
	if h := hosts(); !strings.Contains(h, "10.9.8.133\tc-w-0\n") || !strings.Contains(h, "10.9.8.130\tc-m-0\n") ||
		!strings.HasPrefix(h, "127.0.0.1\tlocalhost\n") {
		t.Errorf("hosts:\n%s", h)
	}
	c.releaseNode("c-w-0")
	if h := hosts(); strings.Contains(h, "c-w-0") || !strings.Contains(h, "c-w-1") {
		t.Errorf("hosts once c-w-0 is removed:\n%s", h)
	}
	if got := ip("c-ng-x", -1); got != "10.9.8.133" {
		t.Errorf("a new node after c-w-0's removal: %s; want its freed address", got)
	}
	if got := strings.Join(c.nodeHosts(), " "); !strings.Contains(got, "--add-host c-ng-x:10.9.8.133") || !strings.Contains(got, "--add-host c-m-2:10.9.8.132") {
		t.Errorf("nodeHosts: %s", got)
	}
	// The subnet's upper half full: no address.
	for i := 0; ; i++ {
		if _, err := c.allocNode("fill-"+string(rune('a'+i%26))+strings.Repeat("x", i/26), -1); err != nil {
			if c.nodeIP("fill-a") == "" || len(c.addrs.byAlias) != int(max-masterSlot+1) {
				t.Errorf("full at %d nodes (%v); want %d", len(c.addrs.byAlias), err, max-masterSlot+1)
			}
			break
		}
	}
}
