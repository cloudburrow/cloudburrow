package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// A pool node joins with a bootstrap token made just before (join), and
// kubeadm join's discovery takes the cluster's identity from kube-public's
// cluster-info only once the controller manager's bootstrap signer has
// signed it with that token (its jws-kubeconfig-<token ID> key). The
// signer signs only when an informer event reaches it (the token's Secret
// or cluster-info added or changed), and does not retry a sync whose
// update failed: one event lost, or an update refused, leaves the token
// unsigned until the next event, and nothing else in a new cluster makes
// one. kubeadm then polls cluster-info for its discovery timeout (5
// minutes) and fails, "could not find a JWS signature in the cluster-info
// ConfigMap for token ID" (main run 49075073682, gke 13/32: a new
// cluster's only node pool, after 5 minutes, and CREATE_CLUSTER failed).
//
// So join waits for the signature before kubeadm join, and touches the
// token's Secret (an annotation) while it is missing, an event the signer
// signs on. A signature that still does not come fails the join with the
// controller manager's last log lines, which say why.

// tokenSignWait is how long join waits for the token's signature, and
// tokenSignNudge how often it touches the token's Secret meanwhile.
var (
	tokenSignWait  = 90 * time.Second
	tokenSignNudge = 10 * time.Second
)

// tokenSigned reads cluster-info on the control plane and reports whether
// it holds a signature for the token ID; known is false when the output
// was no ConfigMap (nothing to judge by).
func tokenSigned(ctx context.Context, r Runner, cp, id string) (signed, known bool, err error) {
	raw, err := r.Run(ctx, "docker", "exec", cp, "kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf",
		"-n", "kube-public", "get", "configmap", "cluster-info", "-o", "json")
	if err != nil {
		return false, false, err
	}
	if strings.TrimSpace(raw) == "" {
		return false, false, nil
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &cm); err != nil {
		return false, false, fmt.Errorf("read cluster-info: %w", err)
	}
	return cm.Data["jws-kubeconfig-"+id] != "", true, nil
}

// waitTokenSigned waits until cluster-info is signed with token's ID,
// touching the token's Secret every tokenSignNudge while it is not.
func waitTokenSigned(ctx context.Context, r Runner, kind, token string) error {
	id, _, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || id == "" {
		return nil // no token ID to look for: kubeadm join refuses it
	}
	cp := kind + "-control-plane"
	start := time.Now()
	deadline := start.Add(tokenSignWait)
	nudged, nudges := start, 0
	var lastErr error
	for {
		signed, known, err := tokenSigned(ctx, r, cp, id)
		switch {
		case err == nil && !known:
			return nil // no ConfigMap read back: kubeadm join judges
		case err == nil && signed:
			return nil
		case err != nil:
			lastErr = err
		}
		now := time.Now()
		if now.After(deadline) {
			why := "cluster-info has no signature for it"
			if lastErr != nil && !known {
				why = lastErr.Error()
			}
			logs, _ := r.Run(context.WithoutCancel(ctx), "docker", "exec", cp, "sh", "-c",
				`crictl logs --tail 15 "$(crictl ps -a -q --name kube-controller-manager | head -n1)" 2>&1`)
			return fmt.Errorf("the bootstrap token %s was not signed into kube-public's cluster-info in %s (%d nudges): %s; the controller manager's last log lines:\n%s",
				id, tokenSignWait, nudges, why, strings.TrimSpace(logs))
		}
		if now.Sub(nudged) >= tokenSignNudge {
			nudged, nudges = now, nudges+1
			_, _ = r.Run(ctx, "docker", "exec", cp, "kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf",
				"-n", "kube-system", "annotate", "--overwrite", "secret", "bootstrap-token-"+id,
				fmt.Sprintf("cloudburrow.dev/sign-nudge=%d", nudges))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
