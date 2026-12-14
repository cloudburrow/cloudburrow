package cluster

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// stopRunner answers docker stop and docker inspect from scripts, one
// answer a call, and everything else as fakeRunner does.
type stopRunner struct {
	*fakeRunner
	mu      sync.Mutex
	stops   []result
	inspect []string
}

func (s *stopRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	stop := strings.HasPrefix(cmd, "docker stop ")
	if !stop && !strings.HasPrefix(cmd, "docker inspect -f {{.State.Running}} ") {
		return s.fakeRunner.Run(ctx, name, args...)
	}
	s.fakeRunner.mu.Lock()
	s.fakeRunner.calls = append(s.fakeRunner.calls, cmd)
	s.fakeRunner.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if stop {
		r := s.stops[0]
		if len(s.stops) > 1 {
			s.stops = s.stops[1:]
		}
		return r.out, r.err
	}
	out := s.inspect[0]
	if len(s.inspect) > 1 {
		s.inspect = s.inspect[1:]
	}
	return out, nil
}

var errMissedExit = errors.New("exit status 1: Error response from daemon: cannot stop container: cloudburrow-ci-control-plane: " +
	"tried to kill container, but did not receive an exit event")

func newStopCluster(t *testing.T, s *stopRunner) *Cluster {
	t.Helper()
	s.fakeRunner = newRunner().
		script("kind get clusters", "cloudburrow-ci\n", nil).
		script("kind get nodes", "cloudburrow-ci-control-plane\n", nil).
		script("docker info", "29.0.0\n", nil)
	c := newTestCluster(t, s, "cloudburrow-ci")
	c.stopPause = 0
	return c
}

// TestStopWaitsForAMissedExitEvent (main run 49172733506, run 4/29): Docker
// killed the node but missed its exit event; Stop asks again until Docker
// says it is stopped, rather than failing the stop and leaving a node Docker
// lists as running.
func TestStopWaitsForAMissedExitEvent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		stops   []result
		inspect []string
		want    bool
		nStops  int
	}{
		{"stopped on the second ask", []result{{err: errMissedExit}, {}}, []string{"true"}, true, 2},
		{"Docker caught the exit meanwhile", []result{{err: errMissedExit}}, []string{"false"}, true, 1},
		{"never", []result{{err: errMissedExit}}, []string{"true"}, false, stopNodeTries},
		{"another error is not retried", []result{{err: errors.New("exit status 1: No such container")}}, []string{"true"}, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &stopRunner{stops: tc.stops, inspect: tc.inspect}
			c := newStopCluster(t, s)
			err := c.Stop(context.Background())
			if (err == nil) != tc.want {
				t.Fatalf("Stop() = %v, want success %v", err, tc.want)
			}
			if n := s.callsContaining("docker stop cloudburrow-ci-control-plane"); n != tc.nStops {
				t.Errorf("docker stop ran %d times, want %d", n, tc.nStops)
			}
			if s.ran("kind delete") || s.ran("docker rm") || s.ran("docker kill") {
				t.Error("Stop() removed or killed the node; stop must preserve it")
			}
		})
	}
}
