package main

import (
	"context"
	"io"
	"strings"
	"testing"
)

type recorder struct{ calls []string }

func (r *recorder) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return "", nil
}

func (r *recorder) RunStdout(_ context.Context, _ io.Writer, name string, args ...string) error {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return nil
}

// Every docker command the loader runs goes to the stand-in's own Docker
// through docker exec on this machine's; nothing else runs there.
func TestInsideRunsDockerInTheStandIn(t *testing.T) {
	r := &recorder{}
	in := Inside{Container: "cb-remotehost-23022", Runner: r}
	if _, err := in.Run(context.Background(), "docker", "image", "inspect", "busybox:1@sha256:x"); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(r.calls, "\n"), "docker exec cb-remotehost-23022 docker image inspect busybox:1@sha256:x"; got != want {
		t.Errorf("ran %q, want %q", got, want)
	}
	if _, err := in.Run(context.Background(), "kind", "get", "nodes"); err == nil {
		t.Error("ran kind in the stand-in")
	}
	if _, err := in.Run(context.Background(), "docker", "load", "--quiet"); err == nil {
		t.Error("a load without a file was run")
	}
}
