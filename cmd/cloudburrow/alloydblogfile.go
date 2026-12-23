package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// A server's files read where they are (#2810): the collector reads the
// server's log (alloydb.LogFileStreamer) from the kind node that runs its
// pod, through the server container's root as the node sees it
// (/proc/<pid>/root), over one long-lived docker exec, rather than with
// pg_read_binary_file through the server's tunnel. The tunnel (the
// Kubernetes port-forward to the pod, internal/netfwd) carried about
// 9 MB/s, short of the 200 MB/s a user's auto_explain flood of extension
// scripts' plans writes; docker exec, the bytes gzipped on the node
// (nodeStreamScript), carries hundreds of MB/s of the log on Linux and
// on Docker Desktop alike. The container's root reaches the file on
// whatever volume the server has (its claim's, or an encrypted volume's
// host path, #2313) at the path the server itself names (data_directory),
// so the collector needs no knowledge of either.

var _ alloydb.LogFileStreamer = (*alloyDBEngine)(nil)

// serverProc is where a server's container is: its pod's node (a kind
// node, a Docker container of that name) and its process there.
type serverProc struct {
	node string
	pid  int
}

// serverFilePath is a path a stream reads: absolute, with no ".." and no
// character a shell, read or dd would take for anything but a name.
var serverFilePath = regexp.MustCompile(`^(/[A-Za-z0-9_.@+-]+)+$`)

// kindNodeName is a kind node's name.
var kindNodeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// nodeStreamScript serves reads of the files under the container root $1
// for as long as its stdin is open (#2810): each line asked, "<path>
// <offset> <n>", is answered, in order, by "ok <size>\n" (the file's
// length when the read began) and up to n bytes of it from offset on, read
// with GNU dd (the kind node's) and gzipped as one gzip member: pigz, which
// kind's node image has for containerd, on four of the node's cores, or
// gzip where it has none. A file it cannot read is answered "err ...\n".
// One docker exec serves every read, so the reads follow each other with
// no exec between them, and the collector asks for the next while it
// parses the last: a docker exec a chunk took 50 to 100 ms to start and
// left the node idle between chunks, and its reads fell to 48-70 MB/s with
// the host loaded. csvlog compresses well (an extension script's plans
// about 17 times, at about 1 GB/s), so the exec's stream, which carries
// about 250 MB/s on Docker Desktop, carries a fraction of the bytes.
// Anything dd says on stderr fails the stream.
const nodeStreamScript = `r=$1
z="gzip -1"
command -v pigz >/dev/null 2>&1 && z="pigz -1 -p 4"
while read -r f o n; do
  p="$r$f"
  if [ -r "$p" ] && s=$(stat -c %s "$p" 2>/dev/null); then
    echo "ok $s"
    dd if="$p" bs=4M iflag=skip_bytes,count_bytes skip="$o" count="$n" status=none | $z
  else
    echo "err cannot read $f"
  fi
done`

// nodeProc is a docker exec running on a node: its stdin, stdout and
// stderr, and how to end it.
type nodeProc struct {
	stdin          io.WriteCloser
	stdout, stderr io.Reader
	// stop ends it and waits for it.
	stop func()
}

// startNodeProc starts docker with args (e.startNode for a test's).
func (e *alloyDBEngine) startNodeProc(args ...string) (*nodeProc, error) {
	if e.startNode != nil {
		return e.startNode(args...)
	}
	cmd := hostdocker.Command("docker", args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	errp, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &nodeProc{stdin: in, stdout: out, stderr: errp, stop: func() {
		// stdin closed, the node's loop ends after the read it serves;
		// the docker CLI is ended at once.
		_ = in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}}, nil
}

// StreamServerFiles opens a stream of reads of server's files on its
// pod's node (nodeStreamScript), through its container's root as the node
// sees it (/proc/<pid>/root). ctx bounds the lookup of the pod and its
// process only: the stream lasts until it is closed or fails. A stream
// that fails has the next one look the process up again (a restarted pod).
func (e *alloyDBEngine) StreamServerFiles(ctx context.Context, server string) (alloydb.ServerFileStream, error) {
	p, err := e.serverProcOf(ctx, server)
	if err != nil {
		return nil, err
	}
	np, err := e.startNodeProc("exec", "-i", p.node, "sh", "-c", nodeStreamScript, "sh", "/proc/"+strconv.Itoa(p.pid)+"/root")
	if err != nil {
		e.forgetProc(server, p)
		return nil, fmt.Errorf("read the files of %s on %s: %w", server, p.node, err)
	}
	fs := &nodeFileStream{e: e, server: server, p: p, np: np, out: bufio.NewReaderSize(np.stdout, 1<<20), stderrDone: make(chan struct{})}
	go func() {
		// What the node says on stderr fails the stream; at most its last
		// 4 KiB is kept.
		defer close(fs.stderrDone)
		b := make([]byte, 4096)
		for {
			n, err := np.stderr.Read(b)
			if n > 0 {
				fs.mu.Lock()
				fs.stderr = tail(fs.stderr+string(b[:n]), 4096)
				fs.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	return fs, nil
}

// forgetProc drops server's process, if it is still p, so the next stream
// looks it up again.
func (e *alloyDBEngine) forgetProc(server string, p serverProc) {
	e.mu.Lock()
	if e.procs[server] == p {
		delete(e.procs, server)
	}
	e.mu.Unlock()
}

// nodeFileStream is a stream of reads of a server's files: one docker
// exec of nodeStreamScript.
type nodeFileStream struct {
	e      *alloyDBEngine
	server string
	p      serverProc
	np     *nodeProc
	out    *bufio.Reader
	zr     *gzip.Reader
	// mu guards asked (the reads asked and not answered yet, in order),
	// stderr, err (the stream's failure, once it failed) and closed.
	mu         sync.Mutex
	asked      []streamAsk
	stderr     string
	err        error
	closed     bool
	stderrDone chan struct{}
}

type streamAsk struct {
	path      string
	offset, n int64
}

// Ask asks for n bytes of path from offset on.
func (s *nodeFileStream) Ask(path string, offset, n int64) error {
	if !serverFilePath.MatchString(path) || strings.Contains(path, "/../") || strings.HasSuffix(path, "/..") {
		return fmt.Errorf("%q: not a file path the server's files are read at", path)
	}
	if offset < 0 || n <= 0 {
		return fmt.Errorf("bytes %d to %d: not a range", offset, offset+n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if _, err := io.WriteString(s.np.stdin, path+" "+strconv.FormatInt(offset, 10)+" "+strconv.FormatInt(n, 10)+"\n"); err != nil {
		return s.failLocked(fmt.Errorf("ask: %w", err))
	}
	s.asked = append(s.asked, streamAsk{path: path, offset: offset, n: n})
	return nil
}

// failLocked fails the stream with err, which it returns, and has the next
// stream look the server's process up again. The caller holds s.mu.
func (s *nodeFileStream) failLocked(err error) error {
	if s.err == nil {
		if s.stderr != "" {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(tail(s.stderr, 500)))
		}
		s.err = fmt.Errorf("read the files of %s on %s: %w", s.server, s.p.node, err)
		s.e.forgetProc(s.server, s.p)
	}
	return s.err
}

func (s *nodeFileStream) fail(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failLocked(err)
}

// Answer is the next read asked: its bytes, unzipped.
func (s *nodeFileStream) Answer() ([]byte, error) {
	s.mu.Lock()
	if s.err != nil || len(s.asked) == 0 {
		err := s.err
		s.mu.Unlock()
		if err == nil {
			err = errors.New("no read asked")
		}
		return nil, err
	}
	a := s.asked[0]
	s.mu.Unlock()
	line, err := s.out.ReadString('\n')
	if err != nil {
		return nil, s.fail(fmt.Errorf("%s: %w", a.path, err))
	}
	status, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
	if status != "ok" {
		return nil, s.fail(fmt.Errorf("%s: %s", a.path, strings.TrimSpace(tail(line, 500))))
	}
	size, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || size < 0 {
		return nil, s.fail(fmt.Errorf("%s: answered %q", a.path, tail(line, 100)))
	}
	// The bytes there were when the read began; the file may have grown
	// since (up to n), never shrunk: emptied files are the collector's own
	// doing, between its reads.
	want := min(a.n, max(size-a.offset, 0))
	if s.zr == nil {
		s.zr, err = gzip.NewReader(s.out)
	} else {
		err = s.zr.Reset(s.out)
	}
	if err != nil {
		return nil, s.fail(fmt.Errorf("%s: %w", a.path, err))
	}
	// One gzip member an answer: the bufio.Reader is an io.ByteReader, so
	// the gzip reader reads no further than the member's end.
	s.zr.Multistream(false)
	b := bytes.NewBuffer(make([]byte, 0, want+64<<10))
	// One byte past n tells an answer longer than asked.
	if _, err := io.Copy(b, io.LimitReader(s.zr, a.n+1)); err != nil {
		return nil, s.fail(fmt.Errorf("%s: %w", a.path, err))
	}
	switch {
	case int64(b.Len()) > a.n:
		return nil, s.fail(fmt.Errorf("%s: more than the %d bytes asked", a.path, a.n))
	case int64(b.Len()) < want:
		return nil, s.fail(fmt.Errorf("%s: %d bytes from %d, of %d", a.path, b.Len(), a.offset, want))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stderr != "" {
		return nil, s.failLocked(fmt.Errorf("%s: dd failed", a.path))
	}
	s.asked = s.asked[1:]
	return b.Bytes(), nil
}

// Close ends the stream.
func (s *nodeFileStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	if s.err == nil {
		s.err = errors.New("the stream is closed")
	}
	s.mu.Unlock()
	s.np.stop()
	<-s.stderrDone
	return nil
}

// nodeRun runs docker with args, its output into stdout and stderr
// (e.runNode for a test's).
func (e *alloyDBEngine) nodeRun(ctx context.Context, stdout, stderr *bytes.Buffer, args ...string) error {
	if e.runNode != nil {
		return e.runNode(ctx, stdout, stderr, args...)
	}
	cmd := hostdocker.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

// serverProcOf is where server's container runs: its running pod's node
// and its container's process, which containerd on the node knows by the
// container's ID (crictl inspect).
func (e *alloyDBEngine) serverProcOf(ctx context.Context, server string) (serverProc, error) {
	e.mu.Lock()
	p, ok := e.procs[server]
	e.mu.Unlock()
	if ok {
		return p, nil
	}
	list := e.podsOf
	if list == nil {
		list = func(ctx context.Context, server string) (string, error) {
			return e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "get", "pods", "-l", "app="+server, "-o", "json")
		}
	}
	out, err := list(ctx, server)
	if err != nil {
		return serverProc{}, fmt.Errorf("the pod of %s: %w", server, err)
	}
	node, id, err := runningContainer(out, server)
	if err != nil {
		return serverProc{}, err
	}
	var o, errb bytes.Buffer
	if err := e.nodeRun(ctx, &o, &errb, "exec", node, "crictl", "inspect", "--output", "go-template", "--template", "{{.info.pid}}", id); err != nil {
		return serverProc{}, fmt.Errorf("the process of %s on %s: %w: %s", server, node, err, strings.TrimSpace(tail(errb.String(), 500)))
	}
	pid, err := strconv.Atoi(strings.TrimSpace(o.String()))
	if err != nil || pid <= 1 {
		return serverProc{}, fmt.Errorf("the process of %s on %s: %q", server, node, strings.TrimSpace(o.String()))
	}
	p = serverProc{node: node, pid: pid}
	e.mu.Lock()
	if e.procs == nil {
		e.procs = map[string]serverProc{}
	}
	e.procs[server] = p
	e.mu.Unlock()
	return p, nil
}

// runningContainer is, of the pods listed in podsJSON, the running one's
// node and the ID of its container named name, as containerd knows it.
// More than one running (a rollout's two pods) is an error: which one
// writes the log is not known.
func runningContainer(podsJSON, name string) (node, id string, err error) {
	var list struct {
		Items []struct {
			Metadata struct {
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				NodeName string `json:"nodeName"`
			} `json:"spec"`
			Status struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					Name        string `json:"name"`
					ContainerID string `json:"containerID"`
					State       struct {
						Running *struct{} `json:"running"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(podsJSON), &list); err != nil {
		return "", "", fmt.Errorf("the pods of %s: %w", name, err)
	}
	found := 0
	for _, it := range list.Items {
		if it.Metadata.DeletionTimestamp != nil || it.Status.Phase != "Running" {
			continue
		}
		for _, c := range it.Status.ContainerStatuses {
			cid, ok := strings.CutPrefix(c.ContainerID, "containerd://")
			if c.Name != name || c.State.Running == nil || !ok || cid == "" {
				continue
			}
			node, id = it.Spec.NodeName, cid
			found++
		}
	}
	switch {
	case found == 0:
		return "", "", fmt.Errorf("%s has no running container", name)
	case found > 1:
		return "", "", fmt.Errorf("%s has %d running containers", name, found)
	case !kindNodeName.MatchString(node) || !kindNodeName.MatchString(id):
		return "", "", fmt.Errorf("%s: node %q, container %q", name, node, id)
	}
	return node, id, nil
}
