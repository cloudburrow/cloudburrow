package cluster

import (
	"context"
	"strings"
	"testing"
)

// The control plane restarts once in an upgrade (#2621): kubeadm upgrade
// apply's phases run one by one, its manifests for the new version are
// staged and replace the running ones with the kubelet stopped, and the new
// kubelet starts on them; the phases that need the new API server follow.

// upgradeRun runs UpgradeControlPlane with every command answered by
// answer (or "" with no error), and returns the commands it ran.
func upgradeRun(t *testing.T, ctx context.Context, answer func(cmd string) (string, error, bool)) ([]string, error) {
	t.Helper()
	kind := OwnerPrefix + "c"
	helper := kind + "-upgrade"
	var calls []string
	r := &funcRunner{fn: func(cmd string) (string, error) {
		calls = append(calls, cmd)
		if out, err, ok := answer(cmd); ok {
			return out, err
		}
		switch {
		case strings.Contains(cmd, " get configmap coredns -o json"):
			return kindCorefileJSON, nil
		case strings.HasPrefix(cmd, "docker exec "+helper+" sh -c"):
			return "amd64 fd90b142b93effa63ddd214f93c33a01447d052b364623ef29e4ef0974d83fa4\n", nil
		case strings.Contains(cmd, " get --raw /version"):
			return `{"gitVersion": "v1.36.4"}`, nil
		case strings.Contains(cmd, " get node "):
			return "v1.36.4 True", nil
		case strings.Contains(cmd, " get --raw /readyz"):
			return "ok", nil
		}
		return "", nil
	}}
	g := &GKE{Dir: t.TempDir(), Runner: r}
	return calls, g.UpgradeControlPlane(ctx, kind, "kindest/node:v1.36.4")
}

func indexOf(calls []string, sub string) int {
	for i, c := range calls {
		if strings.Contains(c, sub) {
			return i
		}
	}
	return -1
}

// TestUpgradeControlPlaneRestartsOnce: the order of an upgrade's steps,
// with no kubeadm upgrade apply of the whole control plane, and every API
// poll bounded so that one made while the API server restarts cannot hang.
func TestUpgradeControlPlaneRestartsOnce(t *testing.T) {
	// waitAPISteady's quiet window would take 20 s: its first poll ends
	// the run.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls, _ := upgradeRun(t, ctx, func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, " get --raw /readyz") {
			cancel()
			return "", errStopAfterImport, true
		}
		return "", nil, false
	})
	order := []string{
		"kubeadm upgrade apply phase preflight v1.36.4 --yes",
		"kubeadm init phase etcd local",
		"systemctl stop kubelet",
		"kubeadm certs renew",
		"kubeadm upgrade apply phase upload-config all v1.36.4",
		"kubeadm upgrade apply phase kubelet-config v1.36.4",
		"-control-plane:/usr/bin/kubelet",
		"replace_manifests",
		"systemctl daemon-reload && systemctl restart kubelet",
		"get --raw /version",
		"kubeadm upgrade apply phase bootstrap-token v1.36.4",
		"kubeadm upgrade apply phase addon all v1.36.4",
		"kubeadm upgrade apply phase post-upgrade v1.36.4",
		"get --raw /readyz",
	}
	last := -1
	for _, step := range order {
		i := indexOf(calls, step)
		if i <= last {
			t.Fatalf("%q at %d, after the step before it at %d: %q", step, i, last, calls)
		}
		last = i
	}
	for _, c := range calls {
		if strings.Contains(c, "kubeadm upgrade apply v1.36.4") {
			t.Errorf("ran kubeadm upgrade apply whole: %q", c)
		}
		if strings.HasPrefix(c, "kubectl ") && strings.Contains(c, " get ") && !strings.Contains(c, "--request-timeout=") {
			t.Errorf("an API poll with no request timeout: %q", c)
		}
	}
	if i := indexOf(calls, "systemctl daemon-reload; systemctl restart kubelet"); i >= 0 {
		t.Errorf("the kubelet was restarted again after its start: %q", calls[i])
	}
}

// TestUpgradeControlPlaneStartsTheKubeletAfterAFailure: a step failing
// while the kubelet is stopped fails the upgrade, and the kubelet runs
// again; one failing before it is stopped never stops it.
func TestUpgradeControlPlaneStartsTheKubeletAfterAFailure(t *testing.T) {
	calls, err := upgradeRun(t, context.Background(), func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "phase kubelet-config") {
			return "", errStopAfterImport, true
		}
		return "", nil, false
	})
	if err == nil || !strings.Contains(err.Error(), "kubelet-config") {
		t.Fatalf("the upgrade returned %v, not the kubelet-config phase's failure", err)
	}
	stop, again := indexOf(calls, "systemctl stop kubelet"), indexOf(calls, "systemctl daemon-reload; systemctl restart kubelet")
	if stop < 0 || again < stop {
		t.Errorf("the kubelet stopped at %d, started again at %d: %q", stop, again, calls)
	}
	if indexOf(calls, "replace_manifests") >= 0 {
		t.Errorf("the manifests were replaced after a failed phase: %q", calls)
	}

	calls, err = upgradeRun(t, context.Background(), func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "phase preflight") {
			return "", errStopAfterImport, true
		}
		return "", nil, false
	})
	if err == nil {
		t.Fatal("a failed preflight upgraded the control plane")
	}
	if i := indexOf(calls, "systemctl"); i >= 0 {
		t.Errorf("the kubelet was touched after a failed preflight: %q", calls[i])
	}
}

// TestReplaceManifestsStopsEveryComponent: the shell function stops every
// component, unchanged ones too (a kubelet of another version restarts
// them anyway), the API server before etcd, etcd given 30 s, and replaces
// only the manifests that change; the staged ones never move etcd to an
// older version.
func TestReplaceManifestsStopsEveryComponent(t *testing.T) {
	stop := strings.Index(replaceManifestsFunc, "crictl stop")
	cmp := strings.Index(replaceManifestsFunc, "cmp -s")
	if stop < 0 || cmp < stop {
		t.Errorf("replace_manifests stops a component only when its manifest changes: %s", replaceManifestsFunc)
	}
	for _, want := range []string{
		`for c in kube-scheduler kube-controller-manager kube-apiserver etcd; do`,
		`t=5; [ "$c" = etcd ] && t=30`,
		`crictl stop --timeout $t $ids`,
		`cmp -s "$1/$c.yaml" /etc/kubernetes/manifests/$c.yaml && continue`,
		`mv -f /etc/kubernetes/.$c.yaml.new /etc/kubernetes/manifests/$c.yaml`,
	} {
		if !strings.Contains(replaceManifestsFunc, want) {
			t.Errorf("replace_manifests lacks %q", want)
		}
	}
	if !strings.Contains(replaceStagedScript, `sort -V | tail -n1)" = "$cv" ]; then rm -f "$d/etcd.yaml"`) {
		t.Error("the staged manifests can move etcd to an older version")
	}
	for _, want := range []string{"trap 'systemctl daemon-reload; systemctl restart kubelet' EXIT", "systemctl stop kubelet", `replace_manifests "$d"`} {
		if !strings.Contains(restorePreviousScript, want) {
			t.Errorf("the rollback lacks %q", want)
		}
	}
}
