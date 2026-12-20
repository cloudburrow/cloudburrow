package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A command exec'd in a Cloud SQL server's container ends with exit code
// 137 (SIGKILL) when the container stops under it: the server, its PID 1,
// exited, and the runtime killed every process left in the container
// (#3271, main run 50653369764: a MySQL standby's account creation). The
// server is restarted by the kubelet, so a command that may run again
// (mysqlSystemAccounts', whose statements are CREATE USER IF NOT EXISTS,
// ALTER USER and GRANT) runs again once the server is back, a new
// container that is ready. A kill with no restart, or more restarts than
// serverRestartRetries, is the error, with the server's state: its
// restarts and how its last container ended.

// serverState is a server Deployment's pod and its server container.
type serverState struct {
	Pod, Container string
	Ready          bool
	Restarts       int
	// Last is how the container's previous run ended: its reason, exit
	// code and time, or "".
	Last string
}

// incarnation names one run of the server: its pod and container.
func (s serverState) incarnation() string { return s.Pod + "/" + s.Container }

func (s serverState) String() string {
	if s.Pod == "" {
		return "no pod"
	}
	desc := fmt.Sprintf("pod %s, ready %v, %d restarts", s.Pod, s.Ready, s.Restarts)
	if s.Last != "" {
		desc += ", last ended " + s.Last
	}
	return desc
}

// serverStateJSONPath prints a serverState line per pod of the server's
// Deployment that is not being deleted, for parseServerStates.
func serverStateJSONPath(container string) string {
	return `jsonpath={range .items[*]}{.metadata.name}{"\t"}{.metadata.deletionTimestamp}{"\t"}` +
		`{range .status.containerStatuses[?(@.name=="` + container + `")]}{.containerID}{"\t"}{.ready}{"\t"}{.restartCount}{"\t"}` +
		`{.lastState.terminated.reason}{"\t"}{.lastState.terminated.exitCode}{"\t"}{.lastState.terminated.finishedAt}{end}{"\n"}{end}`
}

// parseServerStates reads serverStateJSONPath's lines, leaving out pods
// being deleted.
func parseServerStates(out string) []serverState {
	var states []serverState
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "\t")
		for len(f) < 8 {
			f = append(f, "")
		}
		if f[1] != "" {
			continue
		}
		s := serverState{Pod: f[0], Container: f[2], Ready: f[3] == "true"}
		s.Restarts, _ = strconv.Atoi(f[4])
		if f[5] != "" || f[6] != "" {
			s.Last = strings.TrimSpace(fmt.Sprintf("%s (exit code %s) at %s", f[5], f[6], f[7]))
		}
		states = append(states, s)
	}
	return states
}

// serverState is deployment's server: its one pod not being deleted.
func (p *sqlProvisioner) serverState(ctx context.Context, deployment string) (serverState, error) {
	out, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "get", "pods", "-l", "app="+deployment, "-o", serverStateJSONPath(deployment))
	if err != nil {
		return serverState{}, err
	}
	states := parseServerStates(out)
	if len(states) != 1 {
		return serverState{}, fmt.Errorf("deployment %s has %d pods running", deployment, len(states))
	}
	return states[0], nil
}

// killedExec is whether err is an exec's whose command was killed by
// SIGKILL (kubectl's "command terminated with exit code 137").
func killedExec(err error) bool {
	return err != nil && strings.Contains(err.Error(), "exit code 137")
}

const (
	// serverRestartRetries is how many restarts of the server a command
	// is run again across.
	serverRestartRetries = 3
	// serverRestartWait is how long a killed command's server is given to
	// come back in a new container, and serverRestartSettle how long a
	// ready server whose container did not change is watched before the
	// kill is taken as no restart.
	serverRestartWait   = 2 * time.Minute
	serverRestartSettle = 15 * time.Second
)

// serverRestarts is execAcrossRestarts' view of the server.
type serverRestarts struct {
	state func(ctx context.Context) (serverState, error)
	// tick is the poll interval; sleep waits it (a test's is instant).
	tick  time.Duration
	sleep func(ctx context.Context, d time.Duration) error
	logf  func(format string, args ...any)
	// wait and settle are serverRestartWait and serverRestartSettle.
	wait, settle time.Duration
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// execAcrossRestarts runs run, a command in the server's container, and
// runs it again when it was killed because the server's container was
// replaced (it restarted, or its pod was), once the new one is ready. Any
// other failure, a kill with no restart, or a kill after
// serverRestartRetries restarts, is returned with the server's state.
func execAcrossRestarts(ctx context.Context, r serverRestarts, what string, run func() error) error {
	before, _ := r.state(ctx)
	for restarts := 0; ; restarts++ {
		err := run()
		if err == nil || !killedExec(err) {
			return err
		}
		after, changed := r.replaced(ctx, before)
		if !changed {
			return fmt.Errorf("%w (killed with no restart of the server: %s)", err, after)
		}
		if restarts >= serverRestartRetries {
			return fmt.Errorf("%w (the server restarted %d times while it ran: %s)", err, restarts+1, after)
		}
		r.logf("%s was killed when its server's container was replaced (%s); running it again", what, after)
		before = after
	}
}

// replaced waits for the server to be ready in a container other than
// before's; it returns the server's state, and false when it stays in
// before's container (ready for r.settle) or is not back within r.wait.
func (r serverRestarts) replaced(ctx context.Context, before serverState) (serverState, bool) {
	var last serverState
	if before.Container == "" {
		// Not known before the command: no restart can be told apart.
		last, _ = r.state(ctx)
		return last, false
	}
	var same time.Duration
	for waited := time.Duration(0); waited <= r.wait; waited += r.tick {
		s, err := r.state(ctx)
		if err == nil {
			last = s
			if s.Ready && s.Container != "" && s.incarnation() != before.incarnation() {
				return s, true
			}
			if s.Ready && s.incarnation() == before.incarnation() && s.Restarts == before.Restarts {
				same += r.tick
				if same >= r.settle {
					return s, false
				}
			} else {
				same = 0
			}
		}
		if r.sleep(ctx, r.tick) != nil {
			break
		}
	}
	return last, false
}

// restarts is execAcrossRestarts' view of deployment's server.
func (p *sqlProvisioner) restarts(deployment string) serverRestarts {
	return serverRestarts{
		state: func(ctx context.Context) (serverState, error) { return p.serverState(ctx, deployment) },
		tick:  time.Second, sleep: sleepCtx, logf: p.logf,
		wait: serverRestartWait, settle: serverRestartSettle,
	}
}
