package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// The per-user registry of running instances (#2576).
//
// A running `up` records itself in its instance directory (runtimeInfo),
// which is under its state directory. `stop --name x` without the
// --state-dir its up was given looked in the default state directory,
// found no up there, stopped the kind cluster (whose name is the
// instance's alone) and reported success, while the up went on serving
// tunnels to nothing and blocked the next start. So each up also records
// where it runs in one directory per user, whatever its state directory:
// <home>/.cloudburrow/.running/<name>.json (instance names never start with
// a dot, so no instance's directory is this one). `stop` and `delete` look
// there for the instance's up, and act on the state directory it names.

// instanceRegistryEnv moves the registry: unit tests point it at a
// temporary directory, so no test reads or writes this user's.
const instanceRegistryEnv = "CLOUDBURROW_INSTANCE_REGISTRY"

// instanceRegistryDir is the registry's directory, or "" when there is no
// home directory to keep it in.
func instanceRegistryDir() string {
	if d := os.Getenv(instanceRegistryEnv); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".cloudburrow", ".running")
}

// registryEntry is one running instance's record.
type registryEntry struct {
	Name string `json:"name"`
	// StateDir is the up's state directory, absolute.
	StateDir string `json:"stateDir"`
	// PID and ProcStart identify the up as its runtime file does.
	PID       int       `json:"pid"`
	ProcStart string    `json:"procStart,omitempty"`
	Started   time.Time `json:"started"`
}

func registryPath(name string) string {
	d := instanceRegistryDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, name+".json")
}

// live reports whether the entry's up is still running.
func (e registryEntry) live() bool {
	return isOurUp(runtimeInfo{PID: e.PID, ProcStart: e.ProcStart})
}

// readRegistry reads name's entry, live or not.
func readRegistry(name string) (registryEntry, bool) {
	var e registryEntry
	p := registryPath(name)
	if p == "" {
		return e, false
	}
	b, err := os.ReadFile(p)
	if err != nil || json.Unmarshal(b, &e) != nil || e.Name != name || e.PID <= 0 {
		return registryEntry{}, false
	}
	return e, true
}

// registerInstance records the up info describes as cfg's instance. An
// entry another live up holds is left: that up's instance is the same
// cluster, and this up will fail on it.
func registerInstance(cfg config.Config, info runtimeInfo) error {
	p := registryPath(cfg.Name)
	if p == "" {
		return nil
	}
	if e, ok := readRegistry(cfg.Name); ok && e.PID != info.PID && e.live() {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(registryEntry{Name: cfg.Name, StateDir: cfg.StateDir, PID: info.PID,
		ProcStart: info.ProcStart, Started: info.Started}, "", "  ")
	tmp := p + "." + strconv.Itoa(info.PID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// unregisterInstance removes cfg's entry when it is pid's.
func unregisterInstance(cfg config.Config, pid int) {
	if e, ok := readRegistry(cfg.Name); ok && e.PID == pid {
		_ = os.Remove(registryPath(cfg.Name))
	}
}

// registeredUp is name's live up as the registry records it. An entry
// whose up is gone (killed, or a crashed host) is removed.
func registeredUp(name string) (registryEntry, bool) {
	e, ok := readRegistry(name)
	if !ok {
		return e, false
	}
	if !e.live() {
		_ = os.Remove(registryPath(name))
		return registryEntry{}, false
	}
	return e, true
}

// errElsewhere means the instance's up runs with another state directory
// than the command was given: nothing was stopped or deleted.
var errElsewhere = errors.New("runs with another state directory")

// locateInstance finds the state directory of cfg's running up for stop
// and delete (#2576), before either touches anything. When cfg's own state
// directory has the up, or no up of the instance runs, cfg is answered as
// it is. When the registry has the instance's up in another state
// directory, cfg is loaded again with that one, unless the state directory
// was set (--state-dir, CLOUDBURROW_STATE_DIR or a configuration file):
// then the command refuses, as it does when an up of the instance runs
// that the registry does not know (one a CLI before #2576 started), whose
// state directory cannot be told for certain. Stopping the cluster under
// either would leave its up serving nothing and report success.
func locateInstance(args []string, cfg config.Config, verb string, stdout, stderr io.Writer) (config.Config, error) {
	if _, ok := running(cfg); ok {
		return cfg, nil
	}
	if e, ok := registeredUp(cfg.Name); ok {
		if sameDir(e.StateDir, cfg.StateDir) {
			return cfg, nil
		}
		if cfg.Source.StateDirSet {
			return cfg, fmt.Errorf("instance %q %w: its up (pid %d) runs with state directory %s, not %s; "+
				"run `cloudburrow %s --name %s --state-dir %s`. Nothing was stopped",
				cfg.Name, errElsewhere, e.PID, e.StateDir, cfg.StateDir, verb, cfg.Name, e.StateDir)
		}
		found, err := config.Load(config.Options{Args: append(append([]string(nil), args...), "--state-dir", e.StateDir), Output: stderr})
		if err != nil {
			return cfg, err
		}
		fmt.Fprintf(stdout, "instance %s runs with state directory %s\n", cfg.Name, e.StateDir)
		return found, nil
	}
	if pid, dir, ok := unregisteredUp(cfg); ok {
		where := "a state directory it could not be told from its command line"
		if dir != "" {
			where = "state directory " + dir
		}
		return cfg, fmt.Errorf("instance %q %w: an up of it (pid %d), started by a CloudBurrow before #2576, runs with %s, not %s; "+
			"run `cloudburrow %s` again with that up's --state-dir. Nothing was stopped",
			cfg.Name, errElsewhere, pid, where, cfg.StateDir, verb)
	}
	return cfg, nil
}

// sameDir reports whether a and b are one directory.
func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// process is one process of this user's: its pid and its arguments.
type process struct {
	PID  int
	Args []string
}

// listProcesses is the machine's processes; tests replace it.
var listProcesses = func() ([]process, error) {
	out, err := exec.Command("ps", "-axww", "-o", "pid=,args=").Output()
	if err != nil {
		return nil, err
	}
	var ps []process
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		ps = append(ps, process{PID: pid, Args: f[1:]})
	}
	return ps, nil
}

// unregisteredUp finds a running `cloudburrow up` of cfg's instance, that
// the registry does not know, with another state directory than cfg's:
// its pid and the state directory its command line names ("" when it
// names none it could be told from).
func unregisteredUp(cfg config.Config) (int, string, bool) {
	ps, err := listProcesses()
	if err != nil {
		return 0, "", false
	}
	for _, p := range ps {
		if p.PID == os.Getpid() || len(p.Args) < 2 || !strings.Contains(filepath.Base(p.Args[0]), "cloudburrow") {
			continue
		}
		name, dir, ok := upCommandLine(p.Args[1:])
		if !ok || name != cfg.Name {
			continue
		}
		switch {
		case dir == "" && !cfg.Source.StateDirSet:
			continue // the default state directory, cfg's own
		case dir != "" && !filepath.IsAbs(dir):
			return p.PID, "", true // relative to a directory not known here
		case dir != "" && sameDir(dir, cfg.StateDir):
			continue
		}
		return p.PID, dir, true
	}
	return 0, "", false
}

// upCommandLine reads an `up` command line's instance name and state
// directory; ok is false when it is not `up`.
func upCommandLine(args []string) (name, stateDir string, ok bool) {
	if len(args) == 0 || args[0] != "up" {
		return "", "", false
	}
	name = config.DefaultName
	for i := 1; i < len(args); i++ {
		flag := strings.TrimLeft(args[i], "-")
		if flag == args[i] {
			continue
		}
		key, val, hasVal := strings.Cut(flag, "=")
		if !hasVal && i+1 < len(args) && (key == "name" || key == "state-dir") {
			val = args[i+1]
			i++
		}
		switch key {
		case "name":
			name = val
		case "state-dir":
			stateDir = val
		}
	}
	return name, stateDir, true
}
