package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// podsJSON is kubectl's list of server's pods: one running on node with
// container id, and others as given.
func podsJSON(server, node, id string, extra ...string) string {
	items := []string{fmt.Sprintf(`{"metadata":{},"spec":{"nodeName":%q},"status":{"phase":"Running","containerStatuses":[`+
		`{"name":"pgbouncer","containerID":"containerd://ffff","state":{"running":{}}},`+
		`{"name":%q,"containerID":"containerd://%s","state":{"running":{}}}]}}`, node, server, id)}
	return `{"items":[` + strings.Join(append(items, extra...), ",") + `]}`
}

// TestRunningContainer2810: the server's container is its running pod's
// container of its name, on that pod's node; a pod being deleted or not
// running is not it, and two running are refused.
func TestRunningContainer2810(t *testing.T) {
	gone := `{"metadata":{"deletionTimestamp":"2026-12-13T10:00:00Z"},"spec":{"nodeName":"n2"},"status":{"phase":"Running",` +
		`"containerStatuses":[{"name":"c1-i1","containerID":"containerd://bbbb","state":{"running":{}}}]}}`
	pending := `{"metadata":{},"spec":{"nodeName":"n3"},"status":{"phase":"Pending",` +
		`"containerStatuses":[{"name":"c1-i1","containerID":"","state":{"waiting":{}}}]}}`
	node, id, err := runningContainer(podsJSON("c1-i1", "cloudburrow-w-control-plane", "abc123", gone, pending), "c1-i1")
	if err != nil || node != "cloudburrow-w-control-plane" || id != "abc123" {
		t.Fatalf("runningContainer = %q, %q, %v", node, id, err)
	}
	if _, _, err := runningContainer(`{"items":[`+gone+`]}`, "c1-i1"); err == nil {
		t.Error("a pod being deleted: want an error")
	}
	two := podsJSON("c1-i1", "n1", "aaaa", strings.Replace(gone, `"deletionTimestamp":"2026-12-13T10:00:00Z"`, "", 1))
	if _, _, err := runningContainer(two, "c1-i1"); err == nil {
		t.Error("two running containers: want an error")
	}
	if _, _, err := runningContainer(podsJSON("c1-i1", "n1;rm", "aaaa"), "c1-i1"); err == nil {
		t.Error("a node name that is no name: want an error")
	}
}

// fakeNode is a kind node's docker exec: crictl inspect answers pid, and
// dd reads data at offset for count bytes, failing failDD times first.
type fakeNode struct {
	pid    string
	data   []byte
	failDD int
	calls  [][]string
}

func (f *fakeNode) run(_ context.Context, stdout, stderr *bytes.Buffer, args ...string) error {
	f.calls = append(f.calls, args)
	if len(args) < 3 || args[0] != "exec" {
		return errors.New("not docker exec")
	}
	switch args[2] {
	case "crictl":
		stdout.WriteString(f.pid + "\n")
		return nil
	case "dd":
		if f.failDD > 0 {
			f.failDD--
			stderr.WriteString("dd: failed to open '/proc/41/root/x': No such file or directory\n")
			return errors.New("exit status 1")
		}
		var skip, count int
		for _, a := range args[3:] {
			fmt.Sscanf(a, "skip=%d", &skip)
			fmt.Sscanf(a, "count=%d", &count)
		}
		end := min(skip+count, len(f.data))
		if skip < end {
			stdout.Write(f.data[skip:end])
		}
		return nil
	}
	return errors.New("unknown command")
}

// TestReadServerFile2810: the engine reads a server's file on its pod's
// node, through its container's root, with dd's byte offsets; it looks the
// process up once, and again when a read fails (a restarted pod); paths
// that are not a plain absolute file path are refused before any command.
func TestReadServerFile2810(t *testing.T) {
	node := &fakeNode{pid: "4242", data: []byte("0123456789abcdef")}
	lists := 0
	e := &alloyDBEngine{runNode: node.run, podsOf: func(_ context.Context, server string) (string, error) {
		lists++
		return podsJSON(server, "cloudburrow-w-control-plane", "c0ffee"), nil
	}}
	ctx := context.Background()
	b, err := e.ReadServerFile(ctx, "c1-i1", "/var/lib/postgresql/data/log/postgresql-07.csv", 4, 6)
	if err != nil || string(b) != "456789" {
		t.Fatalf("ReadServerFile = %q, %v", b, err)
	}
	wantDD := []string{"exec", "cloudburrow-w-control-plane", "dd", "if=/proc/4242/root/var/lib/postgresql/data/log/postgresql-07.csv",
		"bs=4M", "iflag=skip_bytes,count_bytes", "skip=4", "count=6", "status=none"}
	if got := node.calls[len(node.calls)-1]; !slices.Equal(got, wantDD) {
		t.Errorf("dd: %q, want %q", got, wantDD)
	}
	if b, err := e.ReadServerFile(ctx, "c1-i1", "/var/lib/postgresql/data/log/postgresql-07.csv", 12, 100); err != nil || string(b) != "cdef" {
		t.Errorf("a read past the end = %q, %v: want the bytes to it", b, err)
	}
	if lists != 1 {
		t.Errorf("listed the pods %d times for two reads, want once", lists)
	}
	// The pod restarted: the read fails, the process is looked up again.
	node.failDD, node.pid = 1, "5151"
	if b, err := e.ReadServerFile(ctx, "c1-i1", "/var/lib/postgresql/data/log/postgresql-07.csv", 0, 3); err != nil || string(b) != "012" {
		t.Fatalf("after a restart = %q, %v", b, err)
	}
	if lists != 2 || !strings.Contains(strings.Join(node.calls[len(node.calls)-1], " "), "/proc/5151/root/") {
		t.Errorf("after a failed read: %d listings, last call %q", lists, node.calls[len(node.calls)-1])
	}
	// Failing again after the lookup: the error, which the collector
	// answers by reading over SQL.
	node.failDD = 2
	if _, err := e.ReadServerFile(ctx, "c1-i1", "/var/lib/postgresql/data/log/postgresql-07.csv", 0, 3); err == nil ||
		!strings.Contains(err.Error(), "No such file") {
		t.Errorf("two failed reads: %v, want dd's error", err)
	}
	calls := len(node.calls)
	for _, p := range []string{"log/postgresql-07.csv", "/data/../etc/shadow", "/data/log/a b.csv", "/data/log/$(id).csv", "/data/log/x;rm", "/data/.."} {
		if _, err := e.ReadServerFile(ctx, "c1-i1", p, 0, 3); err == nil {
			t.Errorf("path %q: want refused", p)
		}
	}
	if _, err := e.ReadServerFile(ctx, "c1-i1", "/data/log/a.csv", -1, 3); err == nil {
		t.Error("a negative offset: want refused")
	}
	if len(node.calls) != calls {
		t.Errorf("refused reads ran %d commands", len(node.calls)-calls)
	}
}
