package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// A server's files read where they are (#2810): the collector reads the
// server's log (alloydb.LogFileReader) from the kind node that runs its
// pod, through the server container's root as the node sees it
// (/proc/<pid>/root), with docker exec, rather than with
// pg_read_binary_file through the server's tunnel. The tunnel (the
// Kubernetes port-forward to the pod, internal/netfwd) carried about
// 9 MB/s, short of the 200 MB/s a user's auto_explain flood of extension
// scripts' plans writes; docker exec, the bytes gzipped on the node
// (nodeReadScript), carries hundreds of MB/s of the log on Linux and on
// Docker Desktop alike. The container's root reaches the file on whatever volume
// the server has (its claim's, or an encrypted volume's host path, #2313)
// at the path the server itself names (data_directory), so the collector
// needs no knowledge of either.

var _ alloydb.LogFileReader = (*alloyDBEngine)(nil)

// serverProc is where a server's container is: its pod's node (a kind
// node, a Docker container of that name) and its process there.
type serverProc struct {
	node string
	pid  int
}

// serverFilePath is a path ReadServerFile reads: absolute, with no ".."
// and no character a shell or dd would take for anything but a name.
var serverFilePath = regexp.MustCompile(`^(/[A-Za-z0-9_.@+-]+)+$`)

// kindNodeName is a kind node's name.
var kindNodeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// ReadServerFile reads n bytes of server's file at path from offset on,
// from its node. The node and process are looked up once and kept; a read
// that fails looks them up again (the pod restarted) and tries once more.
func (e *alloyDBEngine) ReadServerFile(ctx context.Context, server, path string, offset, n int64) ([]byte, error) {
	if !serverFilePath.MatchString(path) || strings.Contains(path, "/../") || strings.HasSuffix(path, "/..") {
		return nil, fmt.Errorf("%q: not a file path the server's files are read at", path)
	}
	if offset < 0 || n <= 0 {
		return nil, fmt.Errorf("bytes %d to %d: not a range", offset, offset+n)
	}
	for attempt := 0; ; attempt++ {
		p, err := e.serverProcOf(ctx, server)
		if err != nil {
			return nil, err
		}
		b, err := e.readOnNode(ctx, p, path, offset, n)
		if err == nil {
			return b, nil
		}
		e.mu.Lock()
		if e.procs[server] == p {
			delete(e.procs, server)
		}
		e.mu.Unlock()
		if attempt > 0 || ctx.Err() != nil {
			return nil, err
		}
	}
}

// nodeReadScript reads bytes $2 to $2+$3 of $1 with GNU dd (the kind
// node's) and gzips them: pigz, which kind's node image has for
// containerd, on four of the node's cores, or gzip where it has none.
// csvlog compresses well (an extension script's plans about 17 times, at
// about 1 GB/s), so docker exec, whose stream carries about 250 MB/s on
// Docker Desktop (and less while the server writes a burst beside it),
// carries a fraction of the bytes. Anything dd says on stderr is a failed
// read: a pipe's status is its last command's.
const nodeReadScript = `f=$1
[ -r "$f" ] || { echo "cannot read $f" >&2; exit 2; }
z="gzip -1"
command -v pigz >/dev/null 2>&1 && z="pigz -1 -p 4"
dd if="$f" bs=4M iflag=skip_bytes,count_bytes skip="$2" count="$3" status=none | $z`

// readOnNode reads n bytes of path from offset on in p's container, as
// nodeReadScript on p's node, and unzips them.
func (e *alloyDBEngine) readOnNode(ctx context.Context, p serverProc, path string, offset, n int64) ([]byte, error) {
	args := []string{"exec", p.node, "sh", "-c", nodeReadScript, "sh", "/proc/" + strconv.Itoa(p.pid) + "/root" + path,
		strconv.FormatInt(offset, 10), strconv.FormatInt(n, 10)}
	var zipped, errb bytes.Buffer
	if err := e.nodeRun(ctx, &zipped, &errb, args...); err != nil || errb.Len() > 0 {
		if err == nil {
			err = errors.New("dd failed")
		}
		return nil, fmt.Errorf("read %s on %s: %w: %s", path, p.node, err, strings.TrimSpace(tail(errb.String(), 500)))
	}
	zr, err := gzip.NewReader(&zipped)
	if err != nil {
		return nil, fmt.Errorf("read %s on %s: %w", path, p.node, err)
	}
	out := bytes.NewBuffer(make([]byte, 0, min(n, 4*int64(zipped.Len())+64<<10)))
	// One byte past n tells a read that returned more than it asked.
	if _, err := io.Copy(out, io.LimitReader(zr, n+1)); err != nil {
		return nil, fmt.Errorf("read %s on %s: %w", path, p.node, err)
	}
	if int64(out.Len()) > n {
		return nil, fmt.Errorf("read %s on %s: more than the %d bytes asked", path, p.node, n)
	}
	return out.Bytes(), nil
}

// nodeRun runs docker with args, its output into stdout and stderr
// (e.runNode for a test's).
func (e *alloyDBEngine) nodeRun(ctx context.Context, stdout, stderr *bytes.Buffer, args ...string) error {
	if e.runNode != nil {
		return e.runNode(ctx, stdout, stderr, args...)
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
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
