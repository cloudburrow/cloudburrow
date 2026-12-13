package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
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
// a stream (nodeStreamScript) answers each read asked with data's bytes,
// gzipped; failNext reads fail (the file cannot be read) first, and
// ddErr has dd say so on stderr, its bytes cut short.
type fakeNode struct {
	mu       sync.Mutex
	pid      string
	data     []byte
	failNext int
	ddErr    bool
	calls    [][]string
	streams  int
}

func (f *fakeNode) run(_ context.Context, stdout, stderr *bytes.Buffer, args ...string) error {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	if len(args) < 4 || args[0] != "exec" || args[2] != "crictl" {
		return fmt.Errorf("not crictl: %q", args)
	}
	f.mu.Lock()
	stdout.WriteString(f.pid + "\n")
	f.mu.Unlock()
	return nil
}

func (f *fakeNode) start(args ...string) (*nodeProc, error) {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.streams++
	f.mu.Unlock()
	if len(args) != 8 || args[0] != "exec" || args[1] != "-i" || args[3] != "sh" || args[4] != "-c" || args[5] != nodeStreamScript || args[6] != "sh" {
		return nil, fmt.Errorf("not the stream script: %q", args)
	}
	root := args[7]
	// Pipes with the operating system's buffers, as docker's are.
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	go func() {
		defer outW.Close()
		defer errW.Close()
		sc := bufio.NewScanner(inR)
		for sc.Scan() {
			var path string
			var off, n int
			if _, err := fmt.Sscanf(sc.Text(), "%s %d %d", &path, &off, &n); err != nil {
				return
			}
			f.mu.Lock()
			fail, ddErr, data := f.failNext > 0, f.ddErr, f.data
			if fail {
				f.failNext--
			}
			f.mu.Unlock()
			if fail || !strings.HasPrefix(root, "/proc/") {
				fmt.Fprintf(outW, "err cannot read %s\n", path)
				continue
			}
			fmt.Fprintf(outW, "ok %d\n", len(data))
			zw := gzip.NewWriter(outW)
			if end := min(off+n, len(data)); off < end {
				if ddErr {
					end = off
					errW.Write([]byte("dd: error reading: Input/output error\n"))
				}
				zw.Write(data[off:end])
			}
			zw.Close()
		}
	}()
	return &nodeProc{stdin: inW, stdout: outR, stderr: errR, stop: func() {
		inW.Close()
		inR.Close()
		outR.Close()
		errR.Close()
	}}, nil
}

func (f *fakeNode) lastCall() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

// TestStreamServerFiles2810: the engine reads a server's files on its
// pod's node, through its container's root, over one docker exec that
// answers the reads asked in order, gzipped; it looks the process up once,
// and again after a stream failed (a restarted pod); paths that are not a
// plain absolute file path, and ranges that are none, are refused before
// they are asked.
func TestStreamServerFiles2810(t *testing.T) {
	node := &fakeNode{pid: "4242", data: []byte("0123456789abcdef")}
	lists := 0
	e := &alloyDBEngine{runNode: node.run, startNode: node.start, podsOf: func(_ context.Context, server string) (string, error) {
		lists++
		return podsJSON(server, "cloudburrow-w-control-plane", "c0ffee"), nil
	}}
	ctx := context.Background()
	fs, err := e.StreamServerFiles(ctx, "c1-i1")
	if err != nil {
		t.Fatal(err)
	}
	wantExec := []string{"exec", "-i", "cloudburrow-w-control-plane", "sh", "-c", nodeStreamScript, "sh", "/proc/4242/root"}
	if got := node.lastCall(); !slices.Equal(got, wantExec) {
		t.Errorf("stream: %q, want %q", got, wantExec)
	}
	const path = "/var/lib/postgresql/data/log/postgresql-07.csv"
	// Three asked before any is answered: answered in order.
	for _, r := range [][2]int64{{4, 6}, {12, 100}, {0, 3}} {
		if err := fs.Ask(path, r[0], r[1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"456789", "cdef", "012"} {
		if b, err := fs.Answer(); err != nil || string(b) != want {
			t.Fatalf("Answer = %q, %v; want %q", b, err, want)
		}
	}
	if _, err := fs.Answer(); err == nil {
		t.Error("an answer not asked: want an error")
	}
	for _, p := range []string{"log/postgresql-07.csv", "/data/../etc/shadow", "/data/log/a b.csv", "/data/log/$(id).csv", "/data/log/x;rm", "/data/..", "/data/log/a.csv\n/etc/shadow"} {
		if err := fs.Ask(p, 0, 3); err == nil {
			t.Errorf("path %q: want refused", p)
		}
	}
	if err := fs.Ask(path, -1, 3); err == nil {
		t.Error("a negative offset: want refused")
	}
	if err := fs.Ask(path, 0, 0); err == nil {
		t.Error("no bytes: want refused")
	}
	// The pod restarted: the file cannot be read, the stream fails and the
	// next one looks the process up again.
	node.mu.Lock()
	node.failNext, node.pid = 1, "5151"
	node.mu.Unlock()
	if err := fs.Ask(path, 0, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Answer(); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Fatalf("a file that cannot be read: %v", err)
	}
	if err := fs.Ask(path, 0, 3); err == nil {
		t.Error("a failed stream: want its reads refused")
	}
	fs.Close()
	if lists != 1 {
		t.Errorf("listed the pods %d times for one stream, want once", lists)
	}
	fs, err = e.StreamServerFiles(ctx, "c1-i1")
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	if lists != 2 || !strings.Contains(strings.Join(node.lastCall(), " "), "/proc/5151/root") {
		t.Errorf("after a failed stream: %d listings, last call %q", lists, node.lastCall())
	}
	if err := fs.Ask(path, 10, 2); err != nil {
		t.Fatal(err)
	}
	if b, err := fs.Answer(); err != nil || string(b) != "ab" {
		t.Fatalf("after a restart = %q, %v", b, err)
	}
	// dd's error on stderr, its bytes cut short: the stream fails.
	node.mu.Lock()
	node.ddErr = true
	node.mu.Unlock()
	if err := fs.Ask(path, 2, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Answer(); err == nil {
		t.Error("a read cut short: want an error")
	}
}
