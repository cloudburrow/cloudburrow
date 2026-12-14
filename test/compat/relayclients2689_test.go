//go:build compat

package compat

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	containerpb "cloud.google.com/go/container/apiv1/containerpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
)

// relayClientsImage is testdata/relayclients: the official Cloud Storage
// clients in Go, Python (google-cloud-storage 3.17.2) and Java
// (google-cloud-storage 2.81.0), each a small HTTP service.
const relayClientsImage = "dev.local/cloudburrow-relayclients:compat"

// loadRelayClients builds testdata/relayclients (buildRelayClients) and
// loads it into the instance's kind cluster.
func loadRelayClients(ctx context.Context, t *testing.T, cluster string) {
	t.Helper()
	buildRelayClients(ctx, t)
	if b, err := exec.CommandContext(ctx, "kind", "load", "docker-image", relayClientsImage, "--name", cluster).CombinedOutput(); err != nil {
		t.Fatalf("load the relay clients image: %v\n%s", err, b)
	}
}

// buildRelayClients compiles the Go reader and builds testdata/relayclients.
// The image ID is logged, so the run that built it can remove it.
func buildRelayClients(ctx context.Context, t *testing.T) {
	t.Helper()
	for _, bin := range []string{"docker", "kind", "go"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is required to build the fixture", bin)
		}
	}
	root := moduleRoot(t)
	dir := filepath.Join(root, "testdata", "relayclients")
	arch, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker version: %v", err)
	}
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", filepath.Join(dir, "goreader"), "./testdata/relayclients/goclient")
	build.Dir = root
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0", "GOFLAGS=")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile the Go reader: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, "goreader")) })
	// Its Maven downloads from CI's maven-downloads context when there is
	// one (#2916), and the build's whole log on a failure, Maven's
	// transfers included, so a refusal names its HTTP status (main run
	// 49209574142's said only "exit code: 1").
	iid := filepath.Join(t.TempDir(), "iid")
	args := append([]string{"build", "--progress=plain", "--iidfile", iid}, mavenDownloadsArgs("relayclients")...)
	if b, err := exec.CommandContext(ctx, "docker", append(args, "-t", relayClientsImage, dir)...).CombinedOutput(); err != nil {
		t.Fatalf("build the relay clients image: %v\n%s", err, lastLines(string(b), 80))
	}
	id, err := os.ReadFile(iid)
	if err != nil {
		t.Fatalf("the relay clients image's ID: %v", err)
	}
	t.Logf("built %s: %s", relayClientsImage, strings.TrimSpace(string(id)))
}

// relayClientArgs are each official client's command in the image, after
// strip.sh, which drops every *_EMULATOR_HOST and CLOUDBURROW_* variable the
// instance injects.
var relayClientArgs = map[string][]string{
	"go":     {"/relay/goreader"},
	"python": {"/py/bin/python", "-I", "/relay/reader.py"},
	"java":   {"java", "-cp", "/relay/classes:/relay/lib/*", "Reader"},
}

// covers: google.cloud.run.v2.Services/CreateService
//
// TestRelayServesOfficialClientsByName2689 (#2689): Cloud Run services that
// build the official Cloud Storage client with no options, as on Google
// Cloud, in Go (cloud.google.com/go/storage), Python (google-cloud-storage)
// and Java (google-cloud-storage), with no emulator variable and no
// CLOUDBURROW_* endpoint in their environment, read an object this test
// wrote. Their only route is storage.googleapis.com by name: the cluster's
// DNS answers it with the shared Google API relay, which serves it from
// this instance's Cloud Storage under a certificate of its own CA. Each
// client trusts that CA only through what internal/workloadca gives the
// pod: Go through SSL_CERT_FILE, Python's requests through
// REQUESTS_CA_BUNDLE, and the JDK through the PKCS#12 trust store
// JAVA_TOOL_OPTIONS names, so the Java read proves a real JDK loads it.
func TestRelayServesOfficialClientsByName2689(t *testing.T) {
	h := New(t)
	// The run shard serves Cloud Storage as RUN_STORAGE (main run
	// 49172733506: under the shared name alone it skipped in every shard).
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	c := runClient(t, h)
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if kubeconfig == "" || cluster == "" {
		t.Skipf("%s and CLOUDBURROW_TEST_CLUSTER are required to load the fixture", envKubeconfig)
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	// The relay is published in the cluster: without it nothing answers
	// storage.googleapis.com, and the test would only prove a failure.
	relayIP, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig, "--context", "kind-"+cluster,
		"-n", "cloudburrow", "get", "svc", "cloudburrow-host-googleapis", "-o", "jsonpath={.spec.clusterIP}").CombinedOutput()
	if err != nil || strings.TrimSpace(string(relayIP)) == "" {
		t.Fatalf("the Google API relay's Service is not in the cluster: %v\n%s", err, relayIP)
	}

	sc := storageClient(t, h)
	bkt := fmt.Sprintf("%s-relay-%d", h.Project(), time.Now().UnixNano()%1e6)
	if err := sc.Bucket(bkt).Create(ctx, h.Project(), nil); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	const object, content = "relay.txt", "served-by-name-2689"
	w := sc.Bucket(bkt).Object(object).NewWriter(ctx)
	_, _ = io.WriteString(w, content)
	if err := w.Close(); err != nil {
		t.Fatalf("write %s: %v", object, err)
	}
	t.Cleanup(func() {
		_ = sc.Bucket(bkt).Object(object).Delete(context.Background())
		_ = sc.Bucket(bkt).Delete(context.Background())
	})

	loadRelayClients(ctx, t, cluster)
	base := ingress(t)

	var wg sync.WaitGroup
	for _, lang := range []string{"go", "python", "java"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := "relay-storage-" + lang
			name := runParent(h) + "/services/" + id
			op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id, Service: &runpb.Service{
				Template: &runpb.RevisionTemplate{
					Containers: []*runpb.Container{{
						Image:   relayClientsImage,
						Command: []string{"/relay/strip.sh"},
						Args:    relayClientArgs[lang],
						Env: []*runpb.EnvVar{
							{Name: "CB_BUCKET", Values: &runpb.EnvVar_Value{Value: bkt}},
							{Name: "CB_OBJECT", Values: &runpb.EnvVar_Value{Value: object}},
						},
						Resources: &runpb.ResourceRequirements{Limits: map[string]string{"cpu": "1", "memory": "1Gi"}},
					}}}}})
			if err != nil {
				t.Errorf("%s: CreateService: %v", lang, err)
				return
			}
			t.Cleanup(func() { _, _ = c.DeleteService(h.Context(), &runpb.DeleteServiceRequest{Name: name}) })
			svc, err := waitLRO(ctx, op)
			if err != nil {
				t.Errorf("%s: create: %v", lang, err)
				return
			}
			got, code := relayClientRead(ctx, base, hostOf(t, svc.GetUri()))
			t.Logf("%s: %d %s", lang, code, got)
			if code != http.StatusOK || !strings.HasPrefix(got, "OK "+lang+" ") || !strings.HasSuffix(got, "content="+content) {
				t.Errorf("the official %s client did not read gs://%s/%s by name through the relay: %d %q", lang, bkt, object, code, got)
			}
			switch lang {
			case "go":
				if !strings.Contains(got, "issuer=CloudBurrow_Google_API_relay_CA ") {
					t.Errorf("storage.googleapis.com did not present the relay's certificate to the Go service: %q", got)
				}
			case "java":
				if !strings.Contains(got, "truststore=/etc/cloudburrow/googleapis-ca/truststore.p12 ") {
					t.Errorf("the JDK did not run with the relay's trust store: %q", got)
				}
			}
		}()
	}
	wg.Wait()
}

// relayClientRead GETs the service through the Knative gateway until its
// answer is the client's (a cold start answers 503 first), and returns it.
func relayClientRead(ctx context.Context, base, host string) (string, int) {
	hc := &http.Client{Timeout: 90 * time.Second}
	last, code := "", 0
	for deadline := time.Now().Add(4 * time.Minute); time.Now().Before(deadline) && ctx.Err() == nil; time.Sleep(3 * time.Second) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/", nil)
		req.Host = host
		resp, err := hc.Do(req)
		if err != nil {
			last = err.Error()
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		last, code = strings.TrimSpace(string(b)), resp.StatusCode
		if strings.HasPrefix(last, "OK ") || strings.HasPrefix(last, "ERR ") {
			return last, code
		}
	}
	return last, code
}

// covers: google.container.v1.ClusterManager/CreateCluster
//
// TestRelayServesOfficialClientsByNameOnGKE2689 (#2689): the same three
// official Cloud Storage clients, as pods of a Kubernetes Engine cluster
// with nothing of their own to trust the relay: the cluster's
// MutatingAdmissionPolicy (workloadca.Policy, Kubernetes 1.36) gives each
// pod the relay CA's ConfigMap, which the instance copies into every
// namespace, and the variables, so each reads, by name at
// storage.googleapis.com, an object this test wrote. The cluster's DNS
// answers the name with its own Service for the relay.
func TestRelayServesOfficialClientsByNameOnGKE2689(t *testing.T) {
	h := New(t)
	// The run shard's names for Cloud Storage and Kubernetes Engine, as
	// TestRelayServesOfficialClientsByName2689's.
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_GKE", EnvGKE)
	g, _ := gkeClients(t, h)
	for _, bin := range []string{"kubectl", "docker"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is required", bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	project, zone := h.Project(), "us-central1-a"
	parent := "projects/" + project + "/locations/" + zone
	const cl = "relay-ca-gke"
	sc := storageClient(t, h)
	bkt := fmt.Sprintf("%s-relaygke-%d", project, time.Now().UnixNano()%1e6)
	if err := sc.Bucket(bkt).Create(ctx, project, nil); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	const object, content = "relay.txt", "served-by-name-on-gke-2689"
	w := sc.Bucket(bkt).Object(object).NewWriter(ctx)
	_, _ = io.WriteString(w, content)
	if err := w.Close(); err != nil {
		t.Fatalf("write %s: %v", object, err)
	}
	t.Cleanup(func() {
		_ = sc.Bucket(bkt).Object(object).Delete(context.Background())
		_ = sc.Bucket(bkt).Delete(context.Background())
	})
	buildRelayClients(ctx, t)

	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cl, InitialNodeCount: 1,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
	}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() { gkeDeleteCluster(t, g, project, zone, cl) })
	gkeWait(t, g, project, zone, op)
	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/" + cl})
	if err != nil {
		t.Fatalf("GetCluster: %v", err)
	}
	t.Logf("cluster %s at %s", cl, c.GetCurrentMasterVersion())
	kc := gkeKubeconfig(t, c)
	kubectl := func(stdin string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kc}, args...)...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	// The image, into each of the cluster's nodes (kind node containers).
	for _, node := range gkeNodes(t, kc, "default-pool") {
		save := exec.CommandContext(ctx, "docker", "save", relayClientsImage)
		imp := exec.CommandContext(ctx, "docker", "exec", "-i", node, "ctr", "-n", "k8s.io", "images", "import", "-")
		var out bytes.Buffer
		pipe, _ := save.StdoutPipe()
		imp.Stdin, imp.Stdout, imp.Stderr = pipe, &out, &out
		if err := save.Start(); err != nil {
			t.Fatal(err)
		}
		if err := imp.Run(); err != nil || save.Wait() != nil {
			t.Fatalf("load the image into %s: %v\n%s", node, err, out.String())
		}
	}
	// The instance puts the policy and the ConfigMap in place; a server-side
	// dry run shows when the API server applies the policy.
	probe := `apiVersion: v1
kind: Pod
metadata: {name: relay-ca-probe, namespace: default}
spec:
  containers: [{name: probe, image: probe}]
`
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(3 * time.Second) {
		out, err := kubectl(probe, "create", "--dry-run=server", "-o", "json", "-f", "-")
		if err == nil && strings.Contains(out, "/etc/cloudburrow/googleapis-ca/truststore.p12") {
			break
		}
		if time.Now().After(deadline) {
			pol, _ := kubectl("", "get", "mutatingadmissionpolicies,configmaps", "-A", "--field-selector", "metadata.name=cloudburrow-googleapis-ca")
			t.Fatalf("no pod of the cluster is given the relay's CA after 3 minutes:\n%s\n%s", pol, out)
		}
	}
	for _, lang := range []string{"go", "python", "java"} {
		args := `["` + strings.Join(relayClientArgs[lang], `", "`) + `"]`
		pod := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: relay-%[1]s, namespace: default}
spec:
  restartPolicy: Never
  containers:
  - name: reader
    image: %[2]s
    imagePullPolicy: Never
    command: ["/relay/strip.sh"]
    args: %[3]s
    env:
    - {name: CB_ONCE, value: "1"}
    - {name: CB_BUCKET, value: %[4]q}
    - {name: CB_OBJECT, value: %[5]q}
`, lang, relayClientsImage, args, bkt, object)
		if out, err := kubectl(pod, "apply", "-f", "-"); err != nil {
			t.Fatalf("create the %s pod: %v\n%s", lang, err, out)
		}
	}
	for _, lang := range []string{"go", "python", "java"} {
		phase := ""
		for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(2 * time.Second) {
			phase, _ = kubectl("", "get", "pod", "relay-"+lang, "-o", "jsonpath={.status.phase}")
			if phase == "Succeeded" || phase == "Failed" || time.Now().After(deadline) {
				break
			}
		}
		logs, _ := kubectl("", "logs", "relay-"+lang)
		got := linePrefixed(logs, "RESULT ")
		t.Logf("%s (%s): %s", lang, phase, got)
		if phase != "Succeeded" || !strings.HasPrefix(got, "RESULT OK "+lang+" ") || !strings.HasSuffix(got, "content="+content) {
			t.Errorf("the official %s client on Kubernetes Engine did not read gs://%s/%s by name: %s\n%s", lang, bkt, object, phase, logs)
		}
	}
}

// TestConsoleTerminalGcloudByNameThroughTheRelay2689 (#2689): in the
// console's terminal, gcloud with its Cloud Storage override removed
// reaches storage.googleapis.com by name, so the cluster's DNS hands it to
// the shared Google API relay, which serves this instance's Cloud Storage.
// gcloud trusts the relay's CA only through
// CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE, which the terminal's pod is given
// (internal/workloadca), and reads an object the official Go client wrote.
func TestConsoleTerminalGcloudByNameThroughTheRelay2689(t *testing.T) {
	h := New(t)
	addr := consoleAddr(t, h)
	sc := storageClient(t, h)
	bkt := bucket(t, h, sc).BucketName()
	const object, content = "relay-terminal.txt", "gcloud-by-name-2689"
	ctx := h.Context()
	w := sc.Bucket(bkt).Object(object).NewWriter(ctx)
	_, _ = io.WriteString(w, content)
	if err := w.Close(); err != nil {
		t.Fatalf("write %s: %v", object, err)
	}
	t.Cleanup(func() { _ = sc.Bucket(bkt).Object(object).Delete(context.Background()) })

	term := openConsoleTerminal(t, addr, h.Project())
	term.untilFrom(0, regexp.MustCompile(`cloudburrow \(`+regexp.QuoteMeta(h.Project())+`\):`), time.Minute)
	if out, code := term.run(`echo "ca=$CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE"; test -s "$CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE"`, time.Minute); code != 0 ||
		!strings.Contains(out, "ca=/etc/cloudburrow/googleapis-ca/bundle.pem") {
		t.Fatalf("the terminal does not trust the relay's CA: exit %d", code)
	}
	out, code := term.run("env -u CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGE gcloud storage cat gs://"+bkt+"/"+object, 3*time.Minute)
	if code != 0 || !strings.Contains(out, content) {
		t.Errorf("gcloud storage cat by name through the relay: exit %d; want %q", code, content)
	}
	// And the name is the relay's: its certificate, verified by Python's
	// ssl through SSL_CERT_FILE.
	out, _ = term.run(`python3 -c 'import ssl,socket; c=ssl.create_default_context().wrap_socket(socket.create_connection(("storage.googleapis.com",443)),server_hostname="storage.googleapis.com"); print("issuer="+dict(x[0] for x in c.getpeercert()["issuer"])["commonName"])'`, time.Minute)
	if !strings.Contains(out, "issuer=CloudBurrow Google API relay CA") {
		t.Errorf("storage.googleapis.com from the terminal is not the relay's certificate")
	}
}
