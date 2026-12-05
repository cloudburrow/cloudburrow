package main

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// TestConfinePortsKeepsTheClusterAPIPort: the kind cluster an earlier `up`
// made keeps its API server's port, which its kubeconfig names, so this
// `up` hands it to nothing else. On a compute host nothing on this
// machine binds that port until remote compute forwards it, and a moved
// instance's Session Manager tunnel to its AWS VM took it first: kubectl
// then reached the VM's sshd ("tls: first record does not look like a TLS
// handshake") and the move rolled back (TestByocFirstRunWalkThrough in PR
// #2456's run 47148810910).
func TestConfinePortsKeepsTheClusterAPIPort(t *testing.T) {
	t.Cleanup(portrange.Reset)
	lo := 0
	for range 200 {
		b := 20000 + rand.IntN(110)*100
		if blockFreeN(b, 4) {
			lo = b
			break
		}
	}
	if lo == 0 {
		t.Fatal("no free block of ports")
	}
	dir := t.TempDir()
	kc := filepath.Join(dir, "kubeconfig")
	// kind's kubeconfig, as `kind export kubeconfig` writes it; the port is
	// the range's first, the one the allocator would hand out first.
	body := fmt.Sprintf("apiVersion: v1\nclusters:\n- cluster:\n    certificate-authority-data: AA==\n    server: https://127.0.0.1:%d\n  name: kind-cloudburrow-x\nkind: Config\n", lo)
	if err := os.WriteFile(kc, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.PortRange = fmt.Sprintf("%d-%d", lo, lo+3)
	cfg.Cluster.Kubeconfig = kc
	confinePorts(cfg)
	for range 3 {
		ln, err := portrange.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		if p := ln.Addr().(*net.TCPAddr).Port; p == lo {
			t.Fatalf("a listener was given %d, the cluster's API server's port", p)
		}
	}
	if ln, err := portrange.Listen("tcp", "127.0.0.1:0"); err == nil {
		ln.Close()
		t.Fatalf("a fourth listener was given %s from a range of four whose first port the cluster keeps", ln.Addr())
	}
}

// kubeconfigServerPort reads only a loopback server's port: a kubeconfig
// naming another cluster says nothing about this instance's range.
func TestKubeconfigServerPort(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		body string
		want int
	}{
		{"clusters:\n- cluster:\n    server: https://127.0.0.1:23232\n", 23232},
		{"clusters:\n- cluster:\n    server: https://[::1]:23240\n", 23240},
		{"clusters:\n- cluster:\n    server: https://10.0.0.5:6443\n", 0},
		{"clusters:\n- cluster:\n    server: https://127.0.0.1\n", 0},
		{"kind: Config\n", 0},
	} {
		p := filepath.Join(dir, "kubeconfig")
		if err := os.WriteFile(p, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := kubeconfigServerPort(p); got != c.want {
			t.Errorf("kubeconfigServerPort(%q) = %d, want %d", c.body, got, c.want)
		}
	}
	if got := kubeconfigServerPort(filepath.Join(dir, "absent")); got != 0 {
		t.Errorf("an absent kubeconfig's port = %d, want 0", got)
	}
}
