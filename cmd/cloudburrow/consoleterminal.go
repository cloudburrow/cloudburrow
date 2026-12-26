package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai"
	"github.com/cloudburrow/cloudburrow/internal/terminal"
)

// The console's terminal (#781) is a pod in the instance's cluster. This
// file is its wiring: the pod's environment, which is the same pod
// environment a Cloud Run revision is given plus gcloud-setup's
// configuration at the addresses a pod reaches, and the adapter from
// internal/terminal to the console's narrow interface.

// podGcloudEnv is `gcloud-setup`'s configuration as a pod's environment:
// the endpoint override of every service gcloudVerified names that a pod
// can reach at inCluster, and no credential file: gcloud signs in through
// the pod's metadata server (#3413), with auth/disable_credentials unset.
// gcloud reads CLOUDSDK_<SECTION>_<PROPERTY> as it reads the configuration
// file, so the pod needs no file written into it.
//
// A service with no in-cluster address is left out rather than pointed at
// a host address: the pod cannot reach loopback, and a missing override
// sends that one command to Google's endpoint, where the pod holds no
// credential Google would accept.
func podGcloudEnv(inCluster map[string]string) []envVar {
	vars := []envVar{
		{"CLOUDSDK_CORE_DISABLE_USAGE_REPORTING", "true", ""},
		{"CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK", "true", ""},
		// As `cloudburrow env` and gcloud-setup set (#2038): gcloud's
		// User-Agent never asks the metadata server whether it runs on GCE.
		{"CLOUDSDK_METRICS_ENVIRONMENT", "cloudburrow", "gcloud's environment named, so it never probes the metadata server to find out"},
	}
	// A process in the pod outside a terminal shell signs in through the
	// pod's metadata server, as on Compute Engine, as the pod's account
	// (#3413); each shell is the console's user instead, with a credential
	// of its own (terminalCredential), and asks no metadata server. A GKE
	// pod's metadata.google.internal resolves to 169.254.169.254 in the
	// cluster's DNS, and that address on each node is the relay to the
	// instance's metadata server, which answers the pod as its own account
	// (clustermetadata.go, #2641, #3388); it mints nothing to a caller at
	// cloudburrow-host, which podEnvMap's GCE_METADATA_HOST names, so the
	// terminal names the relay instead. gcloud reads the server at
	// GCE_METADATA_ROOT, takes its credential from it when
	// core/check_gce_metadata is true, and Python's google-auth and Node's
	// gcp-metadata ping GCE_METADATA_IP. No name is looked up off the
	// cluster: metadata.google.internal is the cluster's own (#2284's leak
	// was a lookup the cluster's DNS did not answer). Without the
	// instance's metadata server in the cluster, gcloud takes nothing from
	// a metadata server.
	if addr := inCluster["metadata"]; isInClusterAddr(addr) {
		vars = append(vars,
			envVar{"CLOUDSDK_CORE_CHECK_GCE_METADATA", "true", "gcloud signs in as the pod's account, through its node's metadata relay"},
			envVar{"GCE_METADATA_HOST", "metadata.google.internal", "the metadata server through the node's relay: the pod's own account's tokens"},
			envVar{"GCE_METADATA_ROOT", "metadata.google.internal", "gcloud's metadata server: the node's relay to this instance's"},
			envVar{"GCE_METADATA_IP", "169.254.169.254", "google-auth's and gcp-metadata's metadata ping: the node's relay"})
	} else {
		vars = append(vars, envVar{"CLOUDSDK_CORE_CHECK_GCE_METADATA", "false", "gcloud takes no account or project from a metadata server"})
	}
	for _, v := range gcloudVerified {
		addr := inCluster[string(v.service)]
		if !isInClusterAddr(addr) {
			continue
		}
		vars = append(vars, envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_" + strings.ToUpper(v.property),
			"http://" + addr + v.path, "gcloud " + v.property + " at this instance"})
	}
	sort.Slice(vars, func(i, j int) bool { return vars[i].Name < vars[j].Name })
	return vars
}

// terminalEnv is the terminal pod's whole environment.
func terminalEnv(inCluster map[string]string) map[string]string {
	env := podEnvMap(inCluster)
	for _, v := range podGcloudEnv(inCluster) {
		env[v.Name] = v.Value
	}
	return env
}

// newConsoleTerminal is the terminal the console's drawer opens, reading
// the pod addresses when the pod is made, since the CLI-hosted services'
// are known only once cloudburrow-host has started.
// warm is the background import of the image from the offline cache, which
// the terminal waits for rather than racing it with a pull.
// trust is the environment that makes the pod trust the Google API relay's
// CA (#2689), nil while it is not applied.
//
// creds makes each shell's credential (terminalCredential), nil for none.
func newConsoleTerminal(cfg config.Config, addrs func() map[string]string, trust func() map[string]string, warm *terminalWarm, creds *metadata.Credentials) console.Terminal {
	kubeconfig := cfg.KubeconfigPath()
	return consoleTerminal{terminal.New(terminal.Config{
		Before:       warm.wait,
		PullProgress: terminalPullProgress(&images.PullMeter{Loader: &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}, Ref: terminal.Image}),
		Kube:         k8s.New(kubeconfig, "", cfg.Cluster.Namespace),
		KubeIn:       func(ns string) *k8s.Runner { return k8s.New(kubeconfig, "", ns) },
		Instance:     cfg.Name,
		// kubectl in the pod reads the instance's backends and the Cloud
		// Run workloads, and writes nothing.
		ViewNamespaces: []string{cfg.Cluster.Namespace, runadapter.WorkloadNamespace},
		Env: func() map[string]string {
			env := terminalEnv(addrs())
			if trust != nil {
				for k, v := range trust() {
					env[k] = v
				}
			}
			return env
		},
		Credential: terminalCredential(creds, addrs),
	})}
}

// terminalCredential makes a terminal shell's credential (#3413): the
// console's user's, as Cloud Shell's: authorizing it "grants your
// environment temporary credentials" so tools "use your credentials to make
// calls", and "This authorization lasts the lifetime of your Cloud Shell
// session" (https://docs.cloud.google.com/shell/docs/auth, read
// 2026-12-24). The console's user is the instance's owner
// (vertexai.LocalUser), and the terminal is opened only from the console
// session. The shell is given an authorized_user of its own, which gcloud,
// bq and the client libraries (GOOGLE_APPLICATION_CREDENTIALS) refresh at
// the instance's token endpoint through cloudburrow-host, for owner
// access tokens of metadata.SessionTokenTTL; the session's end drops it and
// revokes them (metadata/sessions.go). It is in no pod variable, spec or
// Secret: the pod's own processes still have the pod's account, through
// its metadata relay, which never mints the owner's token (#3388).
func terminalCredential(creds *metadata.Credentials, addrs func() map[string]string) func() (terminal.SessionCredential, error) {
	if creds == nil {
		return nil
	}
	return func() (terminal.SessionCredential, error) {
		addr := addrs()["metadata"]
		if !isInClusterAddr(addr) {
			return terminal.SessionCredential{}, errors.New("the instance's token endpoint is not reachable from the cluster yet")
		}
		tokenURI := "http://" + addr + "/token"
		rt, err := creds.IssueSessionRefreshToken()
		if err != nil {
			return terminal.SessionCredential{}, err
		}
		file, err := metadata.SessionCredentialFile(rt, tokenURI, vertexai.LocalUser)
		if err != nil {
			creds.EndSession(rt)
			return terminal.SessionCredential{}, err
		}
		return terminal.SessionCredential{
			File: file,
			Paths: map[string]string{
				// The client libraries' ADC.
				"GOOGLE_APPLICATION_CREDENTIALS": "",
				// gcloud's own configuration for the session, where
				// Setup stores the account, as `gcloud auth list` shows it.
				"CLOUDSDK_CONFIG": "gcloud",
			},
			Env: map[string]string{
				"CLOUDSDK_AUTH_DISABLE_CREDENTIALS": "false",
				// gcloud refreshes at auth/token_host (gcloudsetup.go).
				"CLOUDSDK_AUTH_TOKEN_HOST":      tokenURI,
				"CLOUDSDK_AUTH_MTLS_TOKEN_HOST": tokenURI,
				// The shell's gcloud is the user's account, not the pod's
				// from its metadata server.
				"CLOUDSDK_CORE_CHECK_GCE_METADATA": "false",
				"CLOUDSDK_CORE_ACCOUNT":            vertexai.LocalUser,
			},
			// The refresh token on stdin: the command prompts for it,
			// when it is not an argument.
			Setup: []string{"gcloud", "auth", "activate-refresh-token", vertexai.LocalUser},
			Stdin: []byte(rt + "\n"),
			End:   func() { creds.EndSession(rt) },
		}, nil
	}
}

// terminalPullProgress reads the first pull of the terminal image on the
// kind node through `docker exec`, outside the kubectl runner, as
// internal/images does (#826): the kubelet reports no bytes while a pull is
// under way, and the node's containerd does.
func terminalPullProgress(m *images.PullMeter) func(context.Context, string) (int64, int64, error) {
	return func(ctx context.Context, node string) (int64, int64, error) {
		p, err := m.Read(ctx, node)
		return p.Fetched, p.Total, err
	}
}

// consoleTerminal adapts terminal.Manager to console.Terminal.
type consoleTerminal struct{ m *terminal.Manager }

func (c consoleTerminal) Prepare(ctx context.Context, progress func(console.TerminalProgress)) error {
	return c.m.Prepare(ctx, func(p terminal.Progress) {
		progress(console.TerminalProgress{Message: p.Message, Step: p.Step,
			Fetched: p.Fetched, Total: p.Total, Elapsed: p.Elapsed})
	})
}

func (c consoleTerminal) Open(project string, cols, rows uint16) (console.TerminalSession, error) {
	s, err := c.m.Open(project, cols, rows)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// terminalWarm is `up`'s background import of the terminal image from the
// offline cache into the cluster's node (#824). The image is about 1 GB
// compressed and only the terminal drawer uses it, so it is not imported
// before anything starts, as the other cached images are; nor is it pulled
// when it is not cached, which would cost every `up` that download whether
// or not the terminal is ever opened.
type terminalWarm struct {
	mu      sync.Mutex
	done    chan struct{}
	started time.Time
	err     error
}

// start imports in the background until load returns or ctx, `up`'s own,
// is cancelled.
func (w *terminalWarm) start(ctx context.Context, load func(context.Context) error, out io.Writer) {
	w.mu.Lock()
	w.done = make(chan struct{})
	w.started = time.Now()
	done := w.done
	w.mu.Unlock()
	fmt.Fprintln(out, "  offline cache: importing the console terminal image in the background")
	go func() {
		err := load(ctx)
		w.mu.Lock()
		w.err = err
		w.mu.Unlock()
		switch {
		case err != nil && ctx.Err() == nil:
			fmt.Fprintf(out, "warning: the console terminal image was not imported from the offline cache: %v; "+
				"the cluster pulls it when the terminal is first opened\n", err)
		case err == nil:
			fmt.Fprintln(out, "  offline cache: console terminal image imported")
		}
		close(done)
	}()
}

// wait holds the terminal's first use until an import under way is done.
// A failed import is not the terminal's failure: the kubelet pulls the
// image instead, and the drawer shows that pull.
func (w *terminalWarm) wait(ctx context.Context, progress func(string)) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	done, started := w.done, w.started
	w.mu.Unlock()
	if done == nil {
		return nil
	}
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return nil
		default:
		}
		progress("Importing the terminal image from the offline cache into the cluster's node: " +
			time.Since(started).Truncate(time.Second).String() + " so far")
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
