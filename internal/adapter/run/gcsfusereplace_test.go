package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	"sigs.k8s.io/yaml"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// fuseKube is a kubectl over the namespace's pods: it reads, deletes and
// applies them, and reports every pod's bucket mounted. calls is what the
// adapter did, in order, with the node's unmounts.
type fuseKube struct {
	mu        sync.Mutex
	pods      map[string]map[string]any
	workloads map[string]map[string]any
	// objects are the deployed workloads, by resource, and services the
	// metadata server's alias Services, by name.
	objects  map[string][]map[string]any
	services map[string]map[string]any
	calls    []string
	// failList is a resource whose list fails.
	failList string
	// down is how many lists of the mounters fail as a kind node's API
	// server does while it starts again.
	down int
	// away makes the API server go away at the awayAt'th kubectl call, for
	// three calls (awayLeft counts them down); with lost, the first of them
	// does its work and only its answer is lost.
	awayAt, awayLeft, n int
	lost                bool
}

// errsAway are what kubectl printed in Upgrade runs 52018300185 and
// 52022897184, as the API server went down and came up.
var errsAway = []error{
	errors.New(`error when retrieving current configuration of: from server for: "STDIN": Get "https://127.0.0.1:29400/api/v1/namespaces/default/pods/p": EOF`),
	errors.New(`error: error validating "STDIN": error validating data: failed to download openapi: unknown; if you choose to ignore these errors, turn validation off with --validate=false`),
	errors.New(`Error from server (Forbidden): persistentvolumeclaims is forbidden: User "kubernetes-admin" cannot list resource "persistentvolumeclaims" in API group "" in the namespace "default"`),
}

func (f *fuseKube) Run(_ context.Context, stdin string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n++; f.awayAt != 0 && f.n == f.awayAt {
		f.awayLeft = len(errsAway)
	}
	if f.awayLeft > 0 {
		f.awayLeft--
		if f.lost && f.n == f.awayAt {
			_, _ = f.answer(stdin, args)
		}
		return "", errsAway[len(errsAway)-1-f.awayLeft]
	}
	return f.answer(stdin, args)
}

func (f *fuseKube) answer(stdin string, args []string) (string, error) {
	args = args[4:] // --kubeconfig k -n ns
	switch {
	case args[0] == "get" && args[1] == "service":
		o, ok := f.services[args[2]]
		if !ok {
			return "", errors.New("Error from server (NotFound): services \"" + args[2] + "\" not found")
		}
		b, err := json.Marshal(o)
		return string(b), err
	case args[0] == "get" && args[1] != resPod:
		if args[1] == f.failList {
			return "", errors.New("the server is currently unable to handle the request")
		}
		items := []any{}
		for _, o := range f.objects[args[1]] {
			items = append(items, o)
		}
		b, err := json.Marshal(map[string]any{"items": items})
		return string(b), err
	case args[0] == "get" && args[1] == resPod && (args[2] == "-l" || args[2] == "-o"):
		if args[2] == "-l" && f.down > 0 {
			f.down--
			return "", errors.New("The connection to the server 127.0.0.1:27432 was refused - did you specify the right host or port?")
		}
		items := []any{}
		for _, p := range f.pods {
			items = append(items, p)
		}
		if args[2] == "-o" {
			for _, p := range f.workloads {
				items = append(items, p)
			}
		}
		b, err := json.Marshal(map[string]any{"items": items})
		return string(b), err
	case args[0] == "get" && args[1] == resPod:
		p, ok := f.pods[args[2]]
		if !ok {
			return "", nil
		}
		b, err := json.Marshal(p)
		return string(b), err
	case args[0] == "delete":
		if _, ok := f.workloads[args[2]]; ok {
			f.calls = append(f.calls, "restart "+args[2])
			return "", nil
		}
		f.calls = append(f.calls, "delete "+args[2])
		delete(f.pods, args[2])
		return "", nil
	case args[0] == "apply":
		for _, doc := range strings.Split(stdin, "\n---\n") {
			var obj map[string]any
			if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
				return "", err
			}
			if obj["kind"] != "Pod" {
				continue
			}
			name := obj["metadata"].(map[string]any)["name"].(string)
			if cur, ok := f.pods[name]; ok && reflect.DeepEqual(cur, obj) {
				continue // unchanged
			} else if ok {
				return "", errors.New(`The Pod "` + name + `" is invalid: spec: Forbidden: pod updates may not change fields`)
			}
			f.calls = append(f.calls, "apply "+name)
			f.pods[name] = obj
		}
		return "", nil
	case args[0] == "logs":
		return "successfully mounted", nil
	}
	return "", errors.New("unexpected kubectl " + strings.Join(args, " "))
}

func (f *fuseKube) unmount(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "unmount "+path)
	return nil
}

func (f *fuseKube) pod(t *testing.T, name string) *gcsFuseState {
	t.Helper()
	b, err := json.Marshal(f.pods[name])
	if err != nil {
		t.Fatal(err)
	}
	var p gcsFuseState
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func fuseServer(f *fuseKube, relay *TraceRelayConfig) *Server {
	s := NewServer(&Knative{Kube: k8s.NewWith(f, "k", "", "cloudburrow-run")}, "inst", time.Second)
	if relay != nil {
		s = s.WithTraceRelay(func() *TraceRelayConfig { return relay })
	}
	return s.WithNodeUnmount(f.unmount)
}

var testRelay = &TraceRelayConfig{IP: "10.96.0.42", Names: []string{"cloudtrace.googleapis.com", "telemetry.googleapis.com"},
	CAPEM: []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")}

// olderMounter is a gcsfuse pod as CloudBurrow made it before #2620: no
// spec version, no trace flags, so gcsfuse's exporter is Google's Cloud
// Trace's.
func olderMounter(g *runpb.GCSVolumeSource) map[string]any {
	name := gcsMountName("proj-a", "", g)
	opts, _ := gcsFuseArgs(g)
	args := append([]any{"--foreground", "--anonymous-access", "--custom-endpoint=http://s:1/storage/v1/",
		"--implicit-dirs", "-o", "allow_other"}, toAny(opts)...)
	args = append(args, g.GetBucket(), "/mnt/gcsfuse/"+name)
	return map[string]any{
		"metadata": map[string]any{"name": name,
			"labels":      map[string]any{labelOwned: "true", labelInstance: "inst", labelGCSFuse: name},
			"annotations": map[string]any{"cloudburrow.dev/gcs-bucket": g.GetBucket()}},
		"spec": map[string]any{"containers": []any{map[string]any{"name": "gcsfuse", "args": args,
			"env": []any{map[string]any{"name": "STORAGE_EMULATOR_HOST", "value": "http://s:1"}}}}},
	}
}

// workloadPod is a workload's pod with one volume; owned, a controller
// starts it again.
func workloadPod(name string, owned bool, vol map[string]any) map[string]any {
	vol["name"] = "v"
	md := map[string]any{"name": name}
	if owned {
		md["ownerReferences"] = []any{map[string]any{"kind": "ReplicaSet", "controller": true}}
	}
	return map[string]any{"metadata": md, "spec": map[string]any{"volumes": []any{vol}}}
}

func toAny(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// An instance started by a version with the relay replaces the mounter an
// older version made (whose gcsfuse would dial Google's Cloud Trace): the
// pod is deleted, the node's dead mount unmounted and the current spec
// applied under the same name, its mount (bucket, read-only, options) as
// it was, its exporter the relay's (#2620). A second start replaces
// nothing.
func TestAnOlderVersionsMounterIsReplacedAtStart(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data", ReadOnly: true, MountOptions: []string{"trace-sampling-ratio=1,implicit-dirs"}}
	name := gcsMountName("proj-a", "", g)
	f := &fuseKube{pods: map[string]map[string]any{name: olderMounter(g)}, workloads: map[string]map[string]any{
		"pool-1":    workloadPod("pool-1", true, map[string]any{"hostPath": map[string]any{"path": GCSFuseHostRoot + "/" + name}}),
		"rev-1":     workloadPod("rev-1", true, map[string]any{"persistentVolumeClaim": map[string]any{"claimName": name}}),
		"bare":      workloadPod("bare", false, map[string]any{"hostPath": map[string]any{"path": GCSFuseHostRoot + "/" + name}}),
		"elsewhere": workloadPod("elsewhere", true, map[string]any{"hostPath": map[string]any{"path": GCSFuseHostRoot + "/run-gcsfuse-other"}}),
	}}
	s := fuseServer(f, testRelay)
	n, err := s.RefreshGCSFuse(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("RefreshGCSFuse = %d, %v; want 1 pod replaced", n, err)
	}
	restarts := f.calls[3:]
	sort.Strings(restarts)
	want := []string{"delete " + name, "unmount " + GCSFuseHostRoot + "/" + name, "apply " + name, "restart pool-1", "restart rev-1"}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %q; want %q", f.calls, want)
	}
	p := f.pod(t, name)
	if p.stale(testRelay) {
		t.Errorf("the replacement is stale: %+v", p.Metadata)
	}
	args, endpoint := p.gcsfuse()
	got := strings.Join(args, " ")
	if endpoint != "http://s:1" || !strings.Contains(got, "-o ro --trace-sampling-ratio=1 --implicit-dirs data /mnt/gcsfuse/"+name) {
		t.Errorf("the replacement's gcsfuse = %s (%s); want the mount as it was", got, endpoint)
	}
	if strings.Contains(got, "trace-exporters") {
		t.Errorf("the replacement names an exporter with the relay: %s", got)
	}
	raw, _ := json.Marshal(f.pods[name])
	for _, want := range []string{`"hostAliases":[{"hostnames":["cloudtrace.googleapis.com","telemetry.googleapis.com"],"ip":"10.96.0.42"}]`,
		`"SSL_CERT_FILE"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the replacement lacks %s: %s", want, raw)
		}
	}
	f.calls = nil
	if n, err := fuseServer(f, testRelay).RefreshGCSFuse(context.Background()); err != nil || n != 0 || len(f.calls) != 0 {
		t.Errorf("a second start = %d, %v, %q; want nothing replaced", n, err, f.calls)
	}
}

// Writing a workload that mounts the bucket replaces an older mounter too,
// and keeps a current one made for another project's workload. Without the
// relay a stale pod's replacement exports to stdout, whatever the options
// say; once the relay is there, that pod is replaced by the relay's.
func TestWritingAWorkloadReplacesAnOlderMounter(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{"trace-exporters=gcpexporter"}}
	name := gcsMountName("proj-a", "", g)
	f := &fuseKube{pods: map[string]map[string]any{name: olderMounter(g)}}
	ensure := func(s *Server, project string, relay *TraceRelayConfig) {
		t.Helper()
		m, err := gcsFusePod("cloudburrow-run", "inst", "http://s:1", project, "", g, relay)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ensureGCSFusePod(context.Background(), gcsMountName(project, "", g), m, relay); err != nil {
			t.Fatal(err)
		}
	}
	ensure(fuseServer(f, nil), "proj-a", nil)
	args, _ := f.pod(t, name).gcsfuse()
	if got := strings.Join(args, " "); strings.Contains(got, "gcpexporter") || !strings.Contains(got, "--trace-exporters=stdout data") {
		t.Errorf("without the relay the replacement's gcsfuse = %s; want stdout's exporter alone", got)
	}
	ensure(fuseServer(f, testRelay), "proj-a", testRelay)
	p := f.pod(t, name)
	args, _ = p.gcsfuse()
	if got := strings.Join(args, " "); !strings.Contains(got, "--trace-project-id=proj-a --trace-exporters=gcpexporter data") ||
		p.Metadata.Annotations[annTraceRelay] != testRelay.IP {
		t.Errorf("with the relay the replacement's gcsfuse = %s; want the relay's, in proj-a", got)
	}
	want := []string{"delete " + name, "unmount " + GCSFuseHostRoot + "/" + name, "apply " + name,
		"delete " + name, "unmount " + GCSFuseHostRoot + "/" + name, "apply " + name}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %q; want %q", f.calls, want)
	}
	f.calls = nil
	ensure(fuseServer(f, testRelay), "proj-a", testRelay)
	if len(f.calls) != 0 {
		t.Errorf("the project's next workload replaced its current mounter: %q", f.calls)
	}
	// Another project's workload gets a mounter of its own, its spans in
	// its own project, and leaves the first one's as it is (#2677).
	other := gcsMountName("proj-b", "", g)
	ensure(fuseServer(f, testRelay), "proj-b", testRelay)
	if want := []string{"unmount " + GCSFuseHostRoot + "/" + other, "apply " + other}; other == name || !reflect.DeepEqual(f.calls, want) {
		t.Errorf("another project's workload: calls = %q; want %q", f.calls, want)
	}
	if args, _ := f.pod(t, other).gcsfuse(); !strings.Contains(strings.Join(args, " "), "--trace-project-id=proj-b ") {
		t.Errorf("proj-b's mounter's gcsfuse = %q; want its spans in proj-b", args)
	}
	if args, _ := f.pod(t, name).gcsfuse(); !strings.Contains(strings.Join(args, " "), "--trace-project-id=proj-a ") {
		t.Errorf("proj-a's mounter's gcsfuse = %q after proj-b's; want it still in proj-a", args)
	}
	// Where no pod is, a dead mount an earlier one left goes first.
	f.calls = nil
	delete(f.pods, name)
	ensure(fuseServer(f, testRelay), "proj-a", testRelay)
	if want := []string{"unmount " + GCSFuseHostRoot + "/" + name, "apply " + name}; !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %q; want %q", f.calls, want)
	}
}

// A current pod's mount reads back as the options it was rendered from,
// whichever exporter it has.
func TestAMountersMountReadsBack(t *testing.T) {
	t.Parallel()
	for _, opts := range [][]string{nil, {"trace-sampling-ratio=1", "ro"}, {"trace-project-id=other"}} {
		for _, relay := range []*TraceRelayConfig{nil, testRelay} {
			g := &runpb.GCSVolumeSource{Bucket: "b", MountOptions: opts}
			m, err := gcsFusePod("ns", "inst", "http://s:1", "proj-a", "", g, relay)
			if err != nil {
				t.Fatal(err)
			}
			f := &fuseKube{pods: map[string]map[string]any{}}
			if _, err := f.Run(context.Background(), m, "--kubeconfig", "k", "-n", "ns", "apply", "-f", "-"); err != nil {
				t.Fatal(err)
			}
			bucket, got, _, ok := f.pod(t, gcsMountName("proj-a", "", g)).mount()
			want, _ := gcsFuseArgs(g)
			if relay == nil {
				want = slicesWithout(want, "--trace-exporters")
			}
			if !ok || bucket != "b" || strings.Join(got, " ") != strings.Join(want, " ") {
				t.Errorf("options %q, relay %v: mount() = %q, %q, %v; want %q", opts, relay != nil, bucket, got, ok, want)
			}
		}
	}
}

func slicesWithout(s []string, prefix string) []string {
	var out []string
	for _, v := range s {
		if !strings.HasPrefix(v, prefix) {
			out = append(out, v)
		}
	}
	return out
}

// An older pod whose mount cannot be read back is removed, never left
// running, and nothing is applied in its place.
func TestAnUnreadableOlderMounterIsRemoved(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data"}
	name := gcsMountName("proj-a", "", g)
	old := olderMounter(g)
	old["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["args"] = []any{"data", "/mnt/gcsfuse/" + name}
	f := &fuseKube{pods: map[string]map[string]any{name: old}}
	if n, err := fuseServer(f, testRelay).RefreshGCSFuse(context.Background()); err != nil || n != 0 {
		t.Fatalf("RefreshGCSFuse = %d, %v", n, err)
	}
	if want := []string{"delete " + name, "unmount " + GCSFuseHostRoot + "/" + name}; !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %q; want %q", f.calls, want)
	}
}

// lateRelay is Cloud Trace's relay published only after the adapter asked
// for it after times times, as when Cloud Trace starts after it.
type lateRelay struct {
	mu    sync.Mutex
	asked int
	after int
}

func (l *lateRelay) get() *TraceRelayConfig {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked++
	if l.asked <= l.after {
		return nil
	}
	return testRelay
}

// At start Cloud Trace's relay may not be published yet: an older mounter
// is stopped at once (its gcsfuse may be dialing Google), and its one
// replacement applied once the relay is published, exporting to it from
// its start. A mounter an earlier start made without the relay (stdout's
// exporter) is replaced by the relay's then too, while it runs on (#2620).
func TestAtStartAnOlderMounterIsReplacedOnceWithTheRelay(t *testing.T) {
	t.Parallel()
	old := &runpb.GCSVolumeSource{Bucket: "old", MountOptions: []string{"trace-sampling-ratio=1"}}
	stdout := &runpb.GCSVolumeSource{Bucket: "stdout"}
	m, err := gcsFusePod("cloudburrow-run", "inst", "http://s:1", "proj-a", "", stdout, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fuseKube{pods: map[string]map[string]any{gcsMountName("proj-a", "", old): olderMounter(old)}}
	if _, err := f.Run(context.Background(), m, "--kubeconfig", "k", "-n", "ns", "apply", "-f", "-"); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	late := &lateRelay{after: 3}
	s := NewServer(&Knative{Kube: k8s.NewWith(f, "k", "", "cloudburrow-run")}, "inst", time.Second).
		WithTraceRelay(late.get).WithNodeUnmount(f.unmount)
	n, err := s.RefreshGCSFuse(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("RefreshGCSFuse = %d, %v; want both mounters replaced", n, err)
	}
	o, so := gcsMountName("proj-a", "", old), gcsMountName("proj-a", "", stdout)
	// The older pod first, before the relay; then, in either order, the
	// two applied with it.
	early := []string{"delete " + o, "unmount " + GCSFuseHostRoot + "/" + o}
	rest := []string{"unmount " + GCSFuseHostRoot + "/" + o, "apply " + o,
		"delete " + so, "unmount " + GCSFuseHostRoot + "/" + so, "apply " + so}
	got := append([]string(nil), f.calls...)
	if len(got) < 2 || !reflect.DeepEqual(got[:2], early) {
		t.Fatalf("calls = %q; want %q first", got, early)
	}
	later := got[2:]
	sort.Strings(later)
	sort.Strings(rest)
	if !reflect.DeepEqual(later, rest) {
		t.Errorf("calls after the relay = %q; want %q", later, rest)
	}
	for _, name := range []string{o, so} {
		p := f.pod(t, name)
		args, _ := p.gcsfuse()
		if p.Metadata.Annotations[annTraceRelay] != testRelay.IP || strings.Contains(strings.Join(args, " "), "trace-exporters") {
			t.Errorf("%s after the start: relay %q, gcsfuse %q; want the relay's exporter", name, p.Metadata.Annotations[annTraceRelay], args)
		}
	}
	f.calls = nil
	if n, err := fuseServer(f, testRelay).RefreshGCSFuse(context.Background()); err != nil || n != 0 || len(f.calls) != 0 {
		t.Errorf("the next start = %d, %v, %q; want no second replacement", n, err, f.calls)
	}
}

// After a stop the instance's start runs Cloud Run's adapter before the
// kind node's API server answers again: the start's pass asks again until
// it does, and replaces the older mounter then, rather than giving up on
// the first refused list and leaving it dialing Google (#2620).
func TestAtStartTheMountersAreListedOnceTheClusterAnswers(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{"trace-sampling-ratio=1"}}
	name := gcsMountName("proj-a", "", g)
	f := &fuseKube{pods: map[string]map[string]any{name: olderMounter(g)}, down: 2}
	n, err := fuseServer(f, testRelay).RefreshGCSFuse(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("RefreshGCSFuse with the API down for two lists = %d, %v; want 1 pod replaced", n, err)
	}
	if p := f.pod(t, name); p.stale(testRelay) {
		t.Errorf("the replacement is stale: %+v", p.Metadata)
	}
	// It gives up only when its context does.
	f = &fuseKube{pods: map[string]map[string]any{name: olderMounter(g)}, down: 1 << 30}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if n, err := fuseServer(f, testRelay).RefreshGCSFuse(ctx); err == nil || n != 0 || !strings.Contains(err.Error(), "refused") {
		t.Errorf("RefreshGCSFuse with the API down = %d, %v; want the refusal once its context ends", n, err)
	}
}

// The API server goes away under the start's pass, at any one of its calls:
// `up` restarts it to encrypt an earlier release's Secrets (#3385). The pass
// goes on when it is back: the mounter is replaced, and the workload is
// started again on the new mount. It used to end at the refused call; at the
// apply, with the old mounter deleted and none in its place, so the workload
// read an empty directory for good (#3450).
func TestTheStartsPassOutlivesAnAPIServerRestart3450(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{"trace-sampling-ratio=1"}}
	name := gcsMountName("proj-a", "", g)
	kube := func(at int, lost bool) *fuseKube {
		return &fuseKube{pods: map[string]map[string]any{name: olderMounter(g)}, workloads: map[string]map[string]any{
			"rev-1": workloadPod("rev-1", true, map[string]any{"persistentVolumeClaim": map[string]any{"claimName": name}}),
		}, awayAt: at, lost: lost}
	}
	whole := kube(0, false)
	if n, err := fuseServer(whole, testRelay).RefreshGCSFuse(context.Background()); err != nil || n != 1 {
		t.Fatalf("RefreshGCSFuse = %d, %v; want 1 pod replaced", n, err)
	}
	if whole.n < 6 {
		t.Fatalf("the pass made %d kubectl calls; want its lists, read, delete, apply, log and restart", whole.n)
	}
	for at := 1; at <= whole.n; at++ {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("call %d lost=%v", at, lost), func(t *testing.T) {
				t.Parallel()
				f := kube(at, lost)
				n, err := fuseServer(f, testRelay).RefreshGCSFuse(context.Background())
				if err != nil || n != 1 {
					t.Fatalf("RefreshGCSFuse = %d, %v; want 1 pod replaced", n, err)
				}
				if f.pods[name] == nil || f.pod(t, name).stale(testRelay) {
					t.Errorf("no current mounter is in the old one's place; calls %q", f.calls)
				}
				unmounted, applied, restarted := slices.Index(f.calls, "unmount "+GCSFuseHostRoot+"/"+name), slices.Index(f.calls, "apply "+name), slices.Index(f.calls, "restart rev-1")
				if unmounted < 0 || applied < unmounted || restarted < applied {
					t.Errorf("calls = %q; want the dead mount unmounted, then the new mounter, then the workload restarted", f.calls)
				}
			})
		}
	}
}

// A mounter whose gcsfuse asks the metadata server starts it only once the
// server answers, at every start of its pod: gcsfuse keeps a first failure
// for good, and the kubelet starts the pod seconds before `up` serves the
// metadata server when an instance starts again (main run 52018186947,
// #3452). An anonymous one, which never asks, does not wait.
func TestAMounterWaitsForTheMetadataServer3452(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data"}
	asked := 0
	s := fuseServer(&fuseKube{}, nil).WithMounterImage(func(context.Context) (string, error) {
		if asked++; asked == 1 {
			return "", errors.New("the cluster is starting")
		}
		return "dev.local/cloudburrow-storage:1", nil
	})
	for _, relay := range []*TraceRelayConfig{nil, testRelay} {
		m, err := gcsFusePod("ns", "inst", "http://s:1", "proj-a", "", g, relay)
		if err != nil {
			t.Fatal(err)
		}
		if relay == nil {
			if _, err := s.gateMounter(context.Background(), m); err == nil {
				t.Error("a deployment went on without the init container's image")
			}
			asked = 0 // The start's pass asks again.
		}
		if m, err = s.gateMounter(k8s.UntilAnswered(context.Background()), m); err != nil {
			t.Fatal(err)
		}
		var pod struct {
			Spec struct {
				InitContainers []struct {
					Image string
					Args  []string
				} `json:"initContainers"`
				Containers []struct {
					Name string
					Env  []struct{ Name, Value string }
				}
			}
		}
		for _, doc := range strings.Split(m, "\n---\n") {
			if strings.Contains(doc, "kind: Pod") {
				if err := yaml.Unmarshal([]byte(doc), &pod); err != nil {
					t.Fatal(err)
				}
			}
		}
		if len(pod.Spec.InitContainers) != 1 || len(pod.Spec.Containers) != 1 {
			t.Fatalf("the pod has %d init containers and %d containers; want one of each:\n%s", len(pod.Spec.InitContainers), len(pod.Spec.Containers), m)
		}
		host := ""
		for _, e := range pod.Spec.Containers[0].Env {
			if e.Name == "GCE_METADATA_HOST" {
				host = e.Value
			}
		}
		if c := pod.Spec.InitContainers[0]; host == "" || c.Image != "dev.local/cloudburrow-storage:1" || !slices.Equal(c.Args, []string{"wait-metadata", host}) {
			t.Errorf("init container %+v; want it to wait for gcsfuse's metadata server %q", c, host)
		}
	}
	anonymous := gcsFuseManifest("ns", "inst", "http://s:1", "proj-a", "", "run-gcsfuse-0123456789ab", "data", nil, true, nil)
	if m, err := s.gateMounter(context.Background(), anonymous); err != nil || m != anonymous {
		t.Errorf("an anonymous mounter that never asks the metadata server is made to wait: %v\n%s", err, m)
	}
}
