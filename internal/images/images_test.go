package images

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeRunner struct {
	out   map[string]string
	err   map[string]error
	calls []string
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, cmd)
	for k, v := range f.err {
		if strings.Contains(cmd, k) {
			return "", v
		}
	}
	for k, v := range f.out {
		if strings.Contains(cmd, k) {
			return v, nil
		}
	}
	return "", nil
}

// kubectl routes the Loader's kubectl calls, which go through internal/k8s,
// into the same record as its docker and kind calls.
type kubectl struct{ r *fakeRunner }

func (k kubectl) Run(ctx context.Context, _ string, args ...string) (string, error) {
	return k.r.Run(ctx, "kubectl", args...)
}

func (f *fakeRunner) ran(s string) bool {
	for _, c := range f.calls {
		if strings.Contains(c, s) {
			return true
		}
	}
	return false
}

// The whole reason this package exists: a local image must carry a prefix
// Knative will not try to resolve against a registry.
func TestLocalise(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"myapp:v1", "dev.local/myapp:v1"},             // bare local name
		{"dev.local/myapp:v1", "dev.local/myapp:v1"},   // already local
		{"ko.local/myapp:v1", "ko.local/myapp:v1"},     // other accepted prefix
		{"kind.local/myapp:v1", "kind.local/myapp:v1"}, // other accepted prefix
		{"gcr.io/proj/app:v1", "gcr.io/proj/app:v1"},   // real registry, leave alone
		{"localhost:5000/app:v1", "localhost:5000/app:v1"},
		{"docker.io/library/nginx:1", "docker.io/library/nginx:1"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			if got := Localise(tt.in); got != tt.want {
				t.Errorf("Localise(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// Qualify reads a reference as Docker does, so a digest-pinned short name
// (the CI pipeline image, python@sha256:...) is pulled from Docker Hub
// rather than localised to a dev.local name nothing loaded.
func TestQualify(t *testing.T) {
	t.Parallel()
	const d = "sha256:0f9552bb28711333da16915ec146f5e6bb44a7fdac9ced15dc17c2e0206346dd"
	tests := []struct{ in, want string }{
		{"python@" + d, "docker.io/library/python@" + d},
		{"python:3-alpine", "docker.io/library/python:3-alpine"},
		{"python:3-alpine@" + d, "docker.io/library/python:3-alpine@" + d},
		{"bitnami/redis:7", "docker.io/bitnami/redis:7"},
		{"docker.io/library/python@" + d, "docker.io/library/python@" + d},
		{"dev.local/m:1", "dev.local/m:1"},
		{"kind.local/m:1", "kind.local/m:1"},
		{"us-docker.pkg.dev/p/r/serve:1", "us-docker.pkg.dev/p/r/serve:1"},
		{"localhost:5000/app@" + d, "localhost:5000/app@" + d},
		{"localhost/app:1", "localhost/app:1"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := Qualify(tt.in); got != tt.want {
			t.Errorf("Qualify(%q) = %q, want %q", tt.in, got, tt.want)
		}
		// The run adapter leaves a qualified reference to be pulled.
		if q := Qualify(tt.in); q != "" && !IsLocal(tt.in) && (IsLocal(Localise(q)) || PullPolicy(Localise(q)) != "IfNotPresent") {
			t.Errorf("Localise(Qualify(%q)) = %q, a dev.local image", tt.in, Localise(q))
		}
	}
}

// A locally loaded image must never be pulled: no registry can serve it.
func TestPullPolicy(t *testing.T) {
	t.Parallel()
	if got := PullPolicy("dev.local/app:v1"); got != "Never" {
		t.Errorf("PullPolicy(local) = %q, want Never", got)
	}
	if got := PullPolicy("gcr.io/p/app:v1"); got != "IfNotPresent" {
		t.Errorf("PullPolicy(remote) = %q, want IfNotPresent", got)
	}
}

func TestRequireTagged(t *testing.T) {
	t.Parallel()
	ok := []string{"app:v1", "dev.local/app:v1", "gcr.io/p/app:v1", "app@sha256:" + strings.Repeat("a", 64)}
	bad := []string{"app", "dev.local/app", "gcr.io/p/app"}
	for _, r := range ok {
		if err := RequireTagged(r); err != nil {
			t.Errorf("RequireTagged(%q) = %v, want nil", r, err)
		}
	}
	for _, r := range bad {
		if err := RequireTagged(r); err == nil {
			t.Errorf("RequireTagged(%q) = nil, want rejection of a mutable reference", r)
		}
	}
}

// A non-local reference must be refused before loading, since Knative would
// then try to resolve it against a registry that cannot serve it.
func TestLoadRejectsNonLocal(t *testing.T) {
	t.Parallel()
	l := &Loader{ClusterName: "cloudburrow-t", Runner: &fakeRunner{}}
	err := l.Load(context.Background(), "gcr.io/p/app:v1", "")
	if !errors.Is(err, ErrNotLocal) {
		t.Fatalf("Load() = %v, want ErrNotLocal", err)
	}
	if !strings.Contains(err.Error(), LocalPrefix) {
		t.Errorf("error should suggest the local prefix, got: %v", err)
	}
}

func TestLoadRejectsUntagged(t *testing.T) {
	t.Parallel()
	l := &Loader{ClusterName: "cloudburrow-t", Runner: &fakeRunner{}}
	if err := l.Load(context.Background(), "dev.local/app", ""); err == nil {
		t.Fatal("Load() = nil, want rejection of an untagged reference")
	}
}

// An architecture mismatch must be reported as itself, not surface later as an
// opaque ImagePullBackOff or a crash loop.
func TestLoadDetectsArchMismatch(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{out: map[string]string{
		"docker image inspect": "amd64\n",
		"kubectl":              "arm64",
	}}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r, Kube: kubectl{r}}
	err := l.Load(context.Background(), "dev.local/app:v1", "/tmp/kubeconfig")
	if !errors.Is(err, ErrArchMismatch) {
		t.Fatalf("Load() = %v, want ErrArchMismatch", err)
	}
	for _, want := range []string{"amd64", "arm64", "--platform"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q so the fix is obvious, got: %v", want, err)
		}
	}
	if r.ran("kind load") {
		t.Error("Load() loaded a mismatched image instead of refusing it")
	}
}

func TestLoadSucceeds(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{out: map[string]string{
		"docker image inspect": "arm64\n",
		"kubectl":              "arm64",
	}}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r, Kube: kubectl{r}}
	if err := l.Load(context.Background(), "dev.local/app:v1", "/tmp/kubeconfig"); err != nil {
		t.Fatalf("Load() = %v", err)
	}
	// The node architecture is read with the kubeconfig and nothing else,
	// as it was before it went through internal/k8s.
	if !r.ran("kubectl --kubeconfig /tmp/kubeconfig get nodes -o jsonpath={.items[0].status.nodeInfo.architecture}") {
		t.Errorf("expected the node architecture read, got: %v", r.calls)
	}
	if !r.ran("kind load docker-image dev.local/app:v1 --name cloudburrow-t") {
		t.Errorf("expected a kind load into the named cluster, got: %v", r.calls)
	}
}

// A missing local image is reported as missing rather than as a load failure.
func TestLoadReportsMissingImage(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{err: map[string]error{"docker image inspect": errors.New("No such image")}}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r}
	err := l.Load(context.Background(), "dev.local/app:v1", "")
	if !errors.Is(err, ErrNotPresent) {
		t.Fatalf("Load() = %v, want ErrNotPresent", err)
	}
}

// A deployed bare name (#3297) is tagged with the dev.local name the
// workload runs and loaded under it, after its checks.
func TestLoadAsTagsAndLoadsBareName3297(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{out: map[string]string{
		"docker image inspect": "arm64\n",
		"kubectl":              "arm64",
	}}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r, Kube: kubectl{r}}
	if err := l.LoadAs(context.Background(), "myapp:v1", "dev.local/myapp:v1", "/tmp/kubeconfig"); err != nil {
		t.Fatalf("LoadAs() = %v", err)
	}
	for _, want := range []string{
		"docker image inspect myapp:v1",
		"docker tag myapp:v1 dev.local/myapp:v1",
		"kind load docker-image dev.local/myapp:v1 --name cloudburrow-t",
	} {
		if !r.ran(want) {
			t.Errorf("expected %q, got: %v", want, r.calls)
		}
	}
}

// A reference that already carries a local prefix is loaded as it is.
func TestLoadAsLocalReference3297(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{out: map[string]string{"docker image inspect": "amd64\n", "kubectl": "amd64"}}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r, Kube: kubectl{r}}
	if err := l.LoadAs(context.Background(), "dev.local/app:v1", "dev.local/app:v1", "/tmp/kubeconfig"); err != nil {
		t.Fatalf("LoadAs() = %v", err)
	}
	if r.ran("docker tag") {
		t.Errorf("LoadAs() retagged a local reference: %v", r.calls)
	}
	if !r.ran("kind load docker-image dev.local/app:v1 --name cloudburrow-t") {
		t.Errorf("expected a kind load, got: %v", r.calls)
	}
}

// A wrong-architecture image is refused before it is tagged or loaded,
// with the --platform fix.
func TestLoadAsArchMismatch3297(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{out: map[string]string{"docker image inspect": "amd64\n", "kubectl": "arm64"}}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r, Kube: kubectl{r}}
	err := l.LoadAs(context.Background(), "myapp:v1", "dev.local/myapp:v1", "/tmp/kubeconfig")
	if !errors.Is(err, ErrArchMismatch) {
		t.Fatalf("LoadAs() = %v, want ErrArchMismatch", err)
	}
	if !strings.Contains(err.Error(), "--platform linux/arm64") {
		t.Errorf("error should give the --platform fix, got: %v", err)
	}
	if r.ran("docker tag") || r.ran("kind load") {
		t.Errorf("LoadAs() tagged or loaded a mismatched image: %v", r.calls)
	}
}

// An image the host lacks, and the nodes lack too, is reported missing.
func TestLoadAsMissing3297(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{
		out: map[string]string{"kind get nodes": "cloudburrow-t-control-plane\n"},
		err: map[string]error{"docker image inspect": errors.New("No such image"), "crictl inspecti": errors.New("not found")},
	}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r}
	err := l.LoadAs(context.Background(), "myapp:v1", "dev.local/myapp:v1", "")
	if !errors.Is(err, ErrNotPresent) {
		t.Fatalf("LoadAs() = %v, want ErrNotPresent", err)
	}
	if r.ran("kind load") || r.ran("docker tag") {
		t.Errorf("LoadAs() loaded a missing image: %v", r.calls)
	}
}

// An image every node already has under the workload's name is used as
// it is, though the host no longer has it.
func TestLoadAsAlreadyOnNodes3297(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{
		out: map[string]string{"kind get nodes": "cloudburrow-t-control-plane\n"},
		err: map[string]error{"docker image inspect": errors.New("No such image")},
	}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r}
	if err := l.LoadAs(context.Background(), "myapp:v1", "dev.local/myapp:v1", ""); err != nil {
		t.Fatalf("LoadAs() = %v", err)
	}
	if !r.ran("docker exec cloudburrow-t-control-plane crictl inspecti -q dev.local/myapp:v1") {
		t.Errorf("expected the node checked, got: %v", r.calls)
	}
	if r.ran("kind load") {
		t.Errorf("LoadAs() loaded an image the nodes have: %v", r.calls)
	}
}

// An untagged reference is refused before anything runs.
func TestLoadAsUntagged3297(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{}
	l := &Loader{ClusterName: "cloudburrow-t", Runner: r}
	if err := l.LoadAs(context.Background(), "myapp", "dev.local/myapp", ""); err == nil {
		t.Fatal("LoadAs() accepted an untagged reference")
	}
	if len(r.calls) != 0 {
		t.Errorf("LoadAs() ran commands for an untagged reference: %v", r.calls)
	}
}
