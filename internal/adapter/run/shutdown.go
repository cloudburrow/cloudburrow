package run

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"time"
)

// shutdownGraceSeconds is Cloud Run's instance shutdown: "Before shutting
// down an instance, Cloud Run sends a SIGTERM signal to all the containers
// in an instance, indicating the start of a 10 second period before the
// actual shutdown occurs, at which point Cloud Run sends a SIGKILL signal"
// (https://cloud.google.com/run/docs/container-contract, read 2026-12-14).
const shutdownGraceSeconds = 10

// Knative gives a revision's pods its request timeout as their termination
// grace (BuildPodSpec in knative-v1.23.0's
// pkg/reconciler/revision/resources/deploy.go: TerminationGracePeriodSeconds
// = rev.Spec.TimeoutSeconds, 300 s by default, up to 3600), and reconciles
// any other value back. So a deleted service's container that does not
// exit on SIGTERM (busybox httpd as PID 1 ignores it) ran on for five
// minutes instead of Cloud Run's ten seconds, still mounting its volumes:
// main run 49301631734's crossservice 25/36 TestRunNFSVolumesAndCloudRunEnv
// found its revision's pod mounting the NFS server three minutes after
// DeleteService. shortenShutdown cuts each pod's grace to Cloud Run's once
// the garbage collector has begun deleting it.
var (
	shutdownWatch = time.Minute
	shutdownEvery = time.Second
)

// shortenShutdown watches the pods of selector (a deleted service's or
// revision's) until none is left, or for shutdownWatch, and deletes each
// that is already terminating with a longer grace again with Cloud Run's:
// the API server shortens a pending deletion's grace, never lengthens it. A
// pod not yet terminating is left alone, since its ReplicaSet, still alive,
// would only start another; the garbage collector deletes it after its
// owners. On an instance (CollectVolumesInTheBackground) it runs apart from
// the request, which it does not hold up.
func (s *Server) shortenShutdown(ctx context.Context, selector string) {
	ctx = context.WithoutCancel(ctx)
	if s.volumeGCAsync {
		go s.shortenShutdownNow(ctx, selector)
		return
	}
	s.shortenShutdownNow(ctx, selector)
}

func (s *Server) shortenShutdownNow(ctx context.Context, selector string) {
	for deadline := time.Now().Add(shutdownWatch); ; time.Sleep(shutdownEvery) {
		lctx, cancel := context.WithTimeout(ctx, shutdownCall)
		out, err := s.kn.Kube.List(lctx, "pods", selector, "json")
		cancel()
		if err != nil {
			slog.Warn("Cloud Run could not read a deleted workload's pods", "selector", selector, "err", err)
			return
		}
		pods, err := terminatingPods(out)
		if err != nil {
			slog.Warn("Cloud Run could not read a deleted workload's pods", "selector", selector, "err", err)
			return
		}
		if pods == nil {
			return
		}
		for _, name := range pods {
			dctx, cancel := context.WithTimeout(ctx, shutdownCall)
			_, err := s.kn.Kube.Do(dctx, "", "delete", "pod", name, "--ignore-not-found", "--wait=false",
				"--grace-period="+strconv.Itoa(shutdownGraceSeconds))
			cancel()
			if err != nil {
				slog.Warn("Cloud Run could not shorten a pod's shutdown", "pod", name, "err", err)
			}
		}
		if time.Now().After(deadline) {
			return
		}
	}
}

// terminatingPods reads a `kubectl get pods -o json` list: nil when it is
// empty, otherwise the names of the pods being deleted with a grace longer
// than Cloud Run's (empty, not nil, when there are pods but none of those).
func terminatingPods(list string) ([]string, error) {
	var pods struct {
		Items []struct {
			Metadata struct {
				Name                       string
				DeletionTimestamp          *time.Time `json:"deletionTimestamp"`
				DeletionGracePeriodSeconds *int64     `json:"deletionGracePeriodSeconds"`
			}
		}
	}
	if err := json.Unmarshal([]byte(list), &pods); err != nil {
		return nil, err
	}
	if len(pods.Items) == 0 {
		return nil, nil
	}
	out := []string{}
	for _, p := range pods.Items {
		m := p.Metadata
		if m.DeletionTimestamp != nil && (m.DeletionGracePeriodSeconds == nil || *m.DeletionGracePeriodSeconds > shutdownGraceSeconds) {
			out = append(out, m.Name)
		}
	}
	return out, nil
}
