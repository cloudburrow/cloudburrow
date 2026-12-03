package main

// The docker build relay: an image build a caged process asks for runs
// outside the cage, by this process, as a CI step before the cage would
// have run it.
//
// A docker build's registry traffic is not the daemon's alone: with
// BuildKit (docker build is docker buildx build), the client answers the
// builder's credential requests over its session and fetches the
// registry's bearer token itself, from the caller's process. Inside the
// cage that is a lookup of auth.docker.io answered 198.18.0.1 by the sink,
// so every FROM of Docker Hub failed with "failed to fetch oauth token:
// Post https://auth.docker.io/token: EOF" and counted as an escape (main
// run 47127606197: the tools container's google/cloud-sdk, 25 parts). A
// pull (docker pull, docker run of an absent image) is the daemon's,
// outside any cgroup of the cage, and needs nothing here.
//
// The tests build about thirty images, from their own Dockerfiles and from
// ones they write (the tools container, the connectors' probes, the
// Vertex AI and Kubeflow containers), each only in the parts whose tests
// need it, many of them minutes of apt, pip and Maven: building them all
// before every part does not fit a 15-minute job, and which a part needs is
// known only to its tests. So the build is moved out of the cage when it is
// asked for, not before: the command's PATH starts with a directory whose
// docker is this binary. As docker, it runs every command but a build as
// the real docker does (syscall.Exec, in the cage); a build (docker build,
// docker image build, docker builder build, docker buildx build) it sends
// over a Unix socket in the cage's private directory to this process,
// outside the cgroup, which runs the real docker with the same arguments,
// working directory and DOCKER_* and BUILDX_* variables, and streams its
// output and status back. Nothing else crosses: no other subcommand, no
// push (--push, an image or registry --output with push=true), and the
// relay's socket answers only the cage's own user (the directory is 0700).
// The build's RUN steps ran in the daemon's containers, never in the cage,
// before as now. Each relayed build is logged.

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// The relay's variables, set in the command's environment.
const (
	envDockerSock = "CB_GOCAGE_DOCKER_SOCK" // the relay's Unix socket
	envDockerReal = "CB_GOCAGE_DOCKER"      // the real docker, which every other subcommand runs
)

// Frame types: the client sends stdin, the relay stdout, stderr and the
// exit status.
const (
	frameStdin  = 0
	frameStdout = 1
	frameStderr = 2
	frameExit   = 3
)

// buildRequest is the client's first line.
type buildRequest struct {
	Args []string `json:"args"`
	Dir  string   `json:"dir"`
	Env  []string `json:"env"`
}

// dockerGlobalValue are docker's global flags that take a value.
var dockerGlobalValue = map[string]bool{
	"--config": true, "-c": true, "--context": true, "-H": true, "--host": true,
	"-l": true, "--log-level": true, "--tlscacert": true, "--tlscert": true, "--tlskey": true,
}

// isBuild reports whether docker's arguments are an image build: docker
// build, docker image build, docker builder build or docker buildx build
// (and buildx's alias b), after docker's global flags (and buildx's
// --builder).
func isBuild(args []string) bool {
	var words []string
	for i := 0; i < len(args) && len(words) < 2; i++ {
		a := args[i]
		switch {
		case a == "--":
			return false
		case strings.HasPrefix(a, "-"):
			name, _, hasValue := strings.Cut(a, "=")
			if !hasValue && (dockerGlobalValue[name] || (len(words) == 1 && words[0] == "buildx" && name == "--builder")) {
				i++
			}
		default:
			words = append(words, a)
		}
	}
	if len(words) == 0 {
		return false
	}
	switch words[0] {
	case "build":
		return true
	case "image", "builder":
		return len(words) > 1 && words[1] == "build"
	case "buildx":
		return len(words) > 1 && (words[1] == "build" || words[1] == "b")
	}
	return false
}

// pushes reports why a build's arguments would send the image to a
// registry, or "".
func pushes(args []string) string {
	for i, a := range args {
		if a == "--push" || strings.HasPrefix(a, "--push=") && a != "--push=false" {
			return a
		}
		out := ""
		switch {
		case a == "-o" || a == "--output":
			if i+1 < len(args) {
				out = args[i+1]
			}
		case strings.HasPrefix(a, "--output="):
			out = strings.TrimPrefix(a, "--output=")
		case strings.HasPrefix(a, "-o") && len(a) > 2:
			out = strings.TrimPrefix(a, "-o")
		}
		o := strings.ToLower(out)
		if strings.Contains(o, "type=registry") || strings.Contains(o, "push=true") {
			return a + " " + out
		}
	}
	return ""
}

// relayEnv are the variables of the caller's that the relayed build gets:
// those that choose the daemon, the builder and the build's own settings.
func relayEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "DOCKER_") || strings.HasPrefix(k, "BUILDX_") || strings.HasPrefix(k, "BUILDKIT_") {
			out = append(out, kv)
		}
	}
	return out
}

func writeFrame(w io.Writer, typ byte, p []byte) error {
	h := make([]byte, 5)
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], uint32(len(p)))
	if _, err := w.Write(h); err != nil {
		return err
	}
	if len(p) > 0 {
		_, err := w.Write(p)
		return err
	}
	return nil
}

func readFrame(r io.Reader) (byte, []byte, error) {
	h := make([]byte, 5)
	if _, err := io.ReadFull(r, h); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > 64<<20 {
		return 0, nil, fmt.Errorf("a frame of %d bytes", n)
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	return h[0], p, nil
}

// frameWriter writes each Write as one frame of a type; the relay's two
// streams share a connection, so writes are serialised.
type frameWriter struct {
	mu  *sync.Mutex
	w   io.Writer
	typ byte
}

func (f frameWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := writeFrame(f.w, f.typ, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// dockerRelay is the relay's listener, outside the cgroup.
type dockerRelay struct {
	ln     net.Listener
	real   string
	builds atomic.Int64
	wg     sync.WaitGroup
}

// startDockerRelay listens on dir/docker.sock and puts dir/bin/docker, a
// link to this binary, in place.
func startDockerRelay(dir, real, self string) (*dockerRelay, string, error) {
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return nil, "", err
	}
	if err := os.Symlink(self, filepath.Join(bin, "docker")); err != nil {
		return nil, "", err
	}
	// Beside bin, for a docker run with an environment of its own
	// (shimConfig).
	if err := os.WriteFile(filepath.Join(dir, realDockerFile), []byte(real+"\n"), 0o600); err != nil {
		return nil, "", err
	}
	sock := filepath.Join(dir, "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, "", err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return nil, "", err
	}
	r := &dockerRelay{ln: ln, real: real}
	go r.serve()
	return r, bin, nil
}

func (r *dockerRelay) serve() {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			return
		}
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			defer c.Close()
			r.handle(c)
		}()
	}
}

func (r *dockerRelay) close() {
	if r != nil {
		_ = r.ln.Close()
	}
}

// handle runs one build: it refuses anything else, and kills the build
// when the client goes away.
func (r *dockerRelay) handle(c net.Conn) {
	br := bufio.NewReader(c)
	var mu sync.Mutex
	stderr := frameWriter{&mu, c, frameStderr}
	exit := func(code int) {
		mu.Lock()
		defer mu.Unlock()
		_ = writeFrame(c, frameExit, binary.BigEndian.AppendUint32(nil, uint32(code)))
	}
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var req buildRequest
	if err := json.Unmarshal(line, &req); err != nil {
		fmt.Fprintf(stderr, "gocage: the docker build relay: %v\n", err)
		exit(125)
		return
	}
	if !isBuild(req.Args) {
		fmt.Fprintf(stderr, "gocage: the docker build relay runs image builds only, not docker %s\n", strings.Join(req.Args, " "))
		exit(125)
		return
	}
	if why := pushes(req.Args); why != "" {
		fmt.Fprintf(stderr, "gocage: the docker build relay builds into the local daemon only; %s would push\n", why)
		exit(125)
		return
	}
	env := os.Environ()
	for _, kv := range relayEnv(req.Env) {
		env = append(env, kv)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, r.real, req.Args...)
	cmd.Dir, cmd.Env = req.Dir, env
	cmd.Stdout, cmd.Stderr = frameWriter{&mu, c, frameStdout}, stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		exit(125)
		return
	}
	// The client's stdin, then its end: a closed connection is the caller
	// gone (a test's deadline), and the build is killed.
	go func() {
		closed := false
		for {
			typ, p, err := readFrame(br)
			if err != nil {
				cancel()
				return
			}
			if typ != frameStdin || closed {
				continue
			}
			if len(p) == 0 {
				_ = stdin.Close()
				closed = true
				continue
			}
			_, _ = stdin.Write(p)
		}
	}()
	n := r.builds.Add(1)
	logf("docker build relayed outside the cage (#%d, in %s): docker %s", n, req.Dir, strings.Join(req.Args, " "))
	exit(status(cmd.Run()))
}

// realDockerFile, in the cage's directory beside bin and docker.sock,
// names the real docker.
const realDockerFile = "docker-real"

// shimConfig is the real docker and the relay's socket for a docker shim
// whose environment lost envDockerReal and envDockerSock: a test that runs
// a command with an environment of its own (PATH, HOME and little else)
// keeps the cage's PATH, so its docker is still this shim. They are found
// from the bin directory on PATH whose docker links to this binary: its
// parent holds realDockerFile and docker.sock. PR #2456's run 47207823942,
// alloydb 16: TestDataMigrationGenerateSshScriptRuns runs Database
// Migration Service's generated script with PATH, HOME and CLOUDSDK_CONFIG
// alone, its gcloud is the tools shim's (docker exec), and the shim exited
// 127.
func shimConfig(path string) (real, sock string) {
	self, err := os.Executable()
	if err != nil {
		return "", ""
	}
	self, _ = filepath.EvalSymlinks(self)
	for _, d := range filepath.SplitList(path) {
		if d == "" {
			continue
		}
		target, err := filepath.EvalSymlinks(filepath.Join(d, "docker"))
		if err != nil || target != self {
			continue
		}
		dir := filepath.Dir(d)
		b, err := os.ReadFile(filepath.Join(dir, realDockerFile))
		if err != nil {
			continue
		}
		return strings.TrimSpace(string(b)), filepath.Join(dir, "docker.sock")
	}
	return "", ""
}

// dockerShim is this binary run as the cage's docker: a build goes to the
// relay; anything else becomes the real docker, in the cage.
func dockerShim() int {
	args := os.Args[1:]
	real, sock := os.Getenv(envDockerReal), os.Getenv(envDockerSock)
	if real == "" {
		real, sock = shimConfig(os.Getenv("PATH"))
	}
	if real == "" {
		fmt.Fprintln(os.Stderr, "gocage: docker shim without "+envDockerReal)
		return 127
	}
	if sock == "" || !isBuild(args) {
		if err := syscall.Exec(real, append([]string{"docker"}, args...), os.Environ()); err != nil {
			fmt.Fprintf(os.Stderr, "gocage: exec %s: %v\n", real, err)
		}
		return 127
	}
	code, err := relayBuild(sock, args, os.Stdin, os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gocage: the docker build relay: %v\n", err)
		return 125
	}
	return code
}

// relayBuild sends one build to the relay and copies its output back.
func relayBuild(sock string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	dir, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	c, err := net.Dial("unix", sock)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	req, _ := json.Marshal(buildRequest{Args: args, Dir: dir, Env: relayEnv(os.Environ())})
	if _, err := c.Write(append(req, '\n')); err != nil {
		return 0, err
	}
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	go func() {
		if _, ok := <-sigs; ok {
			c.Close() // the relay kills the build
		}
	}()
	go func() {
		var mu sync.Mutex
		w := frameWriter{&mu, c, frameStdin}
		if stdin != nil {
			_, _ = io.Copy(w, stdin)
		}
		mu.Lock()
		_ = writeFrame(c, frameStdin, nil)
		mu.Unlock()
	}()
	for {
		typ, p, err := readFrame(c)
		if err != nil {
			return 0, fmt.Errorf("the relay closed the build without its status: %v", err)
		}
		switch typ {
		case frameStdout:
			_, _ = stdout.Write(p)
		case frameStderr:
			_, _ = stderr.Write(p)
		case frameExit:
			if len(p) != 4 {
				return 0, errors.New("a bad status frame")
			}
			return int(int32(binary.BigEndian.Uint32(p))), nil
		}
	}
}
