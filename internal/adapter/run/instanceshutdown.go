package run

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// Cloud Run's instance shutdown (#2945). Google's container contract
// (https://docs.cloud.google.com/run/docs/container-contract, read
// 2026-12-14) has two steps: "If an instance that is processing requests
// needs to be shut down, requests already being processed are given time to
// complete, and new incoming requests are routed to other instances"; then
// "Before shutting down an instance, Cloud Run sends a SIGTERM signal to all
// the containers in an instance, indicating the start of a 10 second period
// before the actual shutdown occurs, at which point Cloud Run sends a
// SIGKILL signal." The same holds for worker pools and for a task past its
// timeout, which have no requests to drain.
//
// Knative runs the first step itself: a revision pod being deleted (for
// scale-in, scale to zero, an old revision's retirement, or a delete) stops
// getting requests, its queue-proxy waits for the in-flight ones and then
// exits, and the user container's preStop (queue-proxy's /wait-for-drain)
// holds its SIGTERM until then. But Kubernetes has a single grace period for
// preStop and SIGTERM together, and Knative sets it to the revision's
// request timeout (BuildPodSpec in knative-v1.23.0's
// pkg/reconciler/revision/resources/deploy.go: TerminationGracePeriodSeconds
// = rev.Spec.TimeoutSeconds, 300 s by default, up to 3600, reconciled back
// if changed). So a container that ignores SIGTERM ran on for the rest of
// the request timeout after its drain, not 10 s. No declarative setting
// separates the two: a 10 s pod grace (from the revision template, or a
// mutating admission policy on pod creation) would also cut the drain, and
// kill in-flight requests after 10 s, where Cloud Run lets them run to the
// request timeout.
//
// So the instance watches its revision pods, and once a terminating pod's
// queue-proxy has stopped (its drain is over and the user container has had
// its SIGTERM), deletes the pod again with Cloud Run's 10 s grace: the API
// server shortens a pending deletion's grace, never lengthens it. That alone
// does not end the container: the kubelet (v1.36.4, kind's node) stops a
// container with the grace it began the stop with, and a later, shorter
// deletionGracePeriodSeconds changes the API object but not that stop.
// Main run 49342179737's crossservice 25/36 (Landing 223) and a local run
// of TestRunNFSVolumesAndCloudRunEnv on dc4eb2ca8 each found the deleted
// service's busybox httpd (PID 1, which ignores SIGTERM) running three
// minutes on, its pod at a 10 s grace, one Killing event per container, and
// its NFS volume still mounted. So 10 s after it sees the drain end, the
// instance stops whatever of the pod still runs on its node, at the
// container runtime, at once (NodeStop: SIGKILL), as Cloud Run does; the
// kubelet's stop then returns, and it unmounts the pod's volumes and
// finishes the deletion. In a worker pool, an instance or a job's task the
// pod spec carries the 10 s itself (terminationGracePeriodSeconds), as they
// have nothing to drain.

// NodeStop stops, at once, every container of pod (in namespace) still
// running on node, the cluster's node the pod was scheduled to; it does
// nothing where none runs.
type NodeStop func(ctx context.Context, node, namespace, pod string) error

// WithNodeStop ends a drained revision pod's containers 10 s after their
// SIGTERM: without it they run on for the rest of Knative's grace.
func (s *Server) WithNodeStop(f NodeStop) *Server {
	s.nodeStop = f
	return s
}

// shutdownKill is how long after a pod's drain ends (its user container's
// SIGTERM) its containers are stopped: Cloud Run's 10 s.
var shutdownKill = shutdownGrace * time.Second

// shutdownGrace is Cloud Run's 10 s from SIGTERM to SIGKILL.
const shutdownGrace = 10

// queueProxy is Knative's sidecar that drains a revision pod's requests.
const queueProxy = "queue-proxy"

// shutdownRetry is how long the watch waits before it is started again
// after kubectl ends (the API server closes a watch after a while).
var shutdownRetry = time.Second

// shutdownRound bounds one watch: kubectl is stopped and the watch started
// again, which lists every revision pod afresh, so a watch hung on a dead
// connection, or a pod whose re-delete failed, waits at most this long.
// shutdownCall bounds each other kubectl call of the shutdown code (this
// watch's re-deletes and shutdown.go's), which runs in the background with
// no caller's deadline.
var (
	shutdownRound = 10 * time.Minute
	shutdownCall  = 30 * time.Second
)

// shutdownPod is the part of a pod the shutdown watch reads.
type shutdownPod struct {
	Metadata struct {
		Name                       string     `json:"name"`
		Namespace                  string     `json:"namespace"`
		UID                        string     `json:"uid"`
		DeletionTimestamp          *time.Time `json:"deletionTimestamp"`
		DeletionGracePeriodSeconds *int64     `json:"deletionGracePeriodSeconds"`
	} `json:"metadata"`
	Spec struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		ContainerStatuses []struct {
			Name  string `json:"name"`
			State struct {
				Running *struct{} `json:"running"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

// drainedLongShutdown reports whether p is a revision pod being deleted with
// a grace longer than Cloud Run's whose requests are drained: its
// queue-proxy is not running (it exits once the in-flight requests are done,
// and a pod that never started one had none).
func (p *shutdownPod) drainedLongShutdown() bool {
	m := p.Metadata
	if m.DeletionGracePeriodSeconds != nil && *m.DeletionGracePeriodSeconds <= shutdownGrace {
		return false
	}
	return p.drained()
}

// drained reports whether p is a revision pod being deleted whose requests
// are drained (its queue-proxy is not running), whatever its grace: its
// user container has had its SIGTERM.
func (p *shutdownPod) drained() bool {
	m := p.Metadata
	if m.Name == "" || m.DeletionTimestamp == nil {
		return false
	}
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == queueProxy && c.State.Running != nil {
			return false
		}
	}
	return true
}

// stopAfterGrace stops what still runs of drained pod p on its node
// shutdownKill from now, once per pod however often the watch prints it.
// It runs apart from the watch, which it does not hold up.
func (s *Server) stopAfterGrace(ctx context.Context, p *shutdownPod) {
	m := p.Metadata
	if s.nodeStop == nil || p.Spec.NodeName == "" {
		return
	}
	ns := m.Namespace
	if ns == "" {
		ns = WorkloadNamespace
	}
	key := ns + "/" + m.Name + "/" + m.UID
	if _, scheduled := s.stopping.LoadOrStore(key, true); scheduled {
		return
	}
	node, name := p.Spec.NodeName, m.Name
	go func() {
		select {
		case <-ctx.Done():
			s.stopping.Delete(key)
			return
		case <-time.After(shutdownKill):
		}
		sctx, cancel := context.WithTimeout(ctx, shutdownCall)
		err := s.nodeStop(sctx, node, ns, name)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("Cloud Run could not stop a shut-down instance's containers", "pod", name, "node", node, "err", err)
		}
		// The pod is gone, or going, by now; its UID is never reused.
		time.AfterFunc(shutdownRound, func() { s.stopping.Delete(key) })
	}()
}

// StartInstanceShutdown runs the revision pods' shutdown watch until ctx
// ends (an instance calls it; tests drive shortenDrained themselves).
func (s *Server) StartInstanceShutdown(ctx context.Context) {
	retry := shutdownRetry
	go func() {
		warned := false
		for ctx.Err() == nil {
			err := s.watchShutdowns(ctx)
			if errors.Is(err, k8s.ErrCannotStream) {
				return
			}
			if err != nil && ctx.Err() == nil && !warned {
				slog.Warn("Cloud Run could not watch its instances' shutdown", "err", err)
				warned = true
			} else if err == nil {
				warned = false
			}
			select {
			case <-ctx.Done():
			case <-time.After(retry):
			}
		}
	}()
}

// watchShutdowns follows the revision pods (kubectl get -w prints each one
// first, then each change) and shortens each drained pod's shutdown, until
// kubectl ends.
func (s *Server) watchShutdowns(ctx context.Context) error {
	round, cancel := context.WithTimeout(ctx, shutdownRound)
	defer cancel()
	out, wait, err := s.kn.Kube.Stream(round, "get", "pods", "-l", labelKnativeRevisionPod, "--watch", "-o", "json")
	if err != nil {
		return err
	}
	readErr := s.shortenDrained(ctx, out)
	_ = out.Close()
	werr := wait()
	if round.Err() != nil {
		// The round's end (or the instance's) stopped kubectl.
		return nil
	}
	if werr != nil {
		return werr
	}
	return readErr
}

// shortenDrained reads a stream of pods and deletes each drained pod with a
// longer grace again with Cloud Run's.
func (s *Server) shortenDrained(ctx context.Context, pods io.Reader) error {
	dec := json.NewDecoder(pods)
	for {
		var p shutdownPod
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if p.drained() {
			s.stopAfterGrace(ctx, &p)
		}
		if !p.drainedLongShutdown() {
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, shutdownCall)
		_, err := s.kn.Kube.Do(dctx, "", "delete", "pod", p.Metadata.Name, "--ignore-not-found", "--wait=false",
			"--grace-period="+strconv.Itoa(shutdownGrace))
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("Cloud Run could not shorten an instance's shutdown", "pod", p.Metadata.Name, "err", err)
		}
	}
}

// labelKnativeRevisionPod selects every Knative revision pod.
const labelKnativeRevisionPod = "serving.knative.dev/revision"
