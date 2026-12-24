package components

import (
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/frontready"
)

// Every backend with a front listens on its pod's loopback alone, so that
// no other pod reaches it past the front's checks (#1114): measured, a pod
// that dialled the BigQuery emulator's gRPC port at the pod's IP crashed
// it with a request the front refuses, and every dataset was lost.
func TestEveryBackendWithAFrontListensOnLoopbackOnly(t *testing.T) {
	var cfg config.Config
	cfg.Services = config.AllServices()
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("dev.local/cloudburrow-storage:abc")
	c.SetBigQueryImage("dev.local/cloudburrow-bigquery:def")
	fronted := 0
	// The core Pub/Sub backend, and every optional one.
	for _, b := range append(c.Backends(), PubSubBackend("p", "dev.local/cloudburrow-storage:abc")) {
		if b.Front == nil {
			continue
		}
		fronted++
		all := strings.Join(append(append([]string{}, b.Command...), b.Args...), " ")
		if strings.Contains(all, "0.0.0.0") || !strings.Contains(all, "127.0.0.1") {
			t.Errorf("%s: the backend's command line %q does not bind it to 127.0.0.1 alone", b.Name, all)
		}
	}
	if fronted != 2 {
		t.Errorf("%d backends have a front, want 2 (pubsub, bigquery): check the new one binds to loopback", fronted)
	}
}

// The builtin server is one Deployment with a real HTTP readiness request,
// a locally loaded image, and egress only to Pub/Sub and DNS (#514).
func TestStorageManifestSingleDeploymentHTTPReadiness(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceStorage, config.ServicePubSub}
	cfg.Mode = config.ModePersistent
	cfg.Cluster.Namespace = "cloudburrow"
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("dev.local/cloudburrow-storage:abc")
	var storage []Backend
	for _, b := range c.Backends() {
		if strings.HasPrefix(b.Name, "storage") {
			storage = append(storage, b)
		}
	}
	if len(storage) != 1 || storage[0].Name != "storage" {
		t.Fatalf("storage backends = %v; want exactly one", storage)
	}
	m := storage[0].Manifest("cloudburrow", "i")
	for _, want := range []string{
		"image: dev.local/cloudburrow-storage:abc", "imagePullPolicy: Never",
		"httpGet:", `path: "` + frontready.Path + `"`, "--mode\", \"persistent\"", "--data-dir\", \"/data\"",
		"--pubsub-emulator\", \"pubsub.cloudburrow.svc.cluster.local:8085\"", "claimName: storage-data",
		"kind: NetworkPolicy", "policyTypes: [Egress]", "app: pubsub", "port: 53",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q:\n%s", want, m)
		}
	}
	if strings.Contains(m, "tcpSocket") || strings.Contains(m, "storage-internal") {
		t.Errorf("manifest still has the retired two-Deployment shape:\n%s", m)
	}

	cfg.Mode = config.ModeEphemeral
	eph := NewLifecycleComponent("kc", cfg, io.Discard)
	eph.SetBuiltinStorageImage("dev.local/cloudburrow-storage:abc")
	for _, b := range eph.Backends() {
		if b.Name == "storage" {
			m := b.Manifest("cloudburrow", "i")
			if strings.Contains(m, "persistentVolumeClaim") || strings.Contains(m, "--data-dir") || !strings.Contains(m, "--mode\", \"ephemeral\"") {
				t.Errorf("ephemeral mode mounts a volume or keeps a store:\n%s", m)
			}
		}
	}
}

// The signing keys go into the storage server's arguments sorted by
// account, so the manifest, and with it the Deployment, is the same on every
// `up`; with none, no flag is passed (#577).
func TestStorageManifestPassesSigningKeysSorted(t *testing.T) {
	keys := map[string][]byte{"b@p.iam.gserviceaccount.com": []byte("B"), "a@p.iam.gserviceaccount.com": []byte("A")}
	args := strings.Join(BuiltinStorageBackend("cloudburrow", "img", false, false, keys, nil).Args, " ")
	want := "--signing-key a@p.iam.gserviceaccount.com=QQ== --signing-key b@p.iam.gserviceaccount.com=Qg=="
	if !strings.Contains(args, want) {
		t.Errorf("args = %s; want %s", args, want)
	}
	if args := strings.Join(BuiltinStorageBackend("cloudburrow", "img", false, false, nil, nil).Args, " "); strings.Contains(args, "--signing-key") {
		t.Errorf("no keys, yet args = %s", args)
	}
}

// The Bigtable emulator ships in the emulators image and is its container's
// command: the install that fetched dl.google.com on every start crashed a
// restart with no DNS (#611), and the guarded fallback kept afterwards would
// still have reached the network had the binary been missing (#604).
func TestBigtableRunsTheEmulatorDirectly(t *testing.T) {
	b, ok := OptionalBackend(config.ServiceBigtable, "p", false)
	if !ok {
		t.Fatal("no Bigtable backend")
	}
	// On the pod's loopback alone, behind its front (#1206).
	want := []string{bigtableEmulator, "-host", "127.0.0.1", "-port", "8096"}
	if strings.Join(b.Command, " ") != strings.Join(want, " ") {
		t.Errorf("command = %q, want %q", b.Command, want)
	}
}

// Every Bigtable client goes through the front (#1206), which refuses the
// RPCs the emulator would panic on: it serves the Service's port, from the
// storage image, and forwards to the emulator's loopback port.
func TestBigtableIsServedThroughItsFront(t *testing.T) {
	c := NewLifecycleComponent("", config.Config{Services: []config.Service{config.ServiceBigtable}}, io.Discard)
	c.SetBuiltinStorageImage("dev.local/cloudburrow-storage:abc")
	var b *Backend
	for _, got := range c.Backends() {
		if got.Name == "bigtable" {
			b = &got
		}
	}
	if b == nil || b.Front == nil {
		t.Fatalf("no Bigtable backend with a front: %+v", b)
	}
	if b.Port != BigtablePort || b.Front.UpstreamPort != BigtableEmulatorPort || b.Front.Image != "dev.local/cloudburrow-storage:abc" {
		t.Errorf("port %d, front upstream %d, image %q", b.Port, b.Front.UpstreamPort, b.Front.Image)
	}
	want := "bigtable-front --listen 0.0.0.0:8086 --upstream 127.0.0.1:8096 --state-dir " + FrontStateDir
	if got := strings.Join(b.Front.Args, " "); got != want {
		t.Errorf("front args = %q, want %q", got, want)
	}
}

// installAtStart matches a command that fetches software when a container
// starts: a package manager, the Cloud SDK's component installer, or a
// download tool.
var installAtStart = regexp.MustCompile(`(?i)\b(components\s+install|components\s+update|apt-get|apt\s+install|apk\s+add|yum|dnf|microdnf|pip3?\s+install|npm\s+(install|ci)|go\s+install|curl|wget)\b`)

// No backend installs anything when its container starts (#604): every
// component is in its digest-pinned image, so a pod start needs no network,
// and `prefetch` plus `up --offline` can stand behind that. Every service,
// in both modes, through Backends() as up calls it.
func TestNoBackendInstallsAtContainerStart(t *testing.T) {
	for _, mode := range []config.Mode{config.ModeEphemeral, config.ModePersistent} {
		var cfg config.Config
		cfg.Services = config.KnownServices()
		cfg.Mode = mode
		cfg.Cluster.Namespace = "cloudburrow"
		c := NewLifecycleComponent("kubeconfig", cfg, io.Discard)
		c.SetBuiltinStorageImage("dev.local/cloudburrow-storage:test")
		backends := c.Backends()
		if len(backends) == 0 {
			t.Fatal("no backends")
		}
		for _, b := range backends {
			for _, part := range [][]string{b.Command, b.Args} {
				if m := installAtStart.FindString(strings.Join(part, " ")); m != "" {
					t.Errorf("%s (%s): container start runs %q: %q", b.Name, mode, m, part)
				}
			}
		}
	}
}

// The BigQuery pod runs the validating front beside the emulator (#902):
// the front, from the locally built storage image, serves the Service's
// REST port; the emulator's REST port is the pod's other one, which the
// Service does not publish; and so does the Storage Read port (#1032).
// kubectl picks the emulator when no container is named.
func TestBigQueryManifestPutsTheFrontOnTheServicePort(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceBigQuery}
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("dev.local/cloudburrow-storage:abc")
	c.SetBigQueryImage("dev.local/cloudburrow-bigquery:def")
	var m string
	for _, b := range c.Backends() {
		if b.Name == "bigquery" {
			m = b.Manifest("cloudburrow", "i")
		}
	}
	if m == "" {
		t.Fatal("no bigquery backend")
	}
	for _, want := range []string{
		"kubectl.kubernetes.io/default-container: bigquery",
		// The emulator listens on the pod's loopback alone (#1114).
		`"--host=127.0.0.1", "--port=9051", "--grpc-port=9061"`,
		"- name: front\n          image: dev.local/cloudburrow-storage:abc\n          imagePullPolicy: Never\n",
		`args: ["bigquery-front", "--listen", "0.0.0.0:9050", "--upstream", "127.0.0.1:9051", ` +
			`"--storage-read-listen", "0.0.0.0:9060", "--storage-read-upstream", "127.0.0.1:9061", ` +
			`"--state-dir", "/var/lib/bigquery-front", "--storage", "http://storage.`,
		// The Storage Write streams are kept on an emptyDir only the
		// front mounts (#1115).
		"          volumeMounts:\n            - name: front-state\n              mountPath: /var/lib/bigquery-front\n",
		"        - name: front-state\n          emptyDir: {}\n",
		// The front serves the Storage Read port too (#1032); the
		// emulator's is the pod's own.
		"          ports:\n            - containerPort: 9051\n            - containerPort: 9061\n",
		"          ports:\n            - containerPort: 9050\n            - containerPort: 9060\n",
		"  selector:\n    app: bigquery\n",
		"- name: api\n      port: 9050\n      targetPort: 9050\n",
		"- name: storage-read\n      port: 9060\n      targetPort: 9060\n",
		// gs:// loads read the instance's Cloud Storage (#919), through
		// the front's proxy, which adds the pod's credential (#3413).
		"- name: STORAGE_EMULATOR_HOST\n              value: \"http://127.0.0.1:9052\"\n",
		// and so does the front, for a CSV load's gs:// URIs (#944).
		`.svc.cluster.local:4443", "--storage-proxy-listen", "127.0.0.1:9052"`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q:\n%s", want, m)
		}
	}
	if strings.Contains(m, "port: 9051\n      targetPort") || strings.Contains(m, "port: 9061\n      targetPort") {
		t.Errorf("the Service publishes the emulator's own REST port:\n%s", m)
	}
	// The emulator's container is probed through the front, which
	// dials its ports on loopback (#1114); the front's on its own port.
	if !strings.Contains(m, "readinessProbe:\n            httpGet:\n              path: \""+frontready.Path+"\"\n              port: 9050\n") ||
		!strings.Contains(m, "readinessProbe:\n            tcpSocket:\n              port: 9050\n") || strings.Count(m, "readinessProbe:") != 2 {
		t.Errorf("want the emulator's readiness asked of the front, and the front's on 9050:\n%s", m)
	}
	// The emulator's process runs under the supervisor, which restarts it
	// at once when it ends or when the front fails the engine's liveness
	// path (#989), so no container of the pod has a liveness probe and
	// Kubernetes' restart back-off never applies (#1091). The supervisor
	// is copied into the emulator's container from the front's image.
	if strings.Contains(m, "livenessProbe") {
		t.Errorf("a container has a liveness probe:\n%s", m)
	}
	for _, want := range []string{
		"    spec:\n      initContainers:\n        - name: supervisor\n          image: dev.local/cloudburrow-storage:abc\n" +
			"          imagePullPolicy: Never\n          args: [\"install-self\", \"/cloudburrow-supervisor/cloudburrow-storage\"]\n",
		"        - name: bigquery\n          image: dev.local/cloudburrow-bigquery:def\n          imagePullPolicy: Never\n" +
			`          command: ["/cloudburrow-supervisor/cloudburrow-storage", "supervise", "--liveness", ` +
			`"http://127.0.0.1:9050` + BigQueryEngineLivenessPath + `", "--", "` + BigQueryEntrypoint + `"]` + "\n" +
			`          args: ["--project=`,
		"            - name: supervisor\n              mountPath: /cloudburrow-supervisor\n              readOnly: true\n",
		"        - name: supervisor\n          emptyDir: {}\n",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q:\n%s", want, m)
		}
	}
}

// The Pub/Sub pod runs the front beside the emulator (#873): the front,
// from the locally built image, serves the Service's port, the emulator
// listens on the pod's other port, which the Service does not publish, and
// kubectl picks the emulator when no container is named. The front keeps
// its state on an emptyDir only it mounts.
func TestPubSubManifestPutsTheFrontOnTheServicePort(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServicePubSub}
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("dev.local/cloudburrow-storage:abc")
	var m string
	for _, b := range c.Backends() {
		if b.Name == "pubsub" {
			m = b.Manifest("cloudburrow", "i")
		}
	}
	if m == "" {
		t.Fatal("no pubsub backend")
	}
	for _, want := range []string{
		"kubectl.kubernetes.io/default-container: pubsub",
		// The emulator listens on the pod's loopback alone (#1114).
		`"--host-port=127.0.0.1:8086"`,
		"- name: front\n          image: dev.local/cloudburrow-storage:abc\n          imagePullPolicy: Never\n",
		`args: ["pubsub-front", "--listen", "0.0.0.0:8085", "--upstream", "127.0.0.1:8086", "--push-relay", "127.0.0.1:8087", ` +
			`"--state-file", "/var/lib/pubsub-front/state.json"]`,
		"port: 8085\n      targetPort: 8085\n",
		// The front's state is on an emptyDir (#898): it outlives the
		// front's container and goes with the pod.
		"              memory: " + frontMemoryRequest + "\n          volumeMounts:\n            - name: front-state\n              mountPath: /var/lib/pubsub-front\n" +
			"      volumes:\n        - name: front-state\n          emptyDir: {}\n",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q:\n%s", want, m)
		}
	}
	if strings.Contains(m, "port: 8086\n      targetPort") {
		t.Errorf("the Service publishes the emulator's own port:\n%s", m)
	}
	if strings.Count(m, "volumeMounts:") != 1 || strings.Contains(m, "persistentVolumeClaim") {
		t.Errorf("want one volume mount, the front's, and no claim:\n%s", m)
	}
	// The emulator's container is probed through the front, which dials
	// it on loopback (#1114); the front's on its own port.
	if !strings.Contains(m, "readinessProbe:\n            httpGet:\n              path: \""+frontready.Path+"\"\n              port: 8085\n") ||
		!strings.Contains(m, "readinessProbe:\n            tcpSocket:\n              port: 8085\n") || strings.Count(m, "readinessProbe:") != 2 {
		t.Errorf("want the emulator's readiness asked of the front, and the front's on 8085:\n%s", m)
	}
}

// The BigQuery emulator runs from the image `up` builds from the patched
// build the CLI embeds (#1061), never pulled.
func TestBigQueryManifestRunsTheLocallyBuiltEmulator(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceBigQuery}
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("dev.local/cloudburrow-storage:abc")
	c.SetBigQueryImage("dev.local/cloudburrow-bigquery:def")
	var m string
	for _, b := range c.Backends() {
		if b.Name == "bigquery" {
			m = b.Manifest("cloudburrow", "i")
		}
	}
	if m == "" {
		t.Fatal("no bigquery backend")
	}
	for _, want := range []string{
		"- name: bigquery\n          image: dev.local/cloudburrow-bigquery:def\n          imagePullPolicy: Never\n",
		"- name: front\n          image: dev.local/cloudburrow-storage:abc\n          imagePullPolicy: Never\n",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q:\n%s", want, m)
		}
	}
	if strings.Contains(m, "goccy") {
		t.Errorf("the manifest names upstream's image:\n%s", m)
	}
}

// Persistent Datastore runs behind its call front (#1288) as ephemeral
// Datastore does, and its emulator holds the volume's lock before it loads
// the store (#1307): a deleted pod's replacement started on the same volume
// before the old JVM had saved, and loaded the store without its last
// writes.
func TestPersistentDatastoreIsFrontedAndWaitsForTheOldEmulator(t *testing.T) {
	b, ok := OptionalBackend(config.ServiceDatastore, "p", true)
	if !ok {
		t.Fatal("no Datastore backend")
	}
	if b.Front == nil || b.Front.UpstreamPort != DatastoreEmulatorPort {
		t.Fatalf("front = %+v, want the call front on upstream %d", b.Front, DatastoreEmulatorPort)
	}
	if len(b.Command) != 3 || b.Command[0] != "sh" {
		t.Fatalf("command = %q, want a sh -c script", b.Command)
	}
	script := b.Command[2]
	lock := strings.Index(script, "exec 9>"+DatastoreLockFile+";")
	wait := strings.Index(script, "flock 9;")
	create := strings.Index(script, "cloud_datastore_emulator create")
	java := strings.Index(script, "exec java ")
	if lock < 0 || wait < lock || create < wait || java < create {
		t.Errorf("script %q does not open the lock, wait on it, then create and exec the JVM, in that order", script)
	}
	if !strings.HasPrefix(DatastoreLockFile, b.MountPath+"/") {
		t.Errorf("lock %s is not on the volume mounted at %s", DatastoreLockFile, b.MountPath)
	}
	if !strings.Contains(script, "--host=127.0.0.1 ") || strings.Contains(script, "0.0.0.0") {
		t.Errorf("script %q does not bind the emulator to the pod's loopback alone", script)
	}
	m := b.Manifest("ns", "i")
	if !strings.Contains(m, "name: front") || !strings.Contains(m, "persistentVolumeClaim") {
		t.Errorf("manifest has no front or no volume:\n%s", m)
	}
}

// TestFrontsKeepTheirStateOnALimitedEmptyDir (#1514): the Spanner, Bigtable
// and Firestore fronts are told their state directory, and their pods
// mount it on an emptyDir with a sizeLimit.
func TestFrontsKeepTheirStateOnALimitedEmptyDir(t *testing.T) {
	c := NewLifecycleComponent("", config.Config{Services: []config.Service{config.ServiceSpanner, config.ServiceBigtable, config.ServiceFirestore}}, io.Discard)
	c.SetBuiltinStorageImage("dev.local/cloudburrow-storage:abc")
	seen := map[string]bool{}
	for _, b := range c.Backends() {
		if b.Name != "spanner" && b.Name != "bigtable" && b.Name != "firestore" {
			continue
		}
		seen[b.Name] = true
		if b.Front == nil || b.Front.StateDir != FrontStateDir || b.Front.StateSizeLimit != FrontStateSizeLimit {
			t.Fatalf("%s front = %+v; want its state in %s, limited to %s", b.Name, b.Front, FrontStateDir, FrontStateSizeLimit)
		}
		if args := strings.Join(b.Front.Args, " "); !strings.Contains(args, "--state-dir "+FrontStateDir) {
			t.Errorf("%s front args %q do not name the state directory", b.Name, args)
		}
		m := b.Manifest("cloudburrow", "test")
		for _, want := range []string{"mountPath: " + FrontStateDir, "emptyDir:\n            sizeLimit: " + FrontStateSizeLimit} {
			if !strings.Contains(m, want) {
				t.Errorf("%s manifest lacks %q:\n%s", b.Name, want, m)
			}
		}
	}
	if len(seen) != 3 {
		t.Fatalf("backends seen: %v", seen)
	}
}

// Given Resource Manager's in-cluster address, the storage server is told
// it, and its egress policy lets it reach that port, the cloudburrow-host
// Service's endpoint on the developer's machine (#1532).
func TestStorageServerReachesResourceManager(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceStorage}
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("img")
	c.SetResourceManager("cloudburrow-host.cloudburrow.svc.cluster.local:9031")
	for _, b := range c.Backends() {
		if b.Name != "storage" {
			continue
		}
		if args := strings.Join(b.Args, " "); !strings.Contains(args, "--resourcemanager http://cloudburrow-host.cloudburrow.svc.cluster.local:9031") {
			t.Errorf("args %q do not name Resource Manager", args)
		}
		if m := b.Manifest("cloudburrow", "i"); !strings.Contains(m, "    - ports:\n        - protocol: TCP\n          port: 9031\n") {
			t.Errorf("the egress policy does not allow port 9031:\n%s", m)
		}
		// Its calls present the pod's token (#3413), which the node's
		// metadata relay gives it.
		if m := b.Manifest("cloudburrow", "i"); !strings.Contains(m, "    - to:\n        - ipBlock:\n            cidr: 169.254.169.254/32\n      ports:\n        - protocol: TCP\n          port: 80\n") {
			t.Errorf("the egress policy does not allow the metadata server:\n%s", m)
		}
		return
	}
	t.Fatal("no storage backend")
}

// Given the ONNX runner's in-cluster address, BigQuery's front is told it
// (#1711); without one, nothing is.
func TestBigQueryFrontReachesTheONNXRunner(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceBigQuery}
	for _, addr := range []string{"cloudburrow-host.cloudburrow.svc.cluster.local:9025", ""} {
		c := NewLifecycleComponent("kc", cfg, io.Discard)
		c.SetBuiltinStorageImage("img")
		c.SetONNXRunner(addr)
		found := false
		for _, b := range c.Backends() {
			if b.Name != "bigquery" || b.Front == nil {
				continue
			}
			found = true
			args := strings.Join(b.Front.Args, " ")
			if addr != "" && !strings.Contains(args, "--onnx http://"+addr) || addr == "" && strings.Contains(args, "--onnx") {
				t.Errorf("runner %q: front args %q", addr, args)
			}
		}
		if !found {
			t.Fatal("no BigQuery front")
		}
	}
}

// TestMemorystoreNodeDir (#1557): a Redis Cluster or Valkey node keeps its
// files in its formation's directory on its volume, made before the server
// starts, with the node's own persistence; ephemeral mode has none.
func TestMemorystoreNodeDir(t *testing.T) {
	b := MemorystoreServerOf(MemorystoreSettings{Name: "n", Persistent: true, MaxMemory: 1 << 30, Dir: "/data/g3",
		Settings: map[string]string{"appendonly": "no", "save": "3600 1"}})
	args := strings.Join(b.Args, " ")
	if b.Args[0] != "sh" || !strings.Contains(args, `mkdir -p "$0"`) || !strings.Contains(args, "/data/g3 valkey-server") ||
		!strings.Contains(args, "--dir /data/g3") || strings.Contains(args, "--appendonly yes") {
		t.Errorf("persistent node args = %q", b.Args)
	}
	e := MemorystoreServerOf(MemorystoreSettings{Name: "n", MaxMemory: 1 << 30, Dir: "/data/g3"})
	if strings.Contains(strings.Join(e.Args, " "), "/data/g3") || e.Args[0] == "sh" {
		t.Errorf("ephemeral node args = %q", e.Args)
	}
}

// TestMemorystoreNoPersistence (#1911): a created Redis instance without
// persistence keeps no file in persistent mode, and removes the files a
// previous run left before it starts, with or without TLS; the server `up`
// runs keeps its append-only file.
func TestMemorystoreNoPersistence(t *testing.T) {
	for _, s := range []MemorystoreSettings{
		{Name: "n", Persistent: true, MaxMemory: 1 << 30, NoPersistence: true},
		{Name: "n", Persistent: true, MaxMemory: 1 << 30, NoPersistence: true, TLSCert: "c", TLSKey: "k", TLSCA: "a"},
		{Name: "n", Persistent: true, MaxMemory: 1 << 30, NoPersistence: true, TLSCert: "c", TLSKey: "k", TLSCA: "a", TLSFront: true},
	} {
		b := MemorystoreServerOf(s)
		args := strings.Join(b.Args, " ")
		if b.Args[0] != "sh" || !strings.Contains(args, "rm -rf /data/dump.rdb /data/appendonly.aof /data/appendonlydir; ") ||
			!strings.Contains(args, `--save  --appendonly no`) || strings.Contains(args, "--appendonly yes") ||
			!strings.Contains(args, `exec docker-entrypoint.sh "$@"`) {
			t.Errorf("TLS %v front %v: args = %q", s.TLSCert != "", s.TLSFront, b.Args)
		}
	}
	if args := strings.Join(MemorystoreServerOf(MemorystoreSettings{Name: "n", Persistent: true, MaxMemory: 1 << 30}).Args, " "); !strings.Contains(args, "--appendonly yes") || strings.Contains(args, "rm -rf") {
		t.Errorf("the server up runs: args = %q", args)
	}
	if args := strings.Join(MemorystoreServerOf(MemorystoreSettings{Name: "n", Persistent: true, MaxMemory: 1 << 30, RDBSeconds: 3600}).Args, " "); !strings.Contains(args, "--save 3600 1") || strings.Contains(args, "rm -rf") {
		t.Errorf("RDB: args = %q", args)
	}
}

// A cluster node of an instance bound to 127.0.0.1 binds its pod's address
// and ::1 alone (#1614), whichever way the image's entrypoint is started.
func TestMemorystoreNodePodAndLoopback6(t *testing.T) {
	for _, s := range []MemorystoreSettings{
		{Name: "n", MaxMemory: 1 << 30, PodAndLoopback6: true},
		{Name: "n", Persistent: true, MaxMemory: 1 << 30, Dir: "/data/g3", PodAndLoopback6: true},
		{Name: "n", MaxMemory: 1 << 30, TLSCert: "c", TLSKey: "k", TLSCA: "a", PodAndLoopback6: true},
	} {
		b := MemorystoreServerOf(s)
		if b.Args[0] != "sh" || b.Args[1] != "-c" || strings.Count(b.Args[2], `--bind "$(hostname -i)" ::1`) != 1 ||
			!strings.HasSuffix(b.Args[2], `exec docker-entrypoint.sh "$@"`+memorystoreBindPodAndLoopback6) {
			t.Errorf("args of %+v = %q", s.Dir+s.TLSCert, b.Args)
		}
	}
	if b := MemorystoreServerOf(MemorystoreSettings{Name: "n", MaxMemory: 1 << 30}); strings.Contains(strings.Join(b.Args, " "), "--bind") {
		t.Errorf("a server bound as before has args %q", b.Args)
	}
}

// With BigQuery and Cloud Storage, BigQuery's front is told the address
// clients reach Cloud Storage at, and the storage server reads the
// connections' service agents' certificates from the front, which its
// egress policy allows (#1786).
func TestBigQuerySignedURLWiring(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceBigQuery, config.ServiceStorage}
	cfg.BindAddress, cfg.Endpoints.Storage = "127.0.0.1", 30210
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("img")
	seen := 0
	for _, b := range c.Backends() {
		switch b.Name {
		case "bigquery":
			seen++
			if args := strings.Join(b.Front.Args, " "); !strings.Contains(args, "--storage-public http://127.0.0.1:30210") {
				t.Errorf("front args %q do not name the client-facing Cloud Storage", args)
			}
		case "storage":
			seen++
			want := "--service-account-certs gcp-sa-bigquery-condel.iam.gserviceaccount.com=http://bigquery." + cfg.Cluster.Namespace + ".svc.cluster.local:9050"
			if args := strings.Join(b.Args, " "); !strings.Contains(args, want) {
				t.Errorf("storage args %q lack %q", args, want)
			}
			if m := b.Manifest("cloudburrow", "i"); !strings.Contains(m, "app: bigquery\n") || !strings.Contains(m, "-egress") {
				t.Errorf("the storage egress policy does not allow the BigQuery front:\n%s", m)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("saw %d of the two backends", seen)
	}
}

// An OS-assigned Cloud Storage port (--port-storage 0, as CI starts every
// shard) is never named as port 0: the front is given the address `up`
// sets from the storage tunnel, and none before (main run 44357900271).
func TestBigQuerySignedURLWiringWithAnOSAssignedPort(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceBigQuery, config.ServiceStorage}
	cfg.BindAddress = "127.0.0.1"
	front := func(c *LifecycleComponent) string {
		for _, b := range c.Backends() {
			if b.Name == "bigquery" {
				return strings.Join(b.Front.Args, " ")
			}
		}
		t.Fatal("no bigquery backend")
		return ""
	}
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("img")
	if args := front(c); strings.Contains(args, "--storage-public") {
		t.Errorf("before the tunnel's port is known, front args %q name a client-facing Cloud Storage", args)
	}
	c.SetStoragePublic("http://127.0.0.1:41055")
	if args := front(c); !strings.Contains(args, "--storage-public http://127.0.0.1:41055") {
		t.Errorf("front args %q do not name the tunnel's address", args)
	}
}

// With Cloud Storage, whether or not Cloud Run or BigQuery is served, the
// storage server reads IAM service accounts' certificates from the
// metadata server through cloudburrow-host, whose port its egress policy
// allows (#1787).
func TestIAMSignedURLWiring(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceStorage}
	c := NewLifecycleComponent("kc", cfg, io.Discard)
	c.SetBuiltinStorageImage("img")
	c.SetServiceAccountCerts("cloudburrow-host.ns.svc.cluster.local:30411")
	seen := false
	for _, b := range c.Backends() {
		if b.Name != "storage" {
			continue
		}
		seen = true
		want := "--service-account-certs *.iam.gserviceaccount.com=http://cloudburrow-host.ns.svc.cluster.local:30411"
		if args := strings.Join(b.Args, " "); !strings.Contains(args, want) {
			t.Errorf("storage args %q lack %q", args, want)
		}
		if m := b.Manifest("cloudburrow", "i"); !strings.Contains(m, "port: 30411\n") {
			t.Errorf("the storage egress policy does not allow the metadata server's port:\n%s", m)
		}
	}
	if !seen {
		t.Fatal("no storage backend")
	}
}

// Given Cloud KMS's in-cluster address, Spanner's front is told it, for
// customer-managed keys, and with IAM enforcement the host's evaluator
// too (#1950); without one, neither.
func TestSpannerFrontReachesKMS(t *testing.T) {
	var cfg config.Config
	cfg.Services = []config.Service{config.ServiceSpanner}
	for _, addr := range []string{"cloudburrow-host.cloudburrow.svc.cluster.local:9032", ""} {
		c := NewLifecycleComponent("kc", cfg, io.Discard)
		c.SetBuiltinStorageImage("img")
		c.SetKMS(addr)
		c.SetResourceManager("cloudburrow-host.cloudburrow.svc.cluster.local:9031")
		c.SetIAMCheck(true)
		found := false
		for _, b := range c.Backends() {
			if b.Name != "spanner" || b.Front == nil {
				continue
			}
			found = true
			args := strings.Join(b.Front.Args, " ")
			want := addr != ""
			if strings.Contains(args, "--kms "+addr) != want || want && !strings.Contains(args, "--iam-check http://cloudburrow-host.cloudburrow.svc.cluster.local:9031") ||
				!want && strings.Contains(args, "--kms") {
				t.Errorf("kms %q: args %q", addr, args)
			}
		}
		if !found {
			t.Fatal("no spanner front")
		}
	}
}

// Pub/Sub's front is given the host's address and the push token key, so
// it mints push subscriptions' OIDC tokens there (#2341); without the key
// it is given none.
func TestPubSubFrontMintsPushTokensAtTheHost(t *testing.T) {
	for _, key := range []string{"k3y", ""} {
		var cfg config.Config
		cfg.Services = []config.Service{config.ServicePubSub}
		c := NewLifecycleComponent("kc", cfg, io.Discard)
		c.SetBuiltinStorageImage("img")
		c.SetResourceManager("cloudburrow-host.cloudburrow.svc.cluster.local:9031")
		c.SetPubSubPushTokenKey(key)
		found := false
		for _, b := range c.Backends() {
			if b.Name != "pubsub" || b.Front == nil {
				continue
			}
			found = true
			args := strings.Join(b.Front.Args, " ")
			if !strings.Contains(args, "--resourcemanager http://cloudburrow-host.cloudburrow.svc.cluster.local:9031") ||
				strings.Contains(args, "--push-token-key k3y") != (key != "") || key == "" && strings.Contains(args, "--push-token-key") {
				t.Errorf("key %q: args %q", key, args)
			}
		}
		if !found {
			t.Fatal("no Pub/Sub front")
		}
	}
}
