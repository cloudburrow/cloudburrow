package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// An AlloyDB server runs Google's AlloyDB Omni image only when its
// cluster's record names who accepted the terms and when (#2207); every
// other server, and every POSTGRES_14 one, runs PostgreSQL as before.
func TestAlloyDBBackendOmniOnlyWhenAccepted(t *testing.T) {
	e := newAlloyDBEngine(config.Config{}, nil)
	spec := alloydb.ServerSpec{Server: "alloydb-abc", Version: "POSTGRES_16", Flags: map[string]string{"google_columnar_engine.enabled": "on"}}
	for _, a := range []*alloydb.OmniAcceptance{nil, {}, {AcceptedBy: "dev"}, {AcceptedAt: "now"}} {
		spec.Omni = a
		b := e.backend(spec)
		if strings.Contains(b.Image, "alloydbomni") || b.Image != components.CloudSQLPostgres16Image {
			t.Errorf("acceptance %+v: image %s, want PostgreSQL 16", a, b.Image)
		}
		if m := b.Manifest("ns", "inst"); strings.Contains(m, "alloydbomni") || strings.Contains(m, "/dev/shm") {
			t.Errorf("acceptance %+v: the manifest names Omni or its shared memory", a)
		}
	}
	spec.Omni = &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-11-24T00:00:00Z", Via: alloydb.OmniViaFlag}
	spec.Flags["google_columnar_engine.memory_size_in_mb"] = "2048"
	b := e.backend(spec)
	if b.Image != components.AlloyDBOmni16Image || b.MemoryRequest != "2Gi" || b.ShmSize != "2304Mi" {
		t.Errorf("accepted: image %s, memory %s, shm %s", b.Image, b.MemoryRequest, b.ShmSize)
	}
	args := strings.Join(b.Args, " ")
	// Omni's own preloads first, then Query insights' (#2253), in the one
	// setting the server takes last; the flags pass through; the server
	// writes the csvlog the insights collector reads.
	want := "-c shared_preload_libraries=" + components.AlloyDBOmniPreload + ",pg_stat_statements,auto_explain"
	if !strings.HasSuffix(strings.SplitN(args, " -c logging_collector", 2)[0], want) ||
		!strings.Contains(args, "-c google_columnar_engine.enabled=on") || !strings.Contains(args, "-c log_destination=csvlog") {
		t.Errorf("accepted: args %q, want Omni's preloads, Query insights' and the flags", args)
	}
	// No setting of it on the command line drops Omni's.
	for _, kv := range strings.Split(args, "-c shared_preload_libraries=")[1:] {
		if !strings.HasPrefix(kv, components.AlloyDBOmniPreload) {
			t.Errorf("accepted: a shared_preload_libraries without Omni's: %q", args)
		}
	}
	// A shared_preload_libraries flag adds to Omni's, as to PostgreSQL's.
	spec.Flags["shared_preload_libraries"] = "pg_cron"
	if a := strings.Join(e.backend(spec).Args, " "); !strings.Contains(a,
		"-c shared_preload_libraries="+components.AlloyDBOmniPreload+",pg_stat_statements,pg_cron,auto_explain") {
		t.Errorf("accepted, with a preload flag: %q", a)
	}
	delete(spec.Flags, "shared_preload_libraries")
	m := b.Manifest("ns", "inst")
	for _, want := range []string{"google/alloydbomni:16.14.0@sha256:", "mountPath: /dev/shm", "medium: Memory", "sizeLimit: 2304Mi", "PGDATA"} {
		if !strings.Contains(m, want) {
			t.Errorf("accepted manifest lacks %q", want)
		}
	}
	// A read pool replicates through the same image.
	spec.ReplicaOf = "alloydb-primary"
	if b := e.backend(spec); b.Image != components.AlloyDBOmni16Image {
		t.Errorf("an Omni read pool: %s", b.Image)
	}
	spec.ReplicaOf, spec.Version = "", "POSTGRES_14"
	if b := e.backend(spec); b.Image != components.CloudSQLPostgres14Image {
		t.Errorf("POSTGRES_14 with the terms accepted: %s, want PostgreSQL 14", b.Image)
	}
}

// up's acceptance is recorded as the user's, with how it was given; none
// is recorded without one; status reports both and each Omni cluster.
func TestOmniTermsOfAndStatus(t *testing.T) {
	if a := omniTermsOf(config.Config{}, "now"); a != nil {
		t.Errorf("no acceptance: %+v", a)
	}
	for src, via := range map[string]string{"flag": alloydb.OmniViaFlag, "env": alloydb.OmniViaEnv, "file": alloydb.OmniViaFile} {
		cfg := config.Config{}
		cfg.AlloyDB.AcceptOmniTerms = true
		cfg.Source.OmniTerms = src
		if a := omniTermsOf(cfg, "2026-11-24T00:00:00Z"); a == nil || a.Via != via || a.AcceptedBy == "" || a.AcceptedAt != "2026-11-24T00:00:00Z" {
			t.Errorf("%s: %+v", src, a)
		}
	}
	cfg := config.Config{Name: "t", StateDir: t.TempDir()}
	if got := omniTermsLines(readOmniTermsStatus(cfg)); len(got) != 1 || !strings.Contains(got[0], "not accepted") ||
		!strings.Contains(got[0], "--accept-alloydb-omni-terms") {
		t.Errorf("no acceptance: %q", got)
	}
	if omniTermsReport(cfg) != nil {
		t.Error("a report with nothing to report")
	}
	a := &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-11-24T00:00:00Z", Via: alloydb.OmniViaFlag}
	if err := recordOmniTerms(cfg, a); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.InstanceDir(), "alloydb.json"),
		[]byte(`{"omni": {"projects/p/locations/us-central1/clusters/c1": {"acceptedBy": "dev", "acceptedAt": "t1", "via": "v"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := omniTermsLines(readOmniTermsStatus(cfg))
	if len(lines) != 2 || !strings.Contains(lines[0], "accepted by dev at 2026-11-24T00:00:00Z via "+alloydb.OmniViaFlag) ||
		!strings.Contains(lines[1], "clusters/c1: runs AlloyDB Omni, accepted by dev at t1 via v") {
		t.Errorf("status: %q", lines)
	}
	if r := omniTermsReport(cfg); r == nil || r.Up == nil || len(r.Clusters) != 1 {
		t.Errorf("json: %+v", r)
	}
	// `up` without one removes the record.
	if err := recordOmniTerms(cfg, nil); err != nil {
		t.Fatal(err)
	}
	if st := readOmniTermsStatus(cfg); st.Up != nil {
		t.Errorf("after an up with no acceptance: %+v", st.Up)
	}
}

// The console's Create cluster page has the terms' checkbox, unchecked by
// default, linking Google's terms; checked, the cluster runs Omni under
// the user's acceptance; unchecked, PostgreSQL.
func TestConsoleAlloyDBOmniCheckbox(t *testing.T) {
	_, fields := alloyDBProvider{}.CreateForm()
	var box *console.Field
	for i := range fields {
		if fields[i].Name == "omniTerms" {
			box = &fields[i]
		}
	}
	if box == nil || box.Type != "checkbox" || box.Default == "true" || len(box.Links) == 0 || box.Links[0].URL != alloydb.OmniTermsURL ||
		!strings.Contains(box.Label, "AlloyDB Omni licence terms") {
		t.Fatalf("the checkbox: %+v", box)
	}
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	p := alloyDBProvider{svc: &alloyDBService{api: api, engine: newAlloyDBEngine(config.Config{}, nil)}}
	values := map[string]string{"clusterId": "ticked", "password": "pw", "version": "POSTGRES_17", "region": "us-central1",
		"network": "default", "instanceId": "primary", "cpu": "2", "omniTerms": "true"}
	// The primary's creation needs an engine; the cluster is made first.
	_, _ = p.Create(context.Background(), "p1", values)
	if a := api.OmniOf("projects/p1/locations/us-central1/clusters/ticked"); !a.Accepted() || a.Via != alloydb.OmniViaConsole {
		t.Errorf("checked: %+v", a)
	}
	values["clusterId"], values["omniTerms"] = "unticked", ""
	_, _ = p.Create(context.Background(), "p1", values)
	if a := api.OmniOf("projects/p1/locations/us-central1/clusters/unticked"); a != nil {
		t.Errorf("unchecked: %+v", a)
	}
	if got := omniEngineLabel(nil); !strings.HasPrefix(got, "PostgreSQL") {
		t.Errorf("the PostgreSQL label: %q", got)
	}
}

// An Omni server's ML agent gets the model relay (#2290): Google's names
// resolve to the relay's cluster IP, its key and the CA are written by an
// init container of Omni's image into a memory volume, owned by postgres
// with the key's mode 600, and Google's two settings name the key. A
// PostgreSQL server is unchanged; an Omni one whose relay's Service is not
// published is not started (#2681).
func TestAlloyDBOmniServerGetsTheModelRelay2290(t *testing.T) {
	e := newAlloyDBEngine(config.Config{}, nil)
	var asked []string
	e.omniML = func(_ context.Context, spec alloydb.ServerSpec) (components.AlloyDBOmniML, error) {
		asked = append(asked, spec.Server)
		return components.AlloyDBOmniML{RelayIP: "10.96.0.77", Names: alloydb.OmniRelayNames(),
			Key:   []byte(`{"type":"service_account","private_key":"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"}`),
			CAPEM: "-----BEGIN CERTIFICATE-----\nBBBB\n-----END CERTIFICATE-----\n"}, nil
	}
	spec := alloydb.ServerSpec{Server: "alloydb-abc", Version: "POSTGRES_16", Flags: map[string]string{}}
	pg := e.backend(spec)
	if b, err := e.withOmniML(context.Background(), pg, spec); err != nil || len(b.HostAliases) != 0 || len(b.Files) != 0 || len(asked) != 0 {
		t.Errorf("a PostgreSQL server got the relay: %+v", b)
	}
	spec.Omni = &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-12-02T00:00:00Z", Via: alloydb.OmniViaFlag}
	b, err := e.withOmniML(context.Background(), e.backend(spec), spec)
	if err != nil || len(asked) != 1 {
		t.Fatalf("the settings were asked for %v", asked)
	}
	m := b.Manifest("ns", "inst")
	for _, want := range []string{
		`- ip: "10.96.0.77"`, `"oauth2.googleapis.com"`, `"aiplatform.googleapis.com"`, `"us-central1-aiplatform.googleapis.com"`,
		"initContainers:\n        - name: files\n          image: " + components.AlloyDBOmni16Image,
		`chmod 600 '/etc/cloudburrow-ml/private-key.json'`, `chown 'postgres' '/etc/cloudburrow-ml/private-key.json'`,
		`chmod 644 '/etc/cloudburrow-ml/ca.pem'`, "runAsUser: 0",
		"- name: files\n              mountPath: /etc/cloudburrow-ml\n              readOnly: true",
		"- name: files\n          emptyDir:\n            medium: Memory",
		`"omni_enable_ml_agent_process=on"`, `"omni_google_cloud_private_key_file_path=/etc/cloudburrow-ml/private-key.json"`,
		"- name: SSL_CERT_FILE\n              value: \"/etc/cloudburrow-ml/ca.pem\"",
		"- name: GRPC_DEFAULT_SSL_ROOTS_FILE_PATH\n              value: \"/etc/cloudburrow-ml/ca.pem\"",
		"- name: CB_FILE_0\n              value: \"{\\\"type\\\":\\\"service_account\\\"",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("the Omni server's manifest has no %q", want)
		}
	}
	// Omni's preloads and the rest of its arguments are kept.
	if a := strings.Join(b.Args, " "); !strings.Contains(a, "shared_preload_libraries="+components.AlloyDBOmniPreload) {
		t.Errorf("args %q", a)
	}
	// No relay Service: the server is not started (#2681).
	e.omniML = func(context.Context, alloydb.ServerSpec) (components.AlloyDBOmniML, error) {
		return components.AlloyDBOmniML{}, nil
	}
	if _, err := e.withOmniML(context.Background(), e.backend(spec), spec); err == nil || !strings.Contains(err.Error(), "model relay") {
		t.Errorf("without the relay's Service: %v", err)
	}
	// POSTGRES_14 has no Omni image: PostgreSQL, unchanged.
	spec.Version = "POSTGRES_14"
	e.omniML = func(context.Context, alloydb.ServerSpec) (components.AlloyDBOmniML, error) {
		t.Error("asked for a POSTGRES_14 server")
		return components.AlloyDBOmniML{}, nil
	}
	if _, err := e.withOmniML(context.Background(), e.backend(spec), spec); err != nil {
		t.Errorf("POSTGRES_14: %v", err)
	}
}

// The Omni model relay is published on a Service of its own at port 443
// (#2290): the cloudburrow-host Service gives 443 to Managed Kafka
// Connect's relay.
func TestClusterHostDedicatedServiceForTheOmniRelay2290(t *testing.T) {
	m := clusterHostManifest("ns", "inst", "192.168.65.254", map[string]int{"alloydb": 9063, managedKafkaRelayService: 41000, alloyDBOmniRelayService: 41001}, nil)
	docs := strings.Split(m, "---\n")
	if len(docs) != 4 {
		t.Fatalf("%d documents:\n%s", len(docs), m)
	}
	if !strings.Contains(docs[0], "name: "+ClusterHostService+"\n") || strings.Contains(docs[0], alloyDBOmniRelayService) ||
		!strings.Contains(docs[0], "- name: "+managedKafkaRelayService+"\n      port: 443\n      targetPort: 41000") {
		t.Errorf("the cloudburrow-host Service:\n%s", docs[0])
	}
	svc := ClusterHostService + "-" + alloyDBOmniRelayService
	if !strings.Contains(docs[2], "kind: Service\nmetadata:\n  name: "+svc+"\n") ||
		!strings.Contains(docs[2], "- name: "+alloyDBOmniRelayService+"\n      port: 443\n      targetPort: 41001") {
		t.Errorf("the relay's Service:\n%s", docs[2])
	}
	if !strings.Contains(docs[3], "kubernetes.io/service-name: "+svc) || !strings.Contains(docs[3], `addresses: ["192.168.65.254"]`) ||
		!strings.Contains(docs[3], "port: 41001") {
		t.Errorf("the relay's EndpointSlice:\n%s", docs[3])
	}
	h := &clusterHost{cfg: config.Config{Cluster: config.Cluster{Namespace: "ns"}}, ports: map[string]int{alloyDBOmniRelayService: 41001}}
	if got := h.InCluster(alloyDBOmniRelayService); got != svc+".ns.svc.cluster.local:443" {
		t.Errorf("InCluster = %q", got)
	}
}
