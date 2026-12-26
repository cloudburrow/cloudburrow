package run

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// Cloud Storage FUSE mounters read the bucket as the workload's service
// account (#3413): every service API wants an instance-issued credential.

const (
	acctA3413 = "reader-a@proj-a.iam.gserviceaccount.com"
	acctB3413 = "reader-b@proj-a.iam.gserviceaccount.com"
)

func fuseServer3413(f *fuseKube, relay *TraceRelayConfig) *Server {
	return fuseServer(f, relay).WithEnvironment(func() map[string]string {
		return map[string]string{
			"STORAGE_EMULATOR_HOST": "http://storage.cloudburrow.svc.cluster.local:4443",
			"GCE_METADATA_HOST":     "cloudburrow-host.cloudburrow.svc.cluster.local:9004",
		}
	})
}

// Two accounts mounting the same bucket with the same options get two
// mounters, two node directories and two claims; the same account, named
// or the default, shares one.
func TestGCSFuseMountIsPerServiceAccount3413(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data", MountOptions: []string{"implicit-dirs"}}
	a, b := gcsMountName("proj-a", acctA3413, g), gcsMountName("proj-a", acctB3413, g)
	def := gcsMountName("proj-a", "", g)
	if a == b || a == def || b == def {
		t.Fatalf("mount names a=%s b=%s default=%s; want three", a, b, def)
	}
	if got := gcsMountName("proj-a", DefaultComputeAccount("proj-a"), g); got != def {
		t.Errorf("the default account named = %s; want the default's %s", got, def)
	}
	if got := gcsMountName("proj-a", strings.ToUpper(acctA3413), g); got != a {
		t.Errorf("an account's email in another case = %s; want %s", got, a)
	}
	if gcsHostPath("proj-a", acctA3413, g) == gcsHostPath("proj-a", acctB3413, g) {
		t.Error("two accounts share a node directory")
	}
	if l := gcsLegacyMountName("proj-a", g); l == a || l == b || l == def {
		t.Errorf("the legacy name %s is an account's", l)
	}
	// Another project's account of the same email never shares either.
	if gcsMountName("proj-b", acctA3413, g) == a {
		t.Error("two projects share a mounter")
	}

	// The workloads name their own account's directory and claim.
	vols := []*runpb.Volume{{Name: "v", VolumeType: &runpb.Volume_Gcs{Gcs: g}}}
	for _, tc := range []struct{ account, name string }{{acctA3413, a}, {acctB3413, b}, {"", def}} {
		var sb strings.Builder
		if err := renderVolumes(&sb, vols, containerRender{project: "proj-a", serviceAccount: tc.account, batch: true}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sb.String(), "path: "+GCSFuseHostRoot+"/"+tc.name+"\n") {
			t.Errorf("%q's pod mounts:\n%s\nwant %s", tc.account, sb.String(), tc.name)
		}
		sb.Reset()
		if err := renderVolumes(&sb, vols, containerRender{project: "proj-a", serviceAccount: tc.account}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sb.String(), "claimName: "+tc.name+"\n") {
			t.Errorf("%q's revision mounts:\n%s\nwant claim %s", tc.account, sb.String(), tc.name)
		}
		if _, names := volumeClaims("ns", "inst", "proj-a", tc.account, vols); len(names) != 1 || names[0] != tc.name {
			t.Errorf("%q's claims = %q; want %s", tc.account, names, tc.name)
		}
	}

	// Written through ensureGCSFuse: one mounter per account, and a second
	// workload of an account reuses its mounter.
	f := &fuseKube{pods: map[string]map[string]any{}}
	s := fuseServer3413(f, nil)
	ctx := context.Background()
	for _, acct := range []string{acctA3413, acctB3413} {
		if err := s.ensureGCSFuse(ctx, "proj-a", acct, vols); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"unmount " + GCSFuseHostRoot + "/" + a, "apply " + a, "unmount " + GCSFuseHostRoot + "/" + b, "apply " + b}
	if strings.Join(f.calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls = %q; want %q", f.calls, want)
	}
	f.calls = nil
	if err := s.ensureGCSFuse(ctx, "proj-a", acctA3413, vols); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 || len(f.pods) != 2 {
		t.Errorf("a second workload of %s: calls %q, %d pods; want its account's mounter kept", acctA3413, f.calls, len(f.pods))
	}
	for name, acct := range map[string]string{a: acctA3413, b: acctB3413} {
		p := f.pod(t, name)
		if got := p.Metadata.Annotations[annGCSAccount]; got != acct {
			t.Errorf("%s's account = %q; want %s", name, got, acct)
		}
		if bucket, _, got, ok := p.mount(); !ok || bucket != "data" || got != acct {
			t.Errorf("%s reads back as %q, %q, %v; want data as %s", name, bucket, got, ok, acct)
		}
	}
}

// An account's mounter sends a token: no --anonymous-access, no
// STORAGE_EMULATOR_HOST (the storage client's "no authentication"), and it
// names the metadata server and its account's alias of it, which the
// metadata server's pod resolver answers as the account; with the relay
// the metadata host is its project's, for its exporters.
func TestGCSFuseMounterHasTheAccountsIdentity3413(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data"}
	host := metadataAliasLabel(acctA3413) + ".cloudburrow-run.svc.cluster.local"
	for _, relay := range []*TraceRelayConfig{nil, testRelay} {
		m, err := gcsFusePod("cloudburrow-run", "inst", "http://s:1", "proj-a", acctA3413, g, relay)
		if err != nil {
			t.Fatal(err)
		}
		metaHost := "169.254.169.254"
		if relay != nil {
			metaHost = "cloudburrow-project-proj-a.metadata.google.internal"
		}
		for _, want := range []string{
			`args: ["--foreground", "--custom-endpoint=http://s:1/storage/v1/", "--implicit-dirs", "-o", "allow_other"`,
			"- name: GCE_METADATA_HOST\n          value: \"" + metaHost + "\"\n",
			"- name: " + GCSFuseAccountHostEnv + "\n          value: \"" + host + "\"\n",
			annGCSAccount + `: "` + acctA3413 + `"`,
		} {
			if !strings.Contains(m, want) {
				t.Errorf("relay %v: pod lacks %q:\n%s", relay != nil, want, m)
			}
		}
		for _, not := range []string{"--anonymous-access", "STORAGE_EMULATOR_HOST"} {
			if strings.Contains(m, not) {
				t.Errorf("relay %v: pod has %s:\n%s", relay != nil, not, m)
			}
		}
	}
	// The default account's mounter is the project's Compute Engine
	// default account's.
	m, err := gcsFusePod("cloudburrow-run", "inst", "http://s:1", "proj-a", "", g, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m, annGCSAccount+`: "`+DefaultComputeAccount("proj-a")+`"`) ||
		!strings.Contains(m, metadataAliasLabel(DefaultComputeAccount("proj-a"))+".cloudburrow-run.svc.cluster.local") {
		t.Errorf("the default account's mounter:\n%s", m)
	}
	// Its alias of the metadata server is applied before its mounter, so
	// the first token gcsfuse asks for is already its account's.
	f := &fuseKube{pods: map[string]map[string]any{}}
	s := fuseServer3413(f, nil)
	vols := []*runpb.Volume{{Name: "v", VolumeType: &runpb.Volume_Gcs{Gcs: g}}}
	if err := s.ensureGCSFuse(context.Background(), "proj-a", acctA3413, vols); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.aliases.lookup(metadataAliasLabel(acctA3413)); !ok || got != acctA3413 {
		t.Errorf("the mounter's account alias = %q, %v; want %s", got, ok, acctA3413)
	}
}

// legacyMounter3413 is a current-spec mounter as CloudBurrow made it from
// #2677 until #3413: named without the account, anonymous.
func legacyMounter3413(t *testing.T, g *runpb.GCSVolumeSource, relay *TraceRelayConfig) (string, string) {
	t.Helper()
	opts, err := gcsFuseArgs(g)
	if err != nil {
		t.Fatal(err)
	}
	name := gcsLegacyMountName("proj-a", g)
	m := gcsFuseManifest("cloudburrow-run", "inst", "http://s:1", "proj-a", "", name, g.GetBucket(), opts, false, relay)
	return name, strings.Replace(m, "    "+annGCSAccount+": \"\"\n", "", 1)
}

// legacyKube3413 is a cluster an earlier release left: a legacy mounter
// of bucket data and, for each workload, its object naming the mounter
// and its account's alias Service under that release's label.
func legacyKube3413(t *testing.T, relay *TraceRelayConfig) (*fuseKube, string) {
	t.Helper()
	g := &runpb.GCSVolumeSource{Bucket: "data"}
	name, m := legacyMounter3413(t, g, relay)
	f := &fuseKube{pods: map[string]map[string]any{}, workloads: map[string]map[string]any{},
		objects: map[string][]map[string]any{}, services: map[string]map[string]any{}}
	if _, err := f.Run(context.Background(), m, "--kubeconfig", "k", "-n", "ns", "apply", "-f", "-"); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	return f, name
}

// legacySpec3413 is a pod spec that mounts mount and runs as account.
func (f *fuseKube) legacySpec3413(mount, account string, claim bool) map[string]any {
	label := metadata.LegacyAccountHostLabel(account)
	f.services[label] = map[string]any{"metadata": map[string]any{"name": label,
		"labels":      map[string]any{labelMetadataAlias: "true"},
		"annotations": map[string]any{annMetadataAccount: account}}}
	vol := map[string]any{"name": "v", "hostPath": map[string]any{"path": GCSFuseHostRoot + "/" + mount}}
	if claim {
		vol = map[string]any{"name": "v", "persistentVolumeClaim": map[string]any{"claimName": mount}}
	}
	return map[string]any{"volumes": []any{vol}, "containers": []any{map[string]any{"env": []any{
		map[string]any{"name": "GCE_METADATA_HOST", "value": label + ".cloudburrow-run.svc.cluster.local:9004"}}}}}
}

// service3413 adds a service with one revision and its running pod.
func (f *fuseKube) service3413(id, mount, account string) {
	spec := f.legacySpec3413(mount, account, true)
	f.objects[resKService] = append(f.objects[resKService], map[string]any{
		"metadata": map[string]any{"name": id + "-0123abcd", "annotations": map[string]any{annRunName: "projects/proj-a/locations/l/services/" + id}},
		"spec":     map[string]any{"template": map[string]any{"spec": spec}}})
	f.objects[resKRevision] = append(f.objects[resKRevision], map[string]any{
		"metadata": map[string]any{"name": id + "-0123abcd-00001", "labels": map[string]any{labelKService: id + "-0123abcd"}},
		"spec":     spec})
	f.workloads[id+"-pod"] = workloadPod(id+"-pod", true, map[string]any{"persistentVolumeClaim": map[string]any{"claimName": mount}})
}

// workerPool3413 adds a worker pool's Deployment and its running pod.
func (f *fuseKube) workerPool3413(id, mount, account string) {
	f.objects[resDeployments] = append(f.objects[resDeployments], map[string]any{
		"metadata": map[string]any{"name": "worker-pool-" + id, "annotations": map[string]any{annRunName: "projects/proj-a/locations/l/workerPools/" + id}},
		"spec":     map[string]any{"template": map[string]any{"spec": f.legacySpec3413(mount, account, false)}}})
	f.workloads[id+"-pod"] = workloadPod(id+"-pod", true, map[string]any{"hostPath": map[string]any{"path": GCSFuseHostRoot + "/" + mount}})
}

// identity3413 is the account the mounter name reads the bucket as, once
// it is checked that its pod says so in every place, and holds no token.
func (f *fuseKube) identity3413(t *testing.T, name string) string {
	t.Helper()
	p := f.pod(t, name)
	args, endpoint := p.gcsfuse()
	account := p.Metadata.Annotations[annGCSAccount]
	anonymous := strings.Contains(strings.Join(args, " "), "--anonymous-access")
	host := ""
	for _, e := range p.Spec.Containers[0].Env {
		if e.Name == GCSFuseAccountHostEnv {
			host = e.Value
		}
	}
	want := ""
	if account != "" {
		want = gcsAccountHost("cloudburrow-run", account)
	}
	if anonymous != (account == "") || host != want || endpoint != "http://s:1" || args[len(args)-2] != "data" || !p.shared() {
		t.Errorf("the re-made mounter: account %q, account host %q (want %q), args %q, endpoint %q, shared %v", account, host, want, args, endpoint, p.shared())
	}
	if raw, _ := json.Marshal(f.pods[name]); strings.Contains(string(raw), "ya29.") {
		t.Error("the mounter's pod holds a token")
	}
	return account
}

// A mounter of before #3413 gets an identity at the first start of this
// release, under its own name, so the workloads made then go on with no
// deployment: their one account; with several and enforcement off, one of
// theirs; with several and enforcement on, none, and each workload is
// named in the log. Nothing is done again at the next start.
func TestALegacyMounterGetsItsUsersAccount3413(t *testing.T) {
	const pool = "projects/proj-a/locations/l/workerPools/pool"
	const web = "projects/proj-a/locations/l/services/web"
	for _, tc := range []struct {
		name     string
		enforced bool
		users    func(f *fuseKube, mount string)
		want     string
		warned   bool
	}{
		{"one account", false, func(f *fuseKube, m string) {
			f.service3413("web", m, acctB3413)
			f.workerPool3413("pool", m, acctB3413)
		}, acctB3413, false},
		{"one account, enforced", true, func(f *fuseKube, m string) {
			f.service3413("web", m, acctB3413)
			f.workerPool3413("pool", m, acctB3413)
		}, acctB3413, false},
		{"two accounts", false, func(f *fuseKube, m string) {
			f.service3413("web", m, acctB3413)
			f.workerPool3413("pool", m, acctA3413)
		}, acctA3413, false},
		{"two accounts, enforced", true, func(f *fuseKube, m string) {
			f.service3413("web", m, acctB3413)
			f.workerPool3413("pool", m, acctA3413)
		}, "", true},
		{"an account not known", false, func(f *fuseKube, m string) {
			f.service3413("web", m, acctB3413)
			f.workerPool3413("pool", m, acctB3413)
			clear(f.services)
		}, DefaultComputeAccount("proj-a"), false},
		{"an account not known, enforced", true, func(f *fuseKube, m string) {
			f.service3413("web", m, acctB3413)
			f.workerPool3413("pool", m, acctA3413)
			delete(f.services, metadata.LegacyAccountHostLabel(acctA3413))
		}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(old)
			f, name := legacyKube3413(t, testRelay)
			tc.users(f, name)
			start := func() (int, error) {
				f.calls = nil
				return fuseServer3413(f, testRelay).WithIAMEnforced(tc.enforced).RefreshGCSFuse(context.Background())
			}
			n, err := start()
			if err != nil {
				t.Fatal(err)
			}
			if got := f.identity3413(t, name); got != tc.want {
				t.Errorf("the mounter reads the bucket as %q; want %q", got, tc.want)
			}
			calls := strings.Join(f.calls, "|")
			if tc.want == "" {
				if n != 0 || calls != "" {
					t.Errorf("a mounter left anonymous: %d, %q; want it untouched", n, calls)
				}
			} else if n != 1 || !strings.Contains(calls, "delete "+name+"|") || !strings.Contains(calls, "apply "+name) ||
				!strings.Contains(calls, "restart web-pod") || !strings.Contains(calls, "restart pool-pod") {
				t.Errorf("a start = %d, %q; want the mounter re-made under its name, its users' pods started again", n, calls)
			}
			if w := log.String(); strings.Contains(w, pool) != tc.warned || strings.Contains(w, web) != tc.warned {
				t.Errorf("log %q; want the workloads to deploy again named: %v", w, tc.warned)
			}
			if n, err := start(); err != nil || n != 0 || len(f.calls) != 0 {
				t.Errorf("the next start = %d, %v, %q; want nothing done", n, err, f.calls)
			}
		})
	}
}

// The identity is worked out at each start: once enforcement is turned on,
// a mounter that had one of its users' accounts loses it at once, before
// the relay is waited for, and gets it back once the others are gone.
func TestALegacyMountersIdentityFollowsEnforcement3413(t *testing.T) {
	t.Parallel()
	f, name := legacyKube3413(t, testRelay)
	f.service3413("web", name, acctB3413)
	f.workerPool3413("pool", name, acctA3413)
	ctx := context.Background()
	if n, err := fuseServer3413(f, testRelay).RefreshGCSFuse(ctx); err != nil || n != 1 || f.identity3413(t, name) != acctA3413 {
		t.Fatalf("enforcement off: %d, %v", n, err)
	}
	f.calls = nil
	late := &lateRelay{after: 2}
	s := fuseServer3413(f, nil).WithTraceRelay(late.get).WithIAMEnforced(true)
	if n, err := s.RefreshGCSFuse(ctx); err != nil || n != 1 || f.identity3413(t, name) != "" {
		t.Fatalf("enforcement on: %d, %v", n, err)
	}
	if len(f.calls) < 3 || f.calls[0] != "delete "+name || f.calls[2] != "unmount "+GCSFuseHostRoot+"/"+name {
		t.Errorf("calls = %q; want the mounter removed first, then made again", f.calls)
	}
	f.objects[resDeployments] = nil
	if n, err := fuseServer3413(f, testRelay).WithIAMEnforced(true).RefreshGCSFuse(ctx); err != nil || n != 1 || f.identity3413(t, name) != acctB3413 {
		t.Fatalf("enforcement on, one account left: %d, %v", n, err)
	}
}

// Without the mount's users read, nothing is changed: a guess could give
// a workload another's access.
func TestALegacyMounterWaitsForItsUsers3413(t *testing.T) {
	t.Parallel()
	f, name := legacyKube3413(t, testRelay)
	f.service3413("web", name, acctB3413)
	f.failList = resDeployments
	// It asks again until its context ends (#3450).
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if n, err := fuseServer3413(f, testRelay).RefreshGCSFuse(ctx); err == nil || n != 0 || len(f.calls) != 0 {
		t.Errorf("a start = %d, %v, %q; want the failed read reported and nothing done", n, err, f.calls)
	}
}

// A new workload of the bucket gets its account's mounter beside a legacy
// one, which it does not touch; and a pod whose layout and annotation
// disagree is not read back.
func TestANewWorkloadLeavesTheLegacyMounter3413(t *testing.T) {
	t.Parallel()
	g := &runpb.GCSVolumeSource{Bucket: "data"}
	f, legacy := legacyKube3413(t, testRelay)
	vols := []*runpb.Volume{{Name: "v", VolumeType: &runpb.Volume_Gcs{Gcs: g}}}
	if err := fuseServer3413(f, testRelay).ensureGCSFuse(context.Background(), "proj-a", acctA3413, vols); err != nil {
		t.Fatal(err)
	}
	own := gcsMountName("proj-a", acctA3413, g)
	if _, ok := f.pods[legacy]; !ok || len(f.pods) != 2 {
		t.Fatalf("pods %v; want the legacy mounter beside %s", f.pods, own)
	}
	for _, c := range f.calls {
		if strings.HasSuffix(c, legacy) {
			t.Errorf("a new workload touched the legacy mounter: %q", f.calls)
		}
	}
	p := f.pod(t, own)
	if p.shared() || p.Metadata.Annotations[annGCSAccount] != acctA3413 {
		t.Errorf("the new workload's mounter: %+v; want its account's alone", p.Metadata)
	}
	p.Metadata.Annotations[annGCSAccount] = ""
	if _, _, _, ok := p.mount(); ok {
		t.Error("an account's layout without its account was read back")
	}
}

// The legacy mounter, its volume and claim stay while a revision, a
// Deployment or a running execution made before #3413 names them, and go
// once none does; a stored job's or worker pool's spec names its account's
// mount, not the legacy one.
func TestALegacyMounterStaysWhileInUse3413(t *testing.T) {
	t.Parallel()
	g := gcsVol("data").GetGcs()
	legacy := gcsLegacyMountName("p", g)
	own := gcsMountName("p", acctA3413, g)
	f := newVolumeKube()
	f.mountObjects(legacy)
	f.mountObjects(own)
	f.ksvcWithClaims("old", legacy)
	f.ksvcWithClaims("new", own)
	hostVol := []any{map[string]any{"name": "v", "hostPath": map[string]any{"path": GCSFuseHostRoot + "/" + legacy}}}
	f.add(resDeployments, map[string]any{"metadata": meta("worker-pool-old", nil),
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"volumes": hostVol}}}})
	if n := collect(t, volumeServer(f)); n != 0 {
		t.Fatalf("removed %d objects in use: %v", n, f.deleted)
	}
	f.remove(resKService, "old")
	if n := collect(t, volumeServer(f)); n != 2 {
		// The Deployment keeps the mounter; the claim and volume go.
		t.Fatalf("deleted %v; want the legacy claim and volume only", f.deleted)
	}
	f.remove(resDeployments, "worker-pool-old")
	f.deleted = nil
	if n := collect(t, volumeServer(f)); n != 1 || f.deleted[0] != resPod+"/"+legacy {
		t.Fatalf("deleted %v; want the legacy mounter once nothing names it", f.deleted)
	}
	if got := f.names(resPod); len(got) != 1 || got[0] != own {
		t.Errorf("mounters left %v; want %s's", got, own)
	}

	// A stored job names its account's mount.
	raw, err := protojson.Marshal(&runpb.Job{Name: "projects/p/locations/l/jobs/nightly",
		Template: &runpb.ExecutionTemplate{Template: &runpb.TaskTemplate{ServiceAccount: acctA3413,
			Volumes: []*runpb.Volume{gcsVol("data")}}}})
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	specVolumeRefs(string(raw), refs)
	if !refs[refMount+own] || refs[refMount+legacy] || len(refs) != 1 {
		t.Errorf("a stored job's refs = %v; want only %s", refs, own)
	}
}
