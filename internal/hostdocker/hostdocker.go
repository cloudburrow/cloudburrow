// Package hostdocker runs the host's Docker CLI, and the tools that drive
// it (kind), without the user's Docker credentials (#3377).
//
// A plain `docker pull us-central1-docker.pkg.dev/...` on a workstation where
// `gcloud auth configure-docker` has run executes docker-credential-gcloud,
// which runs gcloud and reads the user's Google configuration and
// credentials; ecr-login, acr and desktop helpers do the same for AWS, Azure
// and Docker Desktop's keychain. CloudBurrow is local-only: it never reads or
// sends host registry credentials. Every host Docker invocation therefore
// goes through this package, which points DOCKER_CONFIG at a directory
// CloudBurrow owns whose config.json has no auths, no credsStore and no
// credHelpers. That directory keeps the user's Docker context: config.json
// carries the host's currentContext (and cliPluginsExtraDirs), and
// contexts/ and cli-plugins/ link to the host's, so Docker Desktop, colima
// and remote contexts resolve, and buildx is found, exactly as before.
//
// test/repo's TestHostDockerGoesThroughHelper fails on any new direct
// exec.Command("docker", ...) or exec.Command("kind", ...) in cmd/ or
// internal/.
package hostdocker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// configEnv is the Docker CLI's configuration directory variable.
	configEnv = "DOCKER_CONFIG"
	// authConfigEnv is Docker CLI 28's inline credentials variable: a
	// config.json "auths" document in the environment. It is dropped.
	authConfigEnv = "DOCKER_AUTH_CONFIG"
	// marker names a directory this package wrote, so a CloudBurrow
	// process started with DOCKER_CONFIG already pointing at one (a child of
	// another) resolves the host's context through it rather than nesting.
	marker = ".cloudburrow-no-credentials"
)

var (
	mu       sync.Mutex
	chosen   string // the instance-owned directory UseDir set, or ""
	prepared string // the directory prepared for chosen, once it is
)

// UseDir makes dir, which the instance owns (cfg.InstanceDir()/docker-config),
// the configuration directory for this process's Docker invocations. Without
// it the directory is the user's cache directory's cloudburrow/docker-config.
func UseDir(dir string) {
	mu.Lock()
	defer mu.Unlock()
	if dir != chosen {
		chosen, prepared = dir, ""
	}
}

// ConfigDir returns the credential-free Docker configuration directory,
// writing it first if this process has not.
func ConfigDir() (string, error) {
	mu.Lock()
	defer mu.Unlock()
	if prepared != "" {
		return prepared, nil
	}
	dir := chosen
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			base = os.TempDir()
		}
		dir = filepath.Join(base, "cloudburrow", "docker-config")
	}
	if err := prepare(dir, hostConfigDir()); err != nil {
		return "", err
	}
	prepared = dir
	return dir, nil
}

// CommandContext is exec.CommandContext for bin (docker, a configured docker
// binary, or kind) with Env applied.
func CommandContext(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = Env(nil)
	return cmd
}

// Command is exec.Command for bin with Env applied.
func Command(bin string, args ...string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	cmd.Env = Env(nil)
	return cmd
}

// Env returns env (os.Environ() when nil) with DOCKER_CONFIG pointing at the
// credential-free directory and DOCKER_AUTH_CONFIG removed. A caller that
// builds its own environment for a docker command passes it through here.
// If the directory cannot be written, DOCKER_CONFIG names a directory that
// does not exist, which the Docker CLI reads as an empty configuration: a
// failure never falls back to the user's credentials.
func Env(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	dir, err := ConfigDir()
	if err != nil {
		dir = filepath.Join(os.TempDir(), "cloudburrow-docker-config-unavailable", "none")
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, configEnv+"=") || strings.HasPrefix(kv, authConfigEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, configEnv+"="+dir)
}

// hostConfigDir is the Docker CLI's own configuration directory: the
// DOCKER_CONFIG this process was started with, or ~/.docker.
func hostConfigDir() string {
	if d := os.Getenv(configEnv); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".docker")
}

// hostSettings are the only config.json fields carried over. Decoding into
// this struct leaves auths, credsStore, credHelpers, proxies and everything
// else behind: they are never kept, written or logged.
type hostSettings struct {
	CurrentContext      string   `json:"currentContext,omitempty"`
	CLIPluginsExtraDirs []string `json:"cliPluginsExtraDirs,omitempty"`
}

// placeholder is the one, empty, "auths" entry of the written config.json.
// A config.json with no auths, no credsStore and no credHelpers is not
// credential-free: the Docker CLI then picks the platform's default store
// (credentials.DetectDefaultStore: docker-credential-osxkeychain, -desktop,
// -secretservice, -pass or -wincred, whichever is on PATH) and runs it for
// every registry. Any auths entry turns that detection off, so the CLI uses
// the file itself, which has no credentials: pulls are anonymous. The name
// is under .invalid, which never resolves (RFC 2606).
const placeholder = "no-host-credentials.cloudburrow.invalid"

// written is the whole of the written config.json.
type written struct {
	Auths               map[string]struct{} `json:"auths"`
	CurrentContext      string              `json:"currentContext,omitempty"`
	CLIPluginsExtraDirs []string            `json:"cliPluginsExtraDirs,omitempty"`
}

// prepare writes dir's config.json from src's context settings and links
// dir/contexts and dir/cli-plugins to src's.
func prepare(dir, src string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var s hostSettings
	if src != "" {
		if raw, err := os.ReadFile(filepath.Join(src, "config.json")); err == nil {
			// A config.json Docker cannot parse either gives no context.
			_ = json.Unmarshal(raw, &s)
		}
	}
	raw, err := json.MarshalIndent(written{
		Auths:          map[string]struct{}{placeholder: {}},
		CurrentContext: s.CurrentContext, CLIPluginsExtraDirs: s.CLIPluginsExtraDirs,
	}, "", "\t")
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, "config.json"), append(raw, '\n')); err != nil {
		return err
	}
	for _, sub := range []string{"contexts", "cli-plugins"} {
		if err := link(dir, src, sub); err != nil {
			return err
		}
	}
	return writeAtomic(filepath.Join(dir, marker), []byte("Written by CloudBurrow (#3377): Docker configuration without credentials.\n"))
}

// link points dir/sub at src/sub (resolved, so a directory this package
// wrote passes the host's on), replacing an older link, or removes the link
// when src has none.
func link(dir, src, sub string) error {
	at := filepath.Join(dir, sub)
	target := ""
	if src != "" {
		if t, err := filepath.EvalSymlinks(filepath.Join(src, sub)); err == nil {
			if fi, err := os.Stat(t); err == nil && fi.IsDir() {
				target = t
			}
		}
	}
	fi, err := os.Lstat(at)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink == 0:
		// Not a link this package made: leave it.
		return nil
	case err == nil:
		if cur, _ := os.Readlink(at); cur == target {
			return nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if target == "" {
		if err == nil {
			return os.Remove(at)
		}
		return nil
	}
	tmp := at + ".tmp-" + randSuffix()
	if err := os.Symlink(target, tmp); err != nil {
		// No symlinks (some Windows setups): Docker still resolves
		// DOCKER_HOST and the default context.
		return nil
	}
	if err := os.Rename(tmp, at); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(f.Name(), 0o600)
	}
	if werr == nil {
		werr = os.Rename(f.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(f.Name())
	}
	return werr
}

var linkSeq atomic.Int64

func randSuffix() string {
	return strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(linkSeq.Add(1), 10)
}

// reset forgets the prepared directory (tests).
func reset() {
	mu.Lock()
	defer mu.Unlock()
	chosen, prepared = "", ""
}
