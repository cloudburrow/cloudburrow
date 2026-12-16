package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/emulatorbuild"
	"github.com/cloudburrow/cloudburrow/internal/hooks"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/statefmt"
	"github.com/cloudburrow/cloudburrow/internal/version"
)

// Running `up` in the background, waiting for it, and stopping it (#278).
//
// `up` hosts Cloud Tasks, Secret Manager, the metadata server and every
// port-forward in its own process, so it has to keep running. That made it
// awkward in CI: the job backgrounded it by hand, grepped its log for
// "press Ctrl-C", and scraped endpoints out of the log with sed. `stop` could
// not end it at all — it stopped the cluster under a process still serving.
//
// Each running `up` now records itself in a runtime file in its instance
// directory: its pid and its control address, which is how `wait` finds a
// control port that was OS-assigned. `up --detach` starts one in the
// background and returns once it is ready; `wait` polls its readiness; `stop`
// ends it before stopping the cluster.

// runtimeInfo is the runtime file's content. It doubles as the pidfile.
type runtimeInfo struct {
	PID int `json:"pid"`
	// ProcStart is the kernel's start time for PID, read by the process
	// itself when it wrote this file. A pid alone can be reused by any
	// process once `up` is gone; the pair cannot, so it is what identifies
	// a live `up` whatever its binary is called (#820). Absent in runtime
	// files written before it, and where the platform does not expose it.
	ProcStart string    `json:"procStart,omitempty"`
	Control   string    `json:"control"`
	Log       string    `json:"log,omitempty"`
	Detached  bool      `json:"detached"`
	Started   time.Time `json:"started"`
	// Endpoints are the host addresses `up` bound, by service, recorded once
	// startup completes. Absent while starting.
	Endpoints map[string]string `json:"endpoints,omitempty"`
	// InCluster are the addresses a pod uses for the CLI-hosted services,
	// by service, when they are published to the cluster (#575).
	InCluster map[string]string `json:"inCluster,omitempty"`
	// Hooks are the lifecycle hooks' outcomes, by stage.
	Hooks map[string][]hooks.Result `json:"hooks,omitempty"`
	// Services are the services this `up` serves. `env` exports exactly
	// these for a running instance, whatever its own flags select: without
	// them, `env` with no --services exported every default service, and the
	// ones the instance never started pointed at another instance's default
	// ports (#652). Absent in runtime files written before it.
	Services []config.Service `json:"services,omitempty"`
	// Args are the arguments up ran with (after `up`, --offline apart), and
	// Offline whether it was --offline: what `cloud move` starts again with.
	Args    []string `json:"args,omitempty"`
	Offline bool     `json:"offline,omitempty"`
	// IAMEnforcement is this up's --iam-enforcement, "off" or "on" (#1879).
	IAMEnforcement string `json:"iamEnforcement,omitempty"`
	// AllowUnconfinedContainers is this up's --allow-unconfined-containers
	// (#2162).
	AllowUnconfinedContainers bool `json:"allowUnconfinedContainers,omitempty"`
	// Compute and DockerHost are the compute host and the DOCKER_HOST that
	// reaches its Docker through this up's SSH connection (#2209), which
	// `env` exports so the developer's docker and kind reach it too.
	// Absent for an instance on this machine's Docker.
	Compute    string `json:"compute,omitempty"`
	DockerHost string `json:"dockerHost,omitempty"`
	// Emulators are the builds of the emulators `up` builds images for
	// (#2392): CloudBurrow's patched build, or Google's stock image when
	// this CLI embeds none. Recorded once startup completes.
	Emulators []emulatorbuild.Build `json:"emulators,omitempty"`
	// Settings are the settings this up runs with that `status` and `env`
	// would otherwise take from their own flags (#2335). Absent in runtime
	// files written before it, which are read with the flags' values, apart
	// from IAMEnforcement and AllowUnconfinedContainers above.
	Settings *instanceSettings `json:"settings,omitempty"`
}

// instanceSettings are a running up's settings, as its runtime file records
// them (#2335): `status --name x` without the --ephemeral, --bind-address,
// --iam-enforcement or --allow-unconfined-containers up was given described
// the instance its own flags would start, not the one running. The licence
// and terms acceptances are recorded as whether they were given, nothing
// else: who accepted them, when and how stay in their own files, and no
// secret or token is ever written here. Every field is written, so false is
// told apart from a runtime file that predates them.
type instanceSettings struct {
	Mode                      config.Mode `json:"mode"`
	BindAddress               string      `json:"bindAddress"`
	IAMEnforcement            string      `json:"iamEnforcement"`
	AllowUnconfinedContainers bool        `json:"allowUnconfinedContainers"`
	AcceptMSSQLEULA           bool        `json:"acceptMssqlEula"`
	AcceptAlloyDBOmniTerms    bool        `json:"acceptAlloydbOmniTerms"`
	// The gated BigQuery models' licences `up` was started accepting
	// (#2295); the console's acceptances are in the terms ledger.
	AcceptTimesFMTerms bool `json:"acceptTimesfmNoncommercialTerms,omitempty"`
	AcceptTabFMTerms   bool `json:"acceptTabfmNoncommercialTerms,omitempty"`
	// AcceptOracleInstantClientTerms is #2316's.
	AcceptOracleInstantClientTerms bool `json:"acceptOracleInstantClientTerms"`
	// The local AI endpoint's model and embeddings (#2454): whether it is
	// served (localAIServed), which gcloud-setup's aiplatform override
	// follows, so `gcloud-setup --name x` without up's --local-ai-* flags
	// names the endpoint the instance runs, not a refusal.
	LocalAIModelPath  string `json:"localAIModelPath,omitempty"`
	LocalAIEmbeddings bool   `json:"localAIEmbeddings,omitempty"`
}

// settingsOf is what a runtime file records of cfg's settings.
func settingsOf(cfg config.Config) *instanceSettings {
	return &instanceSettings{
		Mode:                           cfg.Mode,
		BindAddress:                    cfg.BindAddress,
		IAMEnforcement:                 iamEnforcementMode(cfg),
		AllowUnconfinedContainers:      cfg.AllowUnconfinedContainers,
		AcceptMSSQLEULA:                cfg.AcceptMSSQLEULA,
		AcceptAlloyDBOmniTerms:         cfg.AlloyDB.AcceptOmniTerms,
		AcceptTimesFMTerms:             cfg.AcceptTimesFMTerms,
		AcceptTabFMTerms:               cfg.AcceptTabFMTerms,
		AcceptOracleInstantClientTerms: cfg.AlloyDB.AcceptOracleInstantClientTerms,
		LocalAIModelPath:               cfg.LocalAI.ModelPath,
		LocalAIEmbeddings:              cfg.LocalAI.Embeddings,
	}
}

func runtimePath(cfg config.Config) string { return filepath.Join(cfg.InstanceDir(), "up.json") }
func upLogPath(cfg config.Config) string   { return filepath.Join(cfg.InstanceDir(), "up.log") }

func readRuntime(cfg config.Config) (runtimeInfo, error) {
	var info runtimeInfo
	b, err := os.ReadFile(runtimePath(cfg))
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(b, &info); err != nil {
		return info, fmt.Errorf("read %s: %w", runtimePath(cfg), err)
	}
	return info, nil
}

// running returns the instance's live `up`, if there is one. A runtime file
// whose process is gone — killed with -9, or a crashed host — is stale and
// reported as not running, so it cannot block the next start.
func running(cfg config.Config) (runtimeInfo, bool) {
	info, err := readRuntime(cfg)
	if err != nil || info.PID <= 0 {
		return info, false
	}
	return info, isOurUp(info)
}

// The process table, as isOurUp reads it; tests replace these.
var (
	pidAlive     = func(pid int) bool { err := syscall.Kill(pid, 0); return err == nil || errors.Is(err, syscall.EPERM) }
	pidStartTime = procStartTime
	pidCommand   = func(pid int) (string, error) {
		out, err := exec.Command("ps", "-o", "comm=", "-p", fmt.Sprint(pid)).Output()
		return strings.TrimSpace(string(out)), err
	}
)

// isOurUp reports whether the runtime file's process is alive and is still
// the `up` that wrote it.
//
// Liveness alone is not enough: a stale runtime file's pid can have been
// reused by an unrelated process, and `stop` must never signal one of those.
// The start time recorded beside the pid must match the live process's, so
// a binary of any name is found and a reused pid never is (#820). It used to
// be the process's name that was checked, and an `up` built as anything not
// containing "cloudburrow" could not be found by `env`, `status` or `stop`.
//
// A runtime file written before the start time was recorded has only the
// name to go by, and is checked by it as it was then.
func isOurUp(info runtimeInfo) bool {
	if info.PID <= 0 || !pidAlive(info.PID) {
		return false
	}
	if info.ProcStart != "" {
		now, err := pidStartTime(info.PID)
		return err == nil && now == info.ProcStart
	}
	comm, err := pidCommand(info.PID)
	return err == nil && strings.Contains(filepath.Base(comm), "cloudburrow")
}

// runtimeFile is the lifecycle component that owns the runtime file. It is
// registered right after the control server, so the file names a control
// address that is already listening, and it is removed on the way down
// whether startup succeeded or not.
type runtimeFile struct {
	cfg      config.Config
	control  *lifecycle.ControlServer
	detached bool
	info     runtimeInfo
	// token is the admin token (#553), written beside the runtime file for
	// the instance's life and never into it.
	token string
	// args are up's own arguments, so `cloud move` starts the instance
	// again as it was started (#2209).
	args    []string
	offline bool
}

func (r *runtimeFile) Name() string { return "runtime-file" }

func (r *runtimeFile) Start(context.Context) error {
	r.info = runtimeInfo{PID: os.Getpid(), Control: r.control.Addr(), Detached: r.detached, Started: time.Now().UTC(),
		Services: r.cfg.EnabledServices(), IAMEnforcement: iamEnforcementMode(r.cfg), AllowUnconfinedContainers: r.cfg.AllowUnconfinedContainers, Args: r.args, Offline: r.offline,
		Settings: settingsOf(r.cfg)}
	if c := currentCompute(); c != nil {
		r.info.Compute, r.info.DockerHost = c.record.Target.String(), c.session.DockerHost()
	}
	// Unreadable only where the platform does not expose it; the file is
	// then identified by the process's name, as before #820.
	r.info.ProcStart, _ = procStartTime(r.info.PID)
	if r.detached {
		r.info.Log = upLogPath(r.cfg)
	}
	if r.token != "" {
		if err := privateInstanceDir(r.cfg); err != nil {
			return err
		}
		if err := os.WriteFile(adminTokenPath(r.cfg), []byte(r.token+"\n"), 0o600); err != nil {
			return fmt.Errorf("write the admin token: %w", err)
		}
	}
	if err := r.write(); err != nil {
		return err
	}
	// Recorded where `stop --name` finds it whatever its state directory
	// (#2576).
	if err := registerInstance(r.cfg, r.info); err != nil {
		return fmt.Errorf("record the instance in %s: %w", instanceRegistryDir(), err)
	}
	return nil
}

// RecordHooks records a stage's outcomes, for `status`.
func (r *runtimeFile) RecordHooks(stage string, res []hooks.Result) error {
	if r.info.Hooks == nil {
		r.info.Hooks = map[string][]hooks.Result{}
	}
	r.info.Hooks[stage] = res
	return r.write()
}

// Publish records the endpoints once every one is bound, the in-cluster
// addresses of the services published to the cluster, and the emulator
// builds the instance runs (#2392).
func (r *runtimeFile) Publish(endpoints, inCluster map[string]string, emulators []emulatorbuild.Build) error {
	r.info.Endpoints = endpoints
	r.info.Emulators = emulators
	if len(inCluster) > 0 {
		r.info.InCluster = inCluster
	}
	return r.write()
}

func (r *runtimeFile) write() error {
	b, _ := json.MarshalIndent(r.info, "", "  ")
	if err := os.MkdirAll(r.cfg.InstanceDir(), 0o700); err != nil {
		return err
	}
	// Written whole and renamed, so a reader never sees half a file.
	tmp := runtimePath(r.cfg) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, runtimePath(r.cfg))
}

func (r *runtimeFile) Stop(context.Context) error {
	unregisterInstance(r.cfg, os.Getpid())
	// Only our own file: a second instance racing this one must not lose its.
	if info, err := readRuntime(r.cfg); err == nil && info.PID == os.Getpid() {
		_ = os.Remove(adminTokenPath(r.cfg))
		return os.Remove(runtimePath(r.cfg))
	}
	return nil
}

// errAlreadyRunning is returned by a foreground `up` for an instance that
// already has one.
var errAlreadyRunning = errors.New("already running")

// exitError carries a specific exit status to main.
type exitError struct {
	code int
	err  error
	// quiet exits without a message, for an ending that is not an error to
	// report, such as Ctrl-C on `logs --follow`.
	quiet bool
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

// Exit statuses of `wait`, and of `up --detach`, which waits the same way.
const (
	exitReady   = 0
	exitFailed  = 1
	exitTimeout = 2
)

// splitFlag removes a flag this command owns from args before the shared
// configuration parser sees them, which would refuse it as unknown. Both
// -name and --name, and both "=value" and a separate value, are accepted, as
// the flag package does.
func splitFlag(args []string, name string, boolean bool) (value string, found bool, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return value, found, append(rest, args[i:]...), nil
		}
		trimmed := strings.TrimLeft(a, "-")
		if !strings.HasPrefix(a, "-") || (trimmed != name && !strings.HasPrefix(trimmed, name+"=")) {
			rest = append(rest, a)
			continue
		}
		found = true
		if v, ok := strings.CutPrefix(trimmed, name+"="); ok {
			value = v
			continue
		}
		if boolean {
			value = "true"
			continue
		}
		if i+1 >= len(args) {
			return "", true, nil, fmt.Errorf("flag -%s needs a value", name)
		}
		value = args[i+1]
		i++
	}
	return value, found, rest, nil
}

// readiness is one /readyz answer.
type readiness struct {
	Ready      bool            `json:"ready"`
	State      string          `json:"state"`
	Components map[string]bool `json:"components"`
	// Timing is each component's start and duration (#312).
	Timing map[string]componentTiming `json:"timing,omitempty"`
	Error  string                     `json:"error"`
}

type componentTiming struct {
	StartedAt    time.Time `json:"started_at"`
	ReadyAfterMS int64     `json:"ready_after_ms"`
}

func (r readiness) notReady() []string {
	var out []string
	for name, ok := range r.Components {
		if !ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// awaitReady polls an instance until it is ready, has failed, or the timeout
// passes, and returns the exit status that outcome maps to. alive, when set,
// reports whether the process being waited for still exists: a process that
// exited during startup is a failure now, not a timeout later.
//
// Readiness is read only from the control address the instance recorded in
// its own runtime file, and, when pid is set, only from that process's file.
// It used to fall back to the configured control port, and a second instance
// whose `up` had failed to bind that port — because another instance held it
// — read the other instance's readiness and reported itself ready (#282).
func awaitReady(cfg config.Config, timeout time.Duration, pid int, alive func() bool) (readiness, int) {
	c := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(timeout)
	var last readiness
	for {
		info, _ := readRuntime(cfg)
		control := info.Control
		switch {
		case pid > 0 && info.PID != pid:
			// Not yet written by the process being waited for.
			control = ""
		case pid == 0 && !isOurUp(info):
			// Stale, or absent: nothing of this instance's to ask.
			control = ""
		}
		if control != "" {
			if resp, err := c.Get("http://" + control + "/readyz"); err == nil {
				var r readiness
				_ = json.NewDecoder(resp.Body).Decode(&r)
				_ = resp.Body.Close()
				last = r
				switch {
				// Ready means usable: when a runtime file names the process,
				// its endpoints must be recorded too, or an `env` run straight
				// after this returns would miss every OS-assigned port. They
				// are written a moment after /readyz first answers 200.
				case resp.StatusCode == http.StatusOK && r.Ready && (info.PID == 0 || info.Endpoints != nil):
					return r, exitReady
				case r.State == "failed":
					return r, exitFailed
				}
			}
		}
		if alive != nil && !alive() {
			return last, exitFailed
		}
		if time.Now().After(deadline) {
			return last, exitTimeout
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// printReadiness writes the per-component breakdown.
func printReadiness(w io.Writer, r readiness) {
	if len(r.Components) == 0 {
		fmt.Fprintln(w, "  no readiness report yet: the control server is not answering")
		return
	}
	names := make([]string, 0, len(r.Components))
	for n := range r.Components {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		state := "ready"
		if !r.Components[n] {
			state = "NOT READY"
		}
		fmt.Fprintf(w, "  %-28s %s\n", n, state)
	}
	if r.Error != "" {
		fmt.Fprintf(w, "  error: %s\n", r.Error)
	}
}

// runWait implements `cloudburrow wait`.
func runWait(args []string, stdout, stderr io.Writer) error {
	value, _, rest, err := splitFlag(args, "timeout", false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return errUsage
	}
	timeout := 5 * time.Minute
	if value != "" {
		if timeout, err = time.ParseDuration(value); err != nil || timeout <= 0 {
			fmt.Fprintf(stderr, "invalid -timeout %q: want a positive duration such as 5m\n", value)
			return errUsage
		}
	}
	cfg, err := config.Load(config.Options{Args: rest, Output: stderr})
	if err != nil {
		return err
	}
	var alive func() bool
	if info, ok := running(cfg); ok {
		alive = func() bool { return isOurUp(info) }
	}
	pid := 0
	if info, ok := running(cfg); ok {
		pid = info.PID
	}
	r, code := awaitReady(cfg, timeout, pid, alive)
	switch code {
	case exitReady:
		fmt.Fprintf(stdout, "instance %q is ready\n", cfg.Name)
		printReadiness(stdout, r)
		return nil
	case exitFailed:
		fmt.Fprintf(stdout, "instance %q failed to start\n", cfg.Name)
		printReadiness(stdout, r)
		return &exitError{code: exitFailed, err: fmt.Errorf("instance %q failed", cfg.Name)}
	default:
		fmt.Fprintf(stdout, "instance %q was not ready after %s; not ready: %s\n",
			cfg.Name, timeout, strings.Join(r.notReady(), ", "))
		printReadiness(stdout, r)
		return &exitError{code: exitTimeout, err: fmt.Errorf("timed out after %s", timeout)}
	}
}

// runDetached starts `up` in the background and returns once it is ready.
//
// The child is the same binary with the same arguments, less -detach, in a
// session of its own, so it survives the shell that started it; its output
// goes to up.log in the instance directory. On failure or timeout the log's
// tail is printed, because the child's own messages are the explanation.
func runDetached(args []string, timeout time.Duration, offline bool, stdout, stderr io.Writer) error {
	cfg, err := config.Load(config.Options{Args: args, Output: stderr})
	if err != nil {
		return err
	}
	if info, ok := running(cfg); ok {
		// Idempotent: the instance is what was asked for. It is still waited
		// on, so "exit 0" means ready here as it does on a fresh start.
		r, code := awaitReady(cfg, timeout, info.PID, func() bool { return isOurUp(info) })
		if code != exitReady {
			printReadiness(stdout, r)
			return &exitError{code: code, err: fmt.Errorf("instance %q is running (pid %d) but not ready", cfg.Name, info.PID)}
		}
		fmt.Fprintf(stdout, "instance %q is already running (pid %d, control http://%s)\n", cfg.Name, info.PID, info.Control)
		return nil
	}

	// A state directory this release cannot bring up (#2624) is refused
	// here, in the terminal, rather than in the background process's log.
	// The background `up` checks again and does the migrating.
	if _, err := statefmt.Check(cfg.InstanceDir(), version.Get().Version); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.InstanceDir(), 0o700); err != nil {
		return err
	}
	// A stale runtime file would name a dead process's control address,
	// which the wait below would otherwise poll until the child replaced it.
	_ = os.Remove(runtimePath(cfg))
	_ = os.Remove(adminTokenPath(cfg))
	logf, err := os.OpenFile(upLogPath(cfg), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logf.Close() }()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	childArgs := []string{"up"}
	if offline {
		childArgs = append(childArgs, "--offline")
	}
	child := exec.Command(exe, append(childArgs, args...)...)
	child.Stdout, child.Stderr = logf, logf
	child.Env = append(os.Environ(), detachedEnv+"=1")
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		return fmt.Errorf("start the background process: %w", err)
	}
	exited := make(chan struct{})
	go func() { _ = child.Wait(); close(exited) }()
	alive := func() bool {
		select {
		case <-exited:
			return false
		default:
			return true
		}
	}

	r, code := awaitReady(cfg, timeout, child.Process.Pid, alive)
	if code == exitReady {
		info, _ := readRuntime(cfg)
		fmt.Fprintf(stdout, "instance %q is ready in the background (pid %d)\n", cfg.Name, child.Process.Pid)
		fmt.Fprintf(stdout, "  control: http://%s\n  log:     %s\n", info.Control, upLogPath(cfg))
		fmt.Fprintln(stdout, "  `cloudburrow env` prints the endpoints; `cloudburrow stop` ends it")
		// The child's warnings are in its log; a stock emulator is said
		// here too, where the developer is looking (#2392).
		printStockEmulators(stderr, info.Emulators)
		return nil
	}
	if alive() {
		// A timeout leaves no half-started background process behind.
		_ = child.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(time.Duration(cfg.ShutdownTimeout)):
			_ = child.Process.Kill()
		}
	}
	printReadiness(stdout, r)
	fmt.Fprintf(stderr, "\nlast lines of %s:\n", upLogPath(cfg))
	printDiagnostics(stderr, upLogPath(cfg), 40)
	printTail(stderr, upLogPath(cfg), 40)
	if code == exitTimeout {
		return &exitError{code: code, err: fmt.Errorf("instance %q was not ready after %s; not ready: %s",
			cfg.Name, timeout, strings.Join(r.notReady(), ", "))}
	}
	return &exitError{code: code, err: fmt.Errorf("instance %q failed to start", cfg.Name)}
}

// detachedEnv marks the background child, so it records itself as detached.
const detachedEnv = "CLOUDBURROW_DETACHED"

// maxDiagnosticsLines bounds printDiagnostics.
const maxDiagnosticsLines = 600

// printDiagnostics prints the last block of readiness diagnostics in the
// log at path (components.DiagnosticsBegin to DiagnosticsEnd), unless it
// starts within the last tail lines, which printTail prints anyway: a
// component whose pods never turned Ready wrote them just before its
// error, and 40 lines showed only their end, so CI's job log had none of
// them (#2990). At most maxDiagnosticsLines lines.
func printDiagnostics(w io.Writer, path string, tail int) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	var block []string
	in, total, begin := false, 0, 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		l := sc.Text()
		total++
		switch {
		case strings.Contains(l, components.DiagnosticsBegin):
			in, block, begin = true, []string{l}, total
		case in:
			block = append(block, l)
			if strings.Contains(l, components.DiagnosticsEnd) {
				in = false
			}
		}
	}
	if len(block) == 0 || total-begin < tail {
		return
	}
	fmt.Fprintf(w, "\nreadiness diagnostics from %s:\n", path)
	if len(block) > maxDiagnosticsLines {
		block = append(block[:maxDiagnosticsLines], "  ...")
	}
	for _, l := range block {
		fmt.Fprintf(w, "  %s\n", l)
	}
}

func printTail(w io.Writer, path string, n int) {
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(w, "  (%v)\n", err)
		return
	}
	defer func() { _ = f.Close() }()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	for _, l := range lines {
		fmt.Fprintf(w, "  %s\n", l)
	}
}

// stopRunning ends the instance's running `up`, if there is one, and waits for
// it to exit. It is what `stop` does first: stopping the cluster under a
// process still serving it left that process holding ports and tunnels to
// nothing.
func stopRunning(cfg config.Config, stdout io.Writer) error {
	info, ok := running(cfg)
	if !ok {
		// A stale file names nothing to stop; removing it is the cleanup.
		_ = os.Remove(runtimePath(cfg))
		_ = os.Remove(adminTokenPath(cfg))
		return nil
	}
	p, err := os.FindProcess(info.PID)
	if err != nil {
		return err
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("signal pid %d: %w", info.PID, err)
	}
	// The drain is bounded by the instance's own shutdown timeout; a little
	// more is allowed for the process to exit after it.
	deadline := time.Now().Add(time.Duration(cfg.ShutdownTimeout) + 10*time.Second)
	for isOurUp(info) {
		if time.Now().After(deadline) {
			return fmt.Errorf("pid %d did not exit within %s of SIGTERM", info.PID, time.Duration(cfg.ShutdownTimeout)+10*time.Second)
		}
		time.Sleep(200 * time.Millisecond)
	}
	_ = os.Remove(runtimePath(cfg))
	_ = os.Remove(adminTokenPath(cfg))
	unregisterInstance(cfg, info.PID)
	fmt.Fprintf(stdout, "stopped cloudburrow up (pid %d)\n", info.PID)
	return nil
}

// upFlags separates `up`'s own -detach and -detach-timeout from the shared
// configuration flags.
func upFlags(args []string) (detach bool, timeout time.Duration, rest []string, err error) {
	v, found, rest, err := splitFlag(args, "detach", true)
	if err != nil {
		return false, 0, nil, err
	}
	if found {
		switch v {
		case "true", "1", "":
			detach = true
		case "false", "0":
		default:
			return false, 0, nil, fmt.Errorf("invalid -detach %q", v)
		}
	}
	tv, _, rest, err := splitFlag(rest, "detach-timeout", false)
	if err != nil {
		return false, 0, nil, err
	}
	timeout = 10 * time.Minute
	if tv != "" {
		if timeout, err = time.ParseDuration(tv); err != nil || timeout <= 0 {
			return false, 0, nil, fmt.Errorf("invalid -detach-timeout %q: want a positive duration such as 10m", tv)
		}
	}
	return detach, timeout, rest, nil
}
