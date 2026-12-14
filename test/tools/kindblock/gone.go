package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// A node whose processes are all gone while Docker still lists it running
// (main run 49221467433's retry of run 4/29 and its served 18/29, main
// run 49268166348's crossservice 23/36, and run 4/29 of main run
// 49172733506 and of Landings 213 and 215 before them): Docker killed it, or `cloudburrow
// stop` asked it to stop, and Docker has not had its exit event yet. Every
// `docker exec` then fails with runc's "failed to open /proc/<pid>/ns/ipc:
// No such file or directory": the node's init has left its namespaces.
// keep and check used to report such a node as one whose block failed.
//
// A node is excused only on proof, read from this host's own /proc, that
// nothing in it is left to send a packet: its init holds no network
// namespace any more (/proc/<pid>/ns/net is gone) and no process on the
// host is in the node's cgroup (no /proc/*/cgroup names its container ID).
// The proof needs the Docker daemon's processes in this machine's /proc:
// Linux with the local socket. Anywhere else (Docker Desktop's VM, a
// remote DOCKER_HOST such as remotehosts' stand-in, a Docker context that
// names another daemon) nothing is proved and
// the node is reported, as before.

// procRoot is the host's /proc; tests point it at a directory of their own.
var procRoot = "/proc"

// localDocker reports whether the Docker daemon's containers are this
// machine's processes: on Linux, DOCKER_HOST unset or the local socket, and
// the Docker CLI's current endpoint the local socket. DOCKER_HOST alone is
// not enough: a context (DOCKER_CONTEXT, or `docker context use`, such as
// Docker Desktop for Linux's desktop-linux, whose daemon runs in a VM)
// points the CLI elsewhere with DOCKER_HOST unset, and a pid from that
// daemon is absent from this /proc, which would pass for proof.
func localDocker(ctx context.Context) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	host, err := docker(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	return err == nil && localEndpoint(os.Getenv("DOCKER_HOST"), host)
}

// localEndpoint is localDocker's test of DOCKER_HOST's value env and the
// current context's endpoint host.
func localEndpoint(env, host string) bool {
	switch env {
	case "", "unix:///var/run/docker.sock", "unix:///run/docker.sock":
	default:
		return false
	}
	switch host {
	case "unix:///var/run/docker.sock", "unix:///run/docker.sock":
		return true
	}
	return false
}

// processesGone reports, with the reason, whether the node container is
// gone or proved to have no process left (see above). An inspect that
// fails for another reason than "no such container" proves nothing.
func (n *node_) processesGone(ctx context.Context) (bool, string) {
	s, err := docker(ctx, "inspect", "-f", "{{.State.Running}} {{.State.Pid}} {{.Id}}", n.name)
	if err != nil {
		if noSuchContainer(err) {
			return true, "Docker no longer knows the container"
		}
		return false, ""
	}
	f := strings.Fields(s)
	if len(f) != 3 {
		return false, ""
	}
	if f[0] != "true" {
		return true, "Docker says it is not running"
	}
	if !localDocker(ctx) {
		return false, ""
	}
	pid, err := strconv.Atoi(f[1])
	if err != nil {
		return false, ""
	}
	return noProcessLeft(procRoot, pid, f[2])
}

// noProcessLeft is processesGone's proof on the /proc at root, for a
// container whose init Docker last knew as pid and whose ID is id: the
// init's network namespace link is gone, and no process's cgroup names
// the container. Any read it cannot make (but of a process that exited
// meanwhile) proves nothing.
func noProcessLeft(root string, pid int, id string) (bool, string) {
	if pid <= 0 || len(id) < 12 {
		return false, ""
	}
	if _, err := os.Lstat(filepath.Join(root, strconv.Itoa(pid), "ns", "net")); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return false, ""
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, ""
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, e.Name(), "cgroup"))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue // exited while we read
			}
			return false, ""
		}
		if strings.Contains(string(b), id) {
			return false, ""
		}
	}
	return true, fmt.Sprintf("its init (pid %d) has left its network namespace and no process on the host is in its cgroup", pid)
}
