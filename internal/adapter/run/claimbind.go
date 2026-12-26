package run

import (
	"context"
	"strings"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// A service's NFS (#1448) and Cloud Storage (#1474) volumes are claims
// pre-bound to their PersistentVolumes (nfsClaims, gcsClaims). Pre-bound
// is not bound: the cluster's PersistentVolume controller binds the pair
// on its next sync of the claim, and until it has, the scheduler refuses
// any pod that mounts the claim with "pod has unbound immediate
// PersistentVolumeClaims". Applied in the same request as the Knative
// Service, the claim raced its revision's first pod, and on a loaded node
// the pod lost: Knative copied the scheduler's message into the
// revision's ResourcesAvailable condition and the deployment was failed
// on it (#3356, main run 50936363148), though the pod schedules once the
// claim binds. On Cloud Run, a service with an NFS volume deploys.
//
// So the claims are applied, and bound, before the Knative Service is.

// claimBindTimeout bounds how long a deployment waits for its claims to
// bind before it applies the Knative Service anyway; awaitReady then waits
// out the scheduler's refusal (unboundClaim) within the readiness bound,
// and reports it if it is still the reason there.
var claimBindTimeout = time.Minute

// claimBindPoll is how often a claim's phase is read while it binds.
var claimBindPoll = 250 * time.Millisecond

// volumeClaims renders the PersistentVolumes and claims a service's
// volumes mount, and names the claims.
func volumeClaims(namespace, instance, project, serviceAccount string, volumes []*runpb.Volume) (string, []string) {
	var names []string
	seen := map[string]bool{}
	for _, v := range volumes {
		var name string
		switch {
		case v.GetNfs() != nil:
			name = nfsClaimName(v.GetNfs())
		case v.GetGcs() != nil:
			name = gcsMountName(project, serviceAccount, v.GetGcs())
		default:
			continue
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return nfsClaims(namespace, instance, volumes) + gcsClaims(namespace, instance, project, serviceAccount, volumes), names
}

// bindClaims applies the claims a service's volumes mount and waits, up to
// claimBindTimeout, until each is Bound, so the revision's first pod is
// never scheduled against a claim the cluster has not bound yet. Only a
// failure to apply them is an error: a claim still Pending at the bound is
// left to awaitReady, which waits for it with the revision.
func (s *Server) bindClaims(ctx context.Context, project, serviceAccount string, volumes []*runpb.Volume) error {
	manifest, names := volumeClaims(s.kn.namespace(), s.instance, project, serviceAccount, volumes)
	if len(names) == 0 {
		return nil
	}
	if err := s.kn.Kube.Apply(ctx, manifest, k8s.ApplyOptions{}); err != nil {
		return apierror.Internal(err, "apply the volumes' claims: %s", strings.TrimSpace(err.Error()))
	}
	deadline := time.Now().Add(claimBindTimeout)
	for _, name := range names {
		for {
			phase, err := s.kn.Kube.Get(ctx, resPVC, name, "jsonpath={.status.phase}")
			if err == nil && strings.TrimSpace(phase) == "Bound" {
				break
			}
			if !time.Now().Before(deadline) {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(claimBindPoll):
			}
		}
	}
	return nil
}

// unboundClaim reports whether a revision's failure is the scheduler
// refusing its pod because a claim it mounts is not bound yet (bindClaims):
// Knative marks the revision failed on the pod's first PodScheduled=False,
// and marks it ready again once the claim binds and the pod runs.
func unboundClaim(msg string) bool {
	return strings.Contains(msg, "unbound immediate PersistentVolumeClaims")
}
