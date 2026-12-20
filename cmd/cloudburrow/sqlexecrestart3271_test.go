package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestParseServerStates3271 reads serverStateJSONPath's lines: a pod
// being deleted is left out, and the previous run's end is kept.
func TestParseServerStates3271(t *testing.T) {
	out := "sqlha-a-1\t2026-12-20T17:49:08Z\tcontainerd://old\tfalse\t1\t\t\t\n" +
		"sqlha-a-2\t\tcontainerd://new\ttrue\t1\tError\t127\t2026-12-20T17:49:46Z\n"
	got := parseServerStates(out)
	if len(got) != 1 {
		t.Fatalf("states %+v, want the one pod not being deleted", got)
	}
	s := got[0]
	if s.Pod != "sqlha-a-2" || s.Container != "containerd://new" || !s.Ready || s.Restarts != 1 ||
		s.Last != "Error (exit code 127) at 2026-12-20T17:49:46Z" {
		t.Errorf("state %+v", s)
	}
	if want := "jsonpath={range .items[*]}"; !strings.HasPrefix(serverStateJSONPath("sqlha-a"), want) ||
		!strings.Contains(serverStateJSONPath("sqlha-a"), `@.name=="sqlha-a"`) {
		t.Errorf("jsonpath %s", serverStateJSONPath("sqlha-a"))
	}
}

// killed137 is the error nodeExec returns when the command was killed.
var killed137 = errors.New("sh: exit status 137: command terminated with exit code 137")

// fakeServer serves execAcrossRestarts the states of states, one a poll,
// the last one from then on.
type fakeServer struct {
	states []serverState
	polls  int
	logs   []string
}

func (f *fakeServer) restarts() serverRestarts {
	return serverRestarts{
		state: func(context.Context) (serverState, error) {
			s := f.states[min(f.polls, len(f.states)-1)]
			f.polls++
			return s, nil
		},
		tick:  time.Second,
		sleep: func(context.Context, time.Duration) error { return nil },
		logf:  func(format string, args ...any) { f.logs = append(f.logs, fmt.Sprintf(format, args...)) },
		wait:  serverRestartWait, settle: serverRestartSettle,
	}
}

var (
	runOne     = serverState{Pod: "p", Container: "c1", Ready: true}
	runOneDown = serverState{Pod: "p", Container: "c1", Ready: false}
	runTwo     = serverState{Pod: "p", Container: "c2", Ready: true, Restarts: 1, Last: "Error (exit code 137) at t"}
)

// TestExecAcrossRestarts3271 (#3271): a command killed (exit code 137)
// because its server's container was replaced runs again once the new
// container is ready; a kill with no restart, any other failure, and
// kills past serverRestartRetries restarts are errors, never retried
// silently, naming the server's state.
func TestExecAcrossRestarts3271(t *testing.T) {
	ctx := context.Background()

	t.Run("restarted", func(t *testing.T) {
		f := &fakeServer{states: []serverState{runOne, runOneDown, runOneDown, runTwo}}
		runs := 0
		err := execAcrossRestarts(ctx, f.restarts(), "the accounts", func() error {
			runs++
			if runs == 1 {
				return killed137
			}
			return nil
		})
		if err != nil || runs != 2 {
			t.Fatalf("err %v after %d runs, want success on the second", err, runs)
		}
		if len(f.logs) != 1 || !strings.Contains(f.logs[0], "the accounts was killed") || !strings.Contains(f.logs[0], "1 restarts") {
			t.Errorf("logs %q", f.logs)
		}
	})

	t.Run("no restart", func(t *testing.T) {
		f := &fakeServer{states: []serverState{runOne}}
		runs := 0
		err := execAcrossRestarts(ctx, f.restarts(), "the accounts", func() error { runs++; return killed137 })
		if runs != 1 || !errors.Is(err, killed137) || !strings.Contains(err.Error(), "killed with no restart of the server: pod p, ready true, 0 restarts") {
			t.Fatalf("err %v after %d runs", err, runs)
		}
		if limit := int(serverRestartSettle/time.Second) + 2; f.polls > limit {
			t.Errorf("%d polls of a server that did not restart, want at most %d", f.polls, limit)
		}
	})

	t.Run("other failure", func(t *testing.T) {
		f := &fakeServer{states: []serverState{runOne, runTwo}}
		bad := errors.New("sh: exit status 1: command terminated with exit code 1")
		runs := 0
		if err := execAcrossRestarts(ctx, f.restarts(), "the accounts", func() error { runs++; return bad }); !errors.Is(err, bad) || runs != 1 {
			t.Fatalf("err %v after %d runs", err, runs)
		}
	})

	t.Run("never back", func(t *testing.T) {
		f := &fakeServer{states: []serverState{runOne, runOneDown}}
		runs := 0
		err := execAcrossRestarts(ctx, f.restarts(), "the accounts", func() error { runs++; return killed137 })
		if runs != 1 || err == nil || !strings.Contains(err.Error(), "killed with no restart of the server: pod p, ready false") {
			t.Fatalf("err %v after %d runs", err, runs)
		}
	})

	t.Run("unknown before", func(t *testing.T) {
		f := &fakeServer{states: []serverState{{}, runTwo}}
		runs := 0
		if err := execAcrossRestarts(ctx, f.restarts(), "the accounts", func() error { runs++; return killed137 }); err == nil || runs != 1 {
			t.Fatalf("err %v after %d runs", err, runs)
		}
	})

	t.Run("restarts past the limit", func(t *testing.T) {
		gen := 0
		r := serverRestarts{
			state: func(context.Context) (serverState, error) {
				return serverState{Pod: "p", Container: fmt.Sprint("c", gen), Ready: true, Restarts: gen}, nil
			},
			tick: time.Second, sleep: func(context.Context, time.Duration) error { return nil },
			logf: func(string, ...any) {}, wait: serverRestartWait, settle: serverRestartSettle,
		}
		runs := 0
		err := execAcrossRestarts(ctx, r, "the accounts", func() error { runs++; gen++; return killed137 })
		if runs != serverRestartRetries+1 || err == nil || !strings.Contains(err.Error(), "restarted 4 times") {
			t.Fatalf("err %v after %d runs", err, runs)
		}
	})
}
