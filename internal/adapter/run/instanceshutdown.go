package run

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// Cloud Run's instance shutdown (#2945, #2955). Google's container contract
// (https://docs.cloud.google.com/run/docs/container-contract, read
// 2026-12-14) has two steps: "If an instance that is processing requests
// needs to be shut down, requests already being processed are given time to
// complete, and new incoming requests are routed to other instances"; then
// "Before shutting down an instance, Cloud Run sends a SIGTERM signal to all
// the containers in an instance, indicating the start of a 10 second period
// before the actual shutdown occurs, at which point Cloud Run sends a
// SIGKILL signal." The autoscaling page
// (https://docs.cloud.google.com/run/docs/about-instance-autoscaling) gives
// the in-flight requests "up to the value specified in the request timeout
// setting". The same 10 s holds for worker pools and for a task past its
// timeout, which have no requests to drain.
//
// Knative runs the first step itself: a revision pod being deleted (for
// scale-in, scale to zero, an old revision's retirement, or a delete of its
// service or revision) stops getting requests, its queue-proxy waits for the
// in-flight ones and then exits, and the user container's preStop
// (queue-proxy's /wait-for-drain) holds its SIGTERM until then. But
// Kubernetes has a single grace period for preStop and SIGTERM together, and
// Knative sets it to the revision's request timeout (BuildPodSpec in
// knative-v1.23.0's pkg/reconciler/revision/resources/deploy.go:
// TerminationGracePeriodSeconds = rev.Spec.TimeoutSeconds, 300 s by default,
// up to 3600, reconciled back if changed). So a container that ignores
// SIGTERM ran on for the rest of the request timeout after its drain, not
// 10 s.
//
// Nothing declarative separates the two. A 10 s pod grace (from the
// revision template, or a mutating admission policy on pod creation) would
// also cut the drain. Kubernetes v1.36 has no per-container grace (a
// container's lifecycle.stopSignal picks the signal, not the time), and an
// exec preStop that kills the process needs a shell and a kill in the
// user's image. Nor does the API help once the stop is under way: deleting
// the pod again with --grace-period=10 (#2944, #2948) shortened its
// deletionGracePeriodSeconds, but Kubernetes v1.36.4's kubelet stops a
// container with the grace it began the stop with; and while it is blocked
// in that stop the pod's status goes stale, reporting queue-proxy running
// for minutes after it exited (#2955: main run 49342179737's crossservice
// 25/36, and TestRunNFSVolumesAndCloudRunEnv on dc4eb2ca8, found the
// deleted service's busybox httpd, PID 1, still running and mounting its
// NFS volume three minutes on).
//
// So the instance reads the stop where it happens, on the pod's node. It
// watches its revision pods; for each pod being deleted it asks the node's
// container runtime (NodeRuntime, crictl) every shutdownPoll for the pod's
// containers. Once queue-proxy has exited (the drain is over, and the user
// containers have had their SIGTERM), it kills whatever of the pod still
// runs shutdownKill after queue-proxy's exit, as Cloud Run's SIGKILL. The
// kubelet's stop then returns; it unmounts the pod's volumes and finishes
// the deletion. While queue-proxy runs, in-flight requests keep the request
// timeout. In a worker pool, an instance or a job's task the pod spec
// carries the 10 s itself (terminationGracePeriodSeconds), as they have
// nothing to drain.

// shutdownGrace is Cloud Run's 10 s from SIGTERM to SIGKILL.
const shutdownGrace = 10

// queueProxy is Knative's sidecar that drains a revision pod's requests.
const queueProxy = "queue-proxy"

// NodeContainer is one of a pod's containers as its node's container
// runtime reports it.
type NodeContainer struct {
	ID, Name   string
	Running    bool
	FinishedAt time.Time // when an exited container exited; zero if unknown
}

// NodeRuntime reaches the container runtime of the cluster's nodes
// (internal/cluster's PodContainers and KillContainers on an instance).
type NodeRuntime struct {
	// Containers lists the containers, running or exited, of the pod
	// with uid on node.
	Containers func(ctx context.Context, node, uid string) ([]NodeContainer, error)
	// Kill sends SIGKILL to the containers ids on node.
	Kill func(ctx context.Context, node string, ids []string) error
}

// WithNodeRuntime lets the instance end a drained revision pod's containers
// 10 s after their SIGTERM; without it they run on for the rest of
// Knative's grace.
func (s *Server) WithNodeRuntime(n *NodeRuntime) *Server {
	s.nodeRuntime = n
	return s
}

// shutdownKill is how long after a pod's drain ends (its containers'
// SIGTERM) what still runs of it is killed: Cloud Run's 10 s.
var shutdownKill = shutdownGrace * time.Second

// shutdownPoll is how often a stopping pod's containers are read on its
// node.
var shutdownPoll = time.Second

// shutdownSlack is how long past a pod's deletionTimestamp, when the
// kubelet's own SIGKILL is due, its stop is still followed.
var shutdownSlack = time.Minute

// shutdownRetry is how long the watch waits before it is started again
// after kubectl ends (the API server closes a watch after a while).
var shutdownRetry = time.Second

// shutdownRound bounds one watch: kubectl is stopped and the watch started
// again, which lists every revision pod afresh, so a watch hung on a dead
// connection waits at most this long. shutdownCall bounds each call to a
// node, which runs in the background with no caller's deadline.
var (
	shutdownRound = 10 * time.Minute
	shutdownCall  = 30 * time.Second
)

// shutdownTimes are the shutdown's times, read once when the watch starts,
// so the goroutines it leaves behind never read the variables above.
type shutdownTimes struct{ kill, poll, slack, retry, round, call time.Duration }

func currentShutdownTimes() shutdownTimes {
	return shutdownTimes{kill: shutdownKill, poll: shutdownPoll, slack: shutdownSlack,
		retry: shutdownRetry, round: shutdownRound, call: shutdownCall}
}

// shutdownPod is the part of a pod the shutdown watch reads.
type shutdownPod struct {
	Metadata struct {
		Name                       string     `json:"name"`
		UID                        string     `json:"uid"`
		DeletionTimestamp          *time.Time `json:"deletionTimestamp"`
		DeletionGracePeriodSeconds *int64     `json:"deletionGracePeriodSeconds"`
	} `json:"metadata"`
	Spec struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
}

// stopping reports whether p is a pod being deleted on a node.
func (p *shutdownPod) stopping() bool {
	m := p.Metadata
	return m.Name != "" && m.UID != "" && m.DeletionTimestamp != nil && p.Spec.NodeName != ""
}

// stopBegan is when p's deletion was asked for, its deletionTimestamp less
// its grace: the kubelet's stop, and so the drain, began then.
func (p *shutdownPod) stopBegan() time.Time {
	m := p.Metadata
	if m.DeletionGracePeriodSeconds == nil {
		return *m.DeletionTimestamp
	}
	return m.DeletionTimestamp.Add(-time.Duration(*m.DeletionGracePeriodSeconds) * time.Second)
}

// drainEnd reads a stopping pod's containers: whether its drain is over
// (no queue-proxy runs) and when it ended. That is queue-proxy's exit (the
// last, should it have restarted), seen for one whose exit the runtime does
// not give, and never before the stop began: a pod whose queue-proxy
// exited earlier, or never ran, had nothing to drain. An exit at the very
// time the stop began is the drain's end as the exit's own stamp (#3346):
// began is read back from the pod's JSON, a wall-clock time only, while
// the exit may carry a monotonic reading; on a tie (common where the wall
// clock ticks in microseconds, as on macOS) began would put the kill on
// the wall clock, which drifts from elapsed time.
func drainEnd(cs []NodeContainer, began, seen time.Time) (time.Time, bool) {
	end := began
	for _, c := range cs {
		if c.Name != queueProxy {
			continue
		}
		if c.Running {
			return time.Time{}, false
		}
		at := c.FinishedAt
		if at.IsZero() {
			at = seen
		}
		if !at.Before(end) {
			end = at
		}
	}
	return end, true
}

// StartInstanceShutdown runs the revision pods' shutdown watch until ctx
// ends (an instance calls it; tests drive followStops themselves). Without
// a NodeRuntime there is nothing it can do. The instance starts it only
// once its cluster and Knative are ready (#3253), so a failure here is a
// real one.
func (s *Server) StartInstanceShutdown(ctx context.Context) {
	if s.nodeRuntime == nil {
		return
	}
	tm := currentShutdownTimes()
	go func() {
		warned := false
		for ctx.Err() == nil {
			err := s.watchShutdowns(ctx, tm)
			if errors.Is(err, k8s.ErrCannotStream) {
				return
			}
			if err != nil && ctx.Err() == nil && !warned {
				s.warnf("Cloud Run could not watch its instances' shutdown", "err", err)
				warned = true
			} else if err == nil {
				warned = false
			}
			select {
			case <-ctx.Done():
			case <-time.After(tm.retry):
			}
		}
	}()
}

// watchShutdowns follows the revision pods (kubectl get -w prints each one
// first, then each change) and each stopping pod's stop, until kubectl
// ends.
func (s *Server) watchShutdowns(ctx context.Context, tm shutdownTimes) error {
	round, cancel := context.WithTimeout(ctx, tm.round)
	defer cancel()
	out, wait, err := s.kn.Kube.Stream(round, "get", "pods", "-l", labelKnativeRevision, "--watch", "-o", "json")
	if err != nil {
		return err
	}
	readErr := s.followStops(ctx, out, tm)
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

// followStops reads a stream of pods and follows each stopping pod's stop
// on its node, once per pod however often the stream prints it.
func (s *Server) followStops(ctx context.Context, pods io.Reader, tm shutdownTimes) error {
	dec := json.NewDecoder(pods)
	for {
		var p shutdownPod
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if !p.stopping() {
			continue
		}
		if _, followed := s.stopping.LoadOrStore(p.Metadata.UID, true); followed {
			continue
		}
		go func() {
			s.killAfterDrain(ctx, p, tm)
			// The pod is gone, or going, by now; a UID is never reused.
			time.AfterFunc(tm.round, func() { s.stopping.Delete(p.Metadata.UID) })
		}()
	}
}

// killAfterDrain follows stopping pod p on its node until nothing of it
// runs, and kills what still runs shutdownKill after its drain ended. It
// gives up shutdownSlack after p's deletionTimestamp, by when the kubelet
// has killed it itself, or when ctx ends.
func (s *Server) killAfterDrain(ctx context.Context, p shutdownPod, tm shutdownTimes) {
	node, uid, name := p.Spec.NodeName, p.Metadata.UID, p.Metadata.Name
	began, until := p.stopBegan(), p.Metadata.DeletionTimestamp.Add(tm.slack)
	// seen is when the drain was first seen over; deadline is when what
	// still runs is killed, armed for the drain that ended at armed.
	var seen, armed, deadline time.Time
	warned := false
	for ctx.Err() == nil && time.Now().Before(until) {
		cctx, cancel := context.WithTimeout(ctx, tm.call)
		cs, err := s.nodeRuntime.Containers(cctx, node, uid)
		cancel()
		var running []string
		for _, c := range cs {
			if c.Running {
				running = append(running, c.ID)
			}
		}
		switch {
		case err != nil:
			if !warned && ctx.Err() == nil {
				slog.Warn("Cloud Run could not read a stopping instance's containers", "pod", name, "node", node, "err", err)
				warned = true
			}
		case len(running) == 0:
			return
		default:
			now, at := time.Now(), seen
			if at.IsZero() {
				at = now
			}
			end, drained := drainEnd(cs, began, at)
			if !drained {
				break
			}
			seen = at
			if armed.IsZero() || !end.Equal(armed) {
				// Armed on the monotonic clock (#3346): what is left of
				// shutdownKill after end is measured once, and the kill
				// waits it out in elapsed time, so a wall clock that
				// slews or steps meanwhile cannot bring Cloud Run's
				// SIGKILL in before its grace after the SIGTERM.
				armed, deadline = end, now.Add(end.Add(tm.kill).Sub(now))
			}
			if now.Before(deadline) {
				break
			}
			kctx, cancel := context.WithTimeout(ctx, tm.call)
			err := s.nodeRuntime.Kill(kctx, node, running)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("Cloud Run could not stop a shut-down instance", "pod", name, "node", node, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(tm.poll):
		}
	}
}
