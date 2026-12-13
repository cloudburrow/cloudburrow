package cluster

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// signerRunner is a control plane whose bootstrap signer signs a token
// only after its Secret has been touched (signAfterNudges times), as when
// the signer missed the Secret's creation or its update was refused.
type signerRunner struct {
	mu              sync.Mutex
	signAfterNudges int
	nudges          int
	reads           int
	joined          bool
	logs            bool
}

func (f *signerRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(cmd, "systemctl is-system-running"):
		return "running\n", nil
	case strings.Contains(cmd, "kubeadm token create"):
		return "gdnjc6.0123456789abcdef\n", nil
	case strings.HasPrefix(cmd, "docker inspect"):
		return "172.18.0.3\n", nil
	case strings.Contains(cmd, "get configmap cluster-info"):
		f.reads++
		if f.nudges >= f.signAfterNudges {
			return `{"data":{"kubeconfig":"k","jws-kubeconfig-gdnjc6":"sig"}}`, nil
		}
		return `{"data":{"kubeconfig":"k","jws-kubeconfig-abcdef":"sig"}}`, nil
	case strings.Contains(cmd, "annotate --overwrite secret bootstrap-token-gdnjc6"):
		f.nudges++
		return "", nil
	case strings.Contains(cmd, "crictl logs"):
		f.logs = true
		return "E1213 bootstrapsigner.go: error updating ConfigMap\n", nil
	case strings.Contains(cmd, "kubeadm join"):
		f.joined = true
		return "", nil
	case strings.HasPrefix(cmd, "kubectl") && strings.Contains(cmd, " get nodes "):
		k := OwnerPrefix + "-gke-x"
		return k + "-control-plane 10.244.0.0/24 172.18.0.2\n" + poolNodeName(k, "pool", 1) + " 10.244.1.0/24 172.18.0.3\n", nil
	case strings.HasPrefix(cmd, "kubectl") && strings.Contains(cmd, " get node "):
		return "True", nil
	}
	return "", nil
}

func shortTokenSignWait(t *testing.T, wait, nudge time.Duration) {
	t.Helper()
	w, n := tokenSignWait, tokenSignNudge
	tokenSignWait, tokenSignNudge = wait, nudge
	t.Cleanup(func() { tokenSignWait, tokenSignNudge = w, n })
}

// TestJoinWaitsForTheTokensSignature (main run 49075073682, gke 13/32): a
// node joins only once cluster-info is signed with its token, and while
// it is not the token's Secret is touched so the bootstrap signer signs
// on that event; kubeadm join had polled for 5 minutes and failed.
func TestJoinWaitsForTheTokensSignature(t *testing.T) {
	shortTokenSignWait(t, 10*time.Second, 100*time.Millisecond)
	r := &signerRunner{signAfterNudges: 2}
	g := &GKE{Dir: t.TempDir(), Runner: r}
	if err := g.Resize(context.Background(), OwnerPrefix+"-gke-x", "kindest/node:v0", "pool", 1); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if !r.joined || r.nudges < 2 || r.reads < 3 {
		t.Errorf("joined %v after %d nudges and %d reads; want a join after 2 nudges", r.joined, r.nudges, r.reads)
	}
}

// TestJoinFailsSayingWhyATokenIsNotSigned: a token never signed fails the
// join well before kubeadm's 5 minutes, without running kubeadm join,
// with the controller manager's last log lines.
func TestJoinFailsSayingWhyATokenIsNotSigned(t *testing.T) {
	shortTokenSignWait(t, 1500*time.Millisecond, 200*time.Millisecond)
	r := &signerRunner{signAfterNudges: 1 << 30}
	g := &GKE{Dir: t.TempDir(), Runner: r}
	err := g.Resize(context.Background(), OwnerPrefix+"-gke-x", "kindest/node:v0", "pool", 1)
	if err == nil {
		t.Fatal("Resize joined a node whose token was never signed")
	}
	for _, want := range []string{"bootstrap token gdnjc6 was not signed", "error updating ConfigMap"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if r.joined || !r.logs || r.nudges == 0 {
		t.Errorf("joined %v, read the logs %v, %d nudges; want no join, the logs read, nudges", r.joined, r.logs, r.nudges)
	}
}
