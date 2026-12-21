package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Every change CloudBurrow makes to a cluster's CoreDNS, its Corefile and
// its restarts, goes through changeCoreDNS, one change at a time for each
// cluster (#2998). Two writers used to run on their own: up's metadata
// server (SetGoogleDNS) and Cloud DNS's loop (SetDNSForwards), which,
// since the Cloud DNS relay starts before the cluster host (#2990), makes
// its first write while up sets the metadata server. Each read the
// Corefile, wrote its own edit of what it had read (the later write
// could drop the other's lines), and ran kubectl rollout restart, whose
// mark is the time to the second: kubectl refuses a second restart in
// the same second ("if restart has already been triggered within the
// past second, please wait before attempting to trigger another"), and
// up failed its metadata server check (#2641; main run 49711450474,
// memorystore 14/19 and computevms 7/12).
//
// Now each change reads the Corefile the change before it wrote, so the
// edits add up, and restarts CoreDNS (when it asks to) only after the
// change before it has rolled out. A restart marks CoreDNS's pod template
// with the Corefile's digest and the time to the nanosecond
// (coreDNSRestartAnnotation) rather than kubectl's second, so a restart
// right after another is a new rollout, never refused, and CoreDNS's pods
// end up running the newest Corefile.

// coreDNSRestartAnnotation marks CoreDNS's pod template at each restart
// (restartCoreDNS): the Corefile's digest, "@", and the time.
const coreDNSRestartAnnotation = "cloudburrow.dev/coredns-restart"

// coreDNSChange is one change to a cluster's CoreDNS.
type coreDNSChange struct {
	// edit is the Corefile to write given the current one; the same
	// Corefile writes nothing.
	edit func(string) (string, error)
	// mark sets dnsAnnotation on CoreDNS's pods to the Corefile's
	// digest, written or not, so the kubelet refreshes their ConfigMap
	// volume at once.
	mark bool
	// restart reports, given the Corefile that was there and the one
	// there now, whether CoreDNS restarts; nil never restarts.
	restart func(cur, next string) bool
	// wait bounds the wait for a restart to roll out.
	wait string
}

// coreDNSLocks holds, by cluster (its kubeconfig), the lock that orders
// its CoreDNS changes: a buffered channel of one, so a change waiting for
// another gives up with its context.
var coreDNSLocks sync.Map

// lockCoreDNS takes the lock of the cluster of kubeconfig, and returns
// what releases it.
func lockCoreDNS(ctx context.Context, kubeconfig string) (func(), error) {
	key := kubeconfig
	if abs, err := filepath.Abs(kubeconfig); err == nil {
		key = abs
	}
	v, _ := coreDNSLocks.LoadOrStore(key, make(chan struct{}, 1))
	l := v.(chan struct{})
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for the cluster's other CoreDNS change: %w", ctx.Err())
	}
}

// changeCoreDNS makes c to the CoreDNS of the cluster of kubeconfig, after
// any other change to it has finished, and returns the Corefile it found
// and the one it left. A restart is waited for.
func changeCoreDNS(ctx context.Context, r Runner, kubeconfig string, c coreDNSChange) (cur, next string, err error) {
	if r == nil {
		r = execRunner{}
	}
	// A transient API server or etcd failure of one of these calls is
	// run again (#3101): up's metadata server failed on one restart's
	// "etcdserver: request timed out".
	r = withKubeRetry(r)
	unlock, err := lockCoreDNS(ctx, kubeconfig)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	kc := []string{"--kubeconfig", kubeconfig, "-n", "kube-system"}
	out, err := r.Run(ctx, "kubectl", append(kc, "get", "configmap", "coredns", "-o", "json", "--request-timeout=30s")...)
	if err != nil {
		return "", "", fmt.Errorf("read CoreDNS's Corefile: %w", err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &cm); err != nil {
		return "", "", fmt.Errorf("read CoreDNS's Corefile: %w", err)
	}
	cur, ok := cm.Data["Corefile"]
	if !ok {
		return "", "", fmt.Errorf("CoreDNS's ConfigMap has no Corefile")
	}
	next, err = c.edit(cur)
	if err != nil {
		return cur, cur, err
	}
	if next != cur {
		patch, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": next}})
		if _, err := r.Run(ctx, "kubectl", append(kc, "patch", "configmap", "coredns", "--type", "merge", "-p", string(patch))...); err != nil {
			return cur, cur, fmt.Errorf("write CoreDNS's Corefile: %w", err)
		}
	}
	digest := corefileDigest(next)
	if c.mark {
		if _, err := r.Run(ctx, "kubectl", append(kc, "annotate", "pods", "-l", "k8s-app=kube-dns", "--overwrite",
			dnsAnnotation+"="+digest)...); err != nil {
			return cur, next, fmt.Errorf("refresh CoreDNS's Corefile: %w", err)
		}
	}
	if c.restart != nil && c.restart(cur, next) {
		if err := restartCoreDNS(ctx, r, kubeconfig, digest, c.wait); err != nil {
			return cur, next, err
		}
	}
	return cur, next, nil
}

// corefileDigest is the short digest of a Corefile CoreDNS's pods and pod
// template are marked with.
func corefileDigest(corefile string) string {
	sum := sha256.Sum256([]byte(corefile))
	return fmt.Sprintf("%x", sum[:8])
}

// lastRestart is the restart mark last written, so the next is never the
// same (a clock that steps back).
var lastRestart struct {
	sync.Mutex
	at time.Time
}

// restartMark is a restart mark for a Corefile of digest: the digest and
// a time after every earlier mark's.
func restartMark(digest string) string {
	lastRestart.Lock()
	defer lastRestart.Unlock()
	at := time.Now().UTC()
	if !at.After(lastRestart.at) {
		at = lastRestart.at.Add(time.Nanosecond)
	}
	lastRestart.at = at
	return digest + "@" + at.Format(time.RFC3339Nano)
}

// restartCoreDNS restarts the CoreDNS of the cluster of kubeconfig, whose
// Corefile has digest, and waits up to wait for it to roll out. The
// caller holds the cluster's lock (changeCoreDNS).
//
// It is what kubectl rollout restart does, a new mark on the pod
// template, with a mark of its own (restartMark) rather than kubectl's
// time to the second, which kubectl refuses to write twice in a second.
func restartCoreDNS(ctx context.Context, r Runner, kubeconfig, digest, wait string) error {
	kc := []string{"--kubeconfig", kubeconfig, "-n", "kube-system"}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{coreDNSRestartAnnotation: restartMark(digest)}}}}})
	if _, err := r.Run(ctx, "kubectl", append(kc, "patch", "deployment", "coredns", "--type", "merge", "-p", string(patch))...); err != nil {
		return fmt.Errorf("restart CoreDNS: %w", err)
	}
	if out, err := r.Run(ctx, "kubectl", append(kc, "rollout", "status", "deployment", "coredns", "--timeout="+wait)...); err != nil {
		return fmt.Errorf("CoreDNS's restart did not roll out within %s: %w %s", wait, err, strings.TrimSpace(out))
	}
	return nil
}

// AddCoreDNSRules puts each of rules in the first server block of the
// Corefile of the cluster of kubeconfig's CoreDNS, before its kubernetes
// plugin (CorefileWithRule), and restarts CoreDNS when that changed the
// Corefile, so its pods answer by the rules at once rather than once the
// kubelet has synced the ConfigMap, up to a minute or more. It reports
// whether the Corefile changed.
//
// It goes through changeCoreDNS like every other writer (#2998): Managed
// Service for Apache Kafka's rules used to be written with a kubectl get
// and patch of their own as its first cluster was provisioned, the
// moment Cloud DNS's loop gave the instance's CoreDNS that cluster's
// endpoint names' blocks (InstanceDNSForward, #2989). The later write
// dropped the other's lines: without the blocks, which Cloud DNS's loop
// took as written and never wrote again, the main block's Kafka rule
// answered a VM on the cluster's subnet the cloudburrow-host Service's
// cluster IP for the bootstrap name (#3320, main run 50801867341:
// "resolves to 10.96.52.121 on the VM").
func AddCoreDNSRules(ctx context.Context, r Runner, kubeconfig string, rules ...string) (bool, error) {
	cur, next, err := changeCoreDNS(ctx, r, kubeconfig, coreDNSChange{
		edit: func(cur string) (string, error) {
			for _, rule := range rules {
				cur, _ = CorefileWithRule(cur, rule)
			}
			return cur, nil
		},
		restart: func(cur, next string) bool { return next != cur },
		wait:    coreDNSRulesRollout,
	})
	return next != cur, err
}

// coreDNSRulesRollout bounds AddCoreDNSRules' wait for CoreDNS's restart.
const coreDNSRulesRollout = "2m"

// CorefileWithRule is corefile with rule in its first server block that
// has the kubernetes plugin, just before it and indented as it is, and
// whether it changed: a Corefile that already has the rule, or has no
// kubernetes plugin, is returned unchanged.
func CorefileWithRule(corefile, rule string) (string, bool) {
	if strings.Contains(corefile, rule) {
		return corefile, false
	}
	lines := strings.Split(corefile, "\n")
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "kubernetes ") {
			indent := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
			out := append(append(append([]string{}, lines[:i]...), indent+rule), lines[i:]...)
			return strings.Join(out, "\n"), true
		}
	}
	return corefile, false
}
