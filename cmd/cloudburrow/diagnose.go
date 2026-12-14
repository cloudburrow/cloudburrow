package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/doctor"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/version"
)

// `cloudburrow diagnose` (#293): one command that collects what a bug report
// needs into a bundle, and nothing a bug report must not contain.
//
// What it leaves out it never reads: the kubeconfig's contents, Kubernetes
// Secrets (so Cloud KMS key material, which lives in them), the ADC
// fixture's key file and Secret Manager payloads are not
// opened at all, so nothing depends on scrubbing them. What it does collect
// passes through the console's credential redaction, and pod specs have
// their env values removed, since an application may put a credential there
// literally. manifest.json lists every file, and every step that failed or
// was skipped, with the reason.

type diagnoseStep struct {
	File   string `json:"file,omitempty"`
	Step   string `json:"step"`
	Status string `json:"status"` // ok, failed, skipped
	Reason string `json:"reason,omitempty"`
}

type diagnoseManifest struct {
	Format    string         `json:"format"`
	Version   int            `json:"version"`
	Producer  string         `json:"producer"`
	Instance  string         `json:"instance"`
	Created   time.Time      `json:"created"`
	ClusterUp bool           `json:"cluster_up"`
	Running   bool           `json:"instance_running"`
	Steps     []diagnoseStep `json:"steps"`
	// Excluded names what is never collected, so a reader of the bundle
	// knows its absence is deliberate.
	Excluded []string `json:"excluded"`
}

type bundle struct {
	files map[string][]byte
	order []string
	m     diagnoseManifest
}

func (b *bundle) add(step, file string, data []byte) {
	b.files[file] = []byte(console.Redact(string(data)))
	b.order = append(b.order, file)
	b.m.Steps = append(b.m.Steps, diagnoseStep{File: file, Step: step, Status: "ok"})
}

func (b *bundle) fail(step string, err error) {
	b.m.Steps = append(b.m.Steps, diagnoseStep{Step: step, Status: "failed", Reason: console.Redact(err.Error())})
}

func (b *bundle) skip(step, reason string) {
	b.m.Steps = append(b.m.Steps, diagnoseStep{Step: step, Status: "skipped", Reason: reason})
}

func runDiagnose(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	out, _, rest, err := splitFlag(args, "o", false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return errUsage
	}
	// -offline leaves out the doctor's reachability probes of the
	// registries and GitHub (each row then reads "unknown: not probed"):
	// the bundle of a machine with no route out, and the compat harness's,
	// whose cage round compat.test counts any connection off the machine
	// (#2389; PR #2456's storage 5/13 part).
	offline, rest, err := offlineFlag(rest)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return errUsage
	}
	cfg, err := config.Load(config.Options{Args: rest, Output: stderr})
	if err != nil {
		return err
	}
	if out == "" {
		out = diagnoseFileName(cfg, time.Now())
	}
	b := collectDiagnostics(ctx, cfg, newKubectl(cfg.KubeconfigPath()), tokenFileAdmin(cfg), offline)
	if err := b.write(out); err != nil {
		return err
	}
	failed := 0
	for _, s := range b.m.Steps {
		if s.Status != "ok" {
			failed++
		}
	}
	fmt.Fprintf(stdout, "wrote %s: %d files, %d steps failed or skipped (listed in manifest.json)\n", out, len(b.order), failed)
	if !b.m.ClusterUp {
		fmt.Fprintf(stdout, "  the cluster is not running, so the bundle has configuration and doctor output only\n")
	}
	return nil
}

// diagnoseFileName is the bundle's default name, which the console's
// download (#802) uses too.
func diagnoseFileName(cfg config.Config, now time.Time) string {
	return fmt.Sprintf("cloudburrow-diagnose-%s-%s.tar.gz", cfg.Name, now.UTC().Format("20060102T150405Z"))
}

// diagnoseExcluded names what a bundle never collects. manifest.json lists
// it, and so does the console's Connect page (#802).
var diagnoseExcluded = []string{
	"kubeconfig contents", "Kubernetes Secrets", "the ADC fixture's private key",
	"Secret Manager payloads", "Cloud KMS key material", "environment variable values in pod specs",
}

// adminGetter reads one /admin path for the bundle from the control server
// at control, with the admin token its caller holds: `diagnose` reads it
// from the token file, the console's download sends the page's (#802). The
// body is returned whatever its status, as the bundle records it.
type adminGetter func(ctx context.Context, control, path string) ([]byte, error)

// tokenFileAdmin is `diagnose`'s adminGetter: over HTTP, with the token from
// the instance's token file, which is never itself in the bundle: the bundle
// is what a user attaches to a bug report.
func tokenFileAdmin(cfg config.Config) adminGetter {
	return func(ctx context.Context, control, path string) ([]byte, error) {
		req, err := adminRequest(cfg, http.MethodGet, "http://"+control+path, nil)
		if err != nil {
			return nil, err
		}
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req.WithContext(ctx))
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	}
}

// diagnoseDoctorEnv and diagnoseRunner are how collectDiagnostics reads
// this machine (its Docker, its tools, the registries it reaches): the real
// ones, which unit tests replace with fakes (#2397).
var (
	diagnoseDoctorEnv                 = doctor.RealEnv
	diagnoseRunner    prefetch.Runner = prefetch.ExecRunner{}
)

func collectDiagnostics(ctx context.Context, cfg config.Config, k *kubectl, admin adminGetter, offline bool) *bundle {
	b := &bundle{files: map[string][]byte{}, m: diagnoseManifest{
		Format: "cloudburrow-diagnose", Version: 1, Producer: version.Get().String(),
		Instance: cfg.Name, Created: time.Now().UTC(),
		Excluded: append([]string(nil), diagnoseExcluded...),
	}}
	b.add("version", "version.txt", []byte(version.Get().String()+"\n"))
	if c, err := json.MarshalIndent(cfg, "", "  "); err == nil {
		b.add("configuration", "config.json", c)
	} else {
		b.fail("configuration", err)
	}
	var doc bytes.Buffer
	env := diagnoseDoctorEnv()
	if offline {
		env.Reach = nil
	}
	report := doctor.Run(ctx, env, doctorOptions(cfg))
	arch := daemonArch(ctx, diagnoseRunner)
	report.Results = append(report.Results, storageEmbedResult(cfg, arch), bigQueryEmbedResult(cfg, arch), spannerEmbedResult(cfg, arch), ephemeralPortsResult(cfg))
	report.Write(&doc)
	b.add("doctor", "doctor.txt", doc.Bytes())

	info, running := running(cfg)
	b.m.Running = running
	if running {
		if raw, err := json.MarshalIndent(info, "", "  "); err == nil {
			b.add("runtime file", "runtime.json", raw)
		}
		c := &http.Client{Timeout: 10 * time.Second}
		for _, g := range []struct{ step, file, path string }{
			{"readiness", "readyz.json", "/readyz"},
			{"recent admin events", "admin-events.json", "/admin/events?limit=1000"},
		} {
			var raw []byte
			var err error
			if strings.HasPrefix(g.path, "/admin/") {
				raw, err = admin(ctx, info.Control, g.path)
			} else {
				var resp *http.Response
				if resp, err = c.Get("http://" + info.Control + g.path); err == nil {
					raw, _ = io.ReadAll(io.LimitReader(resp.Body, 8<<20))
					_ = resp.Body.Close()
				}
			}
			if err != nil {
				b.fail(g.step, err)
				continue
			}
			b.add(g.step, g.file, raw)
			if g.file == "readyz.json" {
				b.add("port-forward supervisor state", "forwarders.json", forwarderState(raw))
			}
		}
		r, _ := buildStatusReport(cfg, liveStatus(cfg), "unknown", "")
		// The stamp is read here too, so status.json says what the cluster
		// is built from as `status --format json` does (#601).
		if stamp, err := cluster.ReadStamp(ctx, diagnoseKubectl(k)); err == nil {
			r.Cluster.Versions = stampVersions(stamp)
		}
		if raw, err := json.MarshalIndent(r, "", "  "); err == nil {
			b.add("status", "status.json", raw)
		}
	} else {
		for _, step := range []string{"runtime file", "readiness", "port-forward supervisor state", "recent admin events", "status"} {
			b.skip(step, "no `up` is running for this instance")
		}
	}

	if err := instanceRunning(ctx, cfg, k); err != nil {
		b.m.ClusterUp = false
		for _, step := range []string{"pods", "events", "knative services", "logs"} {
			b.skip(step, "the cluster is down: "+err.Error())
		}
	} else {
		b.m.ClusterUp = true
		var pods []byte
		for _, q := range []struct{ step, file, ns, kind string }{
			{"pods", "kubernetes/pods.json", cfg.Cluster.Namespace, "pods"},
			{"events", "kubernetes/events.json", cfg.Cluster.Namespace, "events"},
			{"knative services", "kubernetes/ksvc.json", "", "ksvc"},
		} {
			raw, err := k.run(ctx, diagnoseGetArgs(q.ns, q.kind, cfg.Name)...)
			if err != nil {
				b.fail(q.step, err)
				continue
			}
			if q.kind == "pods" {
				pods = raw
			}
			b.add(q.step, q.file, withoutEnvValues(raw))
		}
		// Which CLI, node image and Knative the cluster was built with, and
		// what this CLI pins (#601): a version drift is one of the first
		// things a bug report needs ruled out.
		if stamp, err := cluster.ReadStamp(ctx, diagnoseKubectl(k)); err != nil {
			b.fail("cluster versions", err)
		} else {
			v := struct {
				Stamped *statusVersions `json:"stamped"`
				Pinned  statusPinned    `json:"pinned"`
			}{stampVersions(stamp), statusPinned{NodeImage: cfg.Cluster.NodeImage, Knative: components.KnativeVersion}}
			if raw, err := json.MarshalIndent(v, "", "  "); err == nil {
				b.add("cluster versions", "kubernetes/versions.json", raw)
			}
		}
		var logs bytes.Buffer
		if err := streamLogs(ctx, cfg, logsOptions{tail: 200, format: "text"}, k, &logs); err != nil {
			b.fail("logs", err)
		} else {
			b.add("logs", "logs.txt", logs.Bytes())
		}
		b.addSerialConsoles(ctx, cfg, k)
		b.addPreviousLogs(ctx, cfg, k, pods)
	}
	return b
}

// addPreviousLogs adds the log of the previous run of every container that
// restarted (#2959): logs.txt has only the restarted container's lines, so
// a crash's last output (a CHECK failure, a panic, the reason a process
// exited) is lost without it. pods is the `get pods -o json` the bundle
// already holds. A VM's guest console is addSerialConsoles'.
func (b *bundle) addPreviousLogs(ctx context.Context, cfg config.Config, k *kubectl, pods []byte) {
	if pods == nil {
		return
	}
	restarted, err := restartedContainers(pods)
	if err != nil {
		b.fail("previous container logs", err)
		return
	}
	for _, c := range restarted {
		args, file := diagnosePreviousArgs(cfg.Cluster.Namespace, c.pod, c.container)
		step := "previous container log " + c.pod + "/" + c.container
		out, err := k.run(ctx, args...)
		if err != nil {
			b.fail(step, err)
			continue
		}
		b.add(step, file, []byte(ansiRE.ReplaceAllString(string(out), "")))
	}
}

// restartedContainer is a container that has restarted, in its pod.
type restartedContainer struct {
	pod, container string
}

// restartedContainers are the containers, init containers included, whose
// restartCount is above 0 in pods (a `kubectl get pods -o json`), in the
// list's order; a VM pod's vm container is left to addSerialConsoles.
func restartedContainers(pods []byte) ([]restartedContainer, error) {
	type status struct {
		Name         string `json:"name"`
		RestartCount int    `json:"restartCount"`
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Init       []status `json:"initContainerStatuses"`
				Containers []status `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(pods, &list); err != nil {
		return nil, fmt.Errorf("reading the pods: %w", err)
	}
	var out []restartedContainer
	for _, p := range list.Items {
		_, vm := p.Metadata.Labels["cloudburrow.dev/vm"]
		for _, c := range append(append([]status(nil), p.Status.Init...), p.Status.Containers...) {
			if c.RestartCount > 0 && !(vm && c.Name == "vm") {
				out = append(out, restartedContainer{p.Metadata.Name, c.Name})
			}
		}
	}
	return out, nil
}

// diagnosePreviousArgs is the kubectl logs of one container's previous
// run, its last 2000 lines, and the bundle file it goes in.
func diagnosePreviousArgs(ns, pod, container string) ([]string, string) {
	return []string{"logs", pod, "-n", ns, "-c", container, "--previous", "--tail", "2000"},
		"kubernetes/previous/" + pod + "." + container + ".txt"
}

// addSerialConsoles adds each Compute Engine VM's serial console, the
// guest's boot (#2250): what logs.txt's 200 lines across every workload
// leave out. A guest that restarted has its previous console too.
func (b *bundle) addSerialConsoles(ctx context.Context, cfg config.Config, k *kubectl) {
	raw, err := k.run(ctx, "get", "pods", "-n", cfg.Cluster.Namespace, "-l", "cloudburrow.dev/vm",
		"-o", `jsonpath={range .items[*]}{.metadata.name} {.status.containerStatuses[?(@.name=="vm")].restartCount}{"\n"}{end}`)
	if err != nil {
		b.fail("VM serial consoles", err)
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		for _, prev := range []bool{false, true} {
			if prev && (len(f) < 2 || f[1] == "0") {
				continue
			}
			args, file := diagnoseSerialArgs(cfg.Cluster.Namespace, f[0], prev)
			out, err := k.run(ctx, args...)
			if err != nil {
				b.fail("VM serial console "+f[0], err)
				continue
			}
			b.add("VM serial console "+f[0], file, []byte(console.Redact(ansiRE.ReplaceAllString(string(out), ""))))
		}
	}
}

// diagnoseSerialArgs is the kubectl logs of one VM pod's guest console,
// its last 2000 lines, and the bundle file it goes in.
func diagnoseSerialArgs(ns, pod string, previous bool) ([]string, string) {
	args := []string{"logs", pod, "-n", ns, "-c", "vm", "--tail", "2000"}
	file := "kubernetes/serial/" + pod + ".txt"
	if previous {
		args = append(args, "--previous")
		file = "kubernetes/serial/" + pod + ".previous.txt"
	}
	return args, file
}

// forwarderState picks the port-forwards' readiness out of /readyz, which is
// what the supervisor exposes outside the process.
func forwarderState(readyz []byte) []byte {
	var r readiness
	_ = json.Unmarshal(readyz, &r)
	out := map[string]bool{}
	for name, ok := range r.Components {
		if strings.HasPrefix(name, "forward:") {
			out[strings.TrimPrefix(name, "forward:")] = ok
		}
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return b
}

// withoutEnvValues removes every value from pod env lists. A container's
// environment is where an application puts a credential when it has nowhere
// better; its names say what was configured, which is what a bug needs.
func withoutEnvValues(raw []byte) []byte {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return []byte("unparseable output withheld: it may contain environment values\n")
	}
	var walk func(v any, inEnv bool)
	walk = func(v any, inEnv bool) {
		switch t := v.(type) {
		case map[string]any:
			if inEnv {
				if _, ok := t["value"]; ok {
					t["value"] = "[REDACTED]"
				}
			}
			for k, c := range t {
				walk(c, k == "env")
			}
		case []any:
			for _, c := range t {
				walk(c, inEnv)
			}
		}
	}
	walk(doc, false)
	b, _ := json.MarshalIndent(doc, "", "  ")
	return b
}

// diagnoseKubectl adapts the bundle's kubectl, which reads only this
// instance's cluster, to the stamp reader.
func diagnoseKubectl(k *kubectl) cluster.Kubectl {
	return func(ctx context.Context, args ...string) (string, error) {
		out, err := k.run(ctx, args...)
		return string(out), err
	}
}

func (b *bundle) write(path string) error {
	tmp, err := os.CreateTemp(dirOf(path), ".cloudburrow-diagnose-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_ = tmp.Chmod(0o600)
	if err := b.writeTo(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// writeTo writes the bundle, a gzipped tar with manifest.json first, to w:
// the file `diagnose` writes, and the console's download (#802).
func (b *bundle) writeTo(w io.Writer) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	add := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: b.m.Created}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	m, _ := json.MarshalIndent(b.m, "", "  ")
	if err := add("manifest.json", m); err != nil {
		return err
	}
	for _, name := range b.order {
		if err := add(name, b.files[name]); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func dirOf(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[:i+1]
	}
	return "."
}

// diagnoseGetArgs is the kubectl get of one diagnose step: in ns, or across
// every namespace for this instance's labelled objects. The flags follow the
// verb, since kubectl reads a leading -A as the start of a plugin's name and
// refuses ("flags cannot be placed before plugin name"), which failed the
// knative services step on every run (#1583).
func diagnoseGetArgs(ns, kind, instance string) []string {
	args := []string{"get", kind, "-o", "json"}
	if ns != "" {
		return append(args, "-n", ns)
	}
	return append(args, "-A", "-l", "cloudburrow.dev/instance="+instance)
}
