//go:build upgrade

package upgrade

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	run "cloud.google.com/go/run/apiv2"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/iterator"
)

// A Cloud Run revision an older release deployed, across the upgrade
// (#3388). Releases before #3388 gave a revision's pods a
// GCE_METADATA_HOST whose first label was an unkeyed hash of the
// account's email, which this release no longer answers as a host: `up`
// points that alias at the node's relay instead, and the pods, unchanged,
// are told their account and minted its token. The upgrade must need
// nothing of the user: no redeploy, no new revision, the same traffic.
//
// The revision runs testdata/envprobe, whose /identity reads the account
// at its GCE_METADATA_HOST and at 169.254.169.254, an access token from
// application default credentials, and asks cloudburrow-host for a token,
// which it must be refused.

const (
	runIdentityService = "upgrade-identity"
	runIdentityImage   = "dev.local/cloudburrow-envprobe:upgrade"
	runIdentityRegion  = "us-central1"
)

// runIdentityAccount is the service account the revision runs as.
func runIdentityAccount(project string) string {
	return "upgrade-identity@" + project + ".iam.gserviceaccount.com"
}

// runIdentityInstance is what the seed and the check need of an instance
// beyond its env: its kubeconfig and its kind cluster's name.
type runIdentityInstance struct {
	instance
	kubeconfig, cluster string
}

func newRunIdentityInstance(in instance, stateDir, name string) runIdentityInstance {
	if stateDir == "" {
		home, _ := os.UserHomeDir()
		stateDir = filepath.Join(home, ".cloudburrow")
	}
	cluster := "cloudburrow"
	if name != "" && name != "cloudburrow" {
		cluster = "cloudburrow-" + name
	}
	return runIdentityInstance{instance: in, kubeconfig: filepath.Join(stateDir, name, "kubeconfig"), cluster: cluster}
}

func (in runIdentityInstance) runClient(ctx context.Context, t *testing.T) *run.ServicesClient {
	t.Helper()
	c, err := run.NewServicesClient(ctx, in.env.grpcOpts(t, in.env.need(t, "CLOUDBURROW_RUN_ENDPOINT"))...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// loadProbeImage builds testdata/<probe>'s image as image and loads it into
// the instance's cluster, and removes the image from this machine's Docker
// when the test ends (by the ID it built, never by name alone).
func (in runIdentityInstance) loadProbeImage(ctx context.Context, t *testing.T, probe, image string) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", filepath.Join(dir, probe), "./testdata/"+probe)
	build.Dir = root
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile %s: %v\n%s", probe, err, b)
	}
	df, err := os.ReadFile(filepath.Join(root, "testdata", probe, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), df, 0o644); err != nil {
		t.Fatal(err)
	}
	iid := filepath.Join(dir, "iid")
	if b, err := exec.CommandContext(ctx, "docker", "build", "--iidfile", iid, "-t", image, dir).CombinedOutput(); err != nil {
		t.Fatalf("build %s's image: %v\n%s", probe, err, b)
	}
	id, _ := os.ReadFile(iid)
	t.Logf("built %s %s", image, strings.TrimSpace(string(id)))
	t.Cleanup(func() {
		if id := strings.TrimSpace(string(id)); id != "" {
			_ = exec.Command("docker", "rmi", id).Run()
		}
	})
	if b, err := exec.CommandContext(ctx, "kind", "load", "docker-image", image, "--name", in.cluster).CombinedOutput(); err != nil {
		t.Fatalf("load %s into %s: %v\n%s", probe, in.cluster, err, b)
	}
}

// seedRunIdentity deploys the probe as runIdentityAccount and returns its
// ready revision's full name, once the revision has answered /identity as
// that account.
func (in runIdentityInstance) seedRunIdentity(ctx context.Context, t *testing.T) (string, error) {
	t.Helper()
	in.loadProbeImage(ctx, t, "envprobe", runIdentityImage)
	c := in.runClient(ctx, t)
	defer c.Close()
	parent := "projects/" + in.project + "/locations/" + runIdentityRegion
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: runIdentityService,
		Service: &runpb.Service{Template: &runpb.RevisionTemplate{ServiceAccount: runIdentityAccount(in.project),
			Containers: []*runpb.Container{{Image: runIdentityImage}}}}})
	if err != nil {
		return "", fmt.Errorf("CreateService: %w", err)
	}
	svc, err := op.Wait(ctx)
	if err != nil {
		return "", fmt.Errorf("the service never became ready: %w", err)
	}
	body, err := in.identity(ctx, t, svc.GetUri(), 3*time.Minute)
	if err != nil {
		return "", err
	}
	if e := identityField(body, "email"); e != runIdentityAccount(in.project) {
		return "", fmt.Errorf("before the upgrade, the revision was told %q, want %q: %s", e, runIdentityAccount(in.project), body)
	}
	return fullRevision(parent+"/services/"+runIdentityService, svc.GetLatestReadyRevision()), nil
}

// fullRevision is a revision's full resource name. A release before v1.0.2
// answered latestReadyRevision with the revision's ID alone; this one, as
// Google does, answers with the full name, which the check after the upgrade
// still wants exactly.
func fullRevision(service, revision string) string {
	if revision == "" || strings.Contains(revision, "/") {
		return revision
	}
	return service + "/revisions/" + revision
}

// sameRevision is the service name, whose revision must still be revision,
// the older release's: the upgrade made none.
func sameRevision(ctx context.Context, c *run.ServicesClient, name, revision string) (*runpb.Service, error) {
	svc, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil {
		return nil, fmt.Errorf("GetService: %w", err)
	}
	if svc.GetLatestReadyRevision() != revision || svc.GetLatestCreatedRevision() != revision {
		return nil, fmt.Errorf("the service's revisions are now %q (ready) and %q (created), want %q: the upgrade made a revision",
			svc.GetLatestReadyRevision(), svc.GetLatestCreatedRevision(), revision)
	}
	return svc, nil
}

// verifyRunIdentity checks the seeded service after the upgrade: the same
// revision, alone, serving all of the traffic, and its pods told their
// account at their GCE_METADATA_HOST and at 169.254.169.254, minted its
// token, and refused one at cloudburrow-host.
func (in runIdentityInstance) verifyRunIdentity(ctx context.Context, t *testing.T, revision string) error {
	t.Helper()
	c := in.runClient(ctx, t)
	defer c.Close()
	name := "projects/" + in.project + "/locations/" + runIdentityRegion + "/services/" + runIdentityService
	svc, err := sameRevision(ctx, c, name, revision)
	if err != nil {
		return err
	}
	for _, tt := range svc.GetTrafficStatuses() {
		if tt.GetPercent() != 0 && tt.GetPercent() != 100 {
			return fmt.Errorf("the traffic changed: %v", svc.GetTrafficStatuses())
		}
	}
	rc, err := run.NewRevisionsClient(ctx, in.env.grpcOpts(t, in.env.need(t, "CLOUDBURROW_RUN_ENDPOINT"))...)
	if err != nil {
		return err
	}
	defer rc.Close()
	var revs []string
	it := rc.ListRevisions(ctx, &runpb.ListRevisionsRequest{Parent: name})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return fmt.Errorf("ListRevisions: %w", err)
		}
		revs = append(revs, r.GetName())
	}
	if len(revs) != 1 || revs[0] != revision {
		return fmt.Errorf("revisions after the upgrade = %q, want %s alone", revs, revision)
	}
	// The pods of a node that restarted with the instance take a moment.
	body, err := in.identity(ctx, t, svc.GetUri(), 5*time.Minute)
	if err != nil {
		return err
	}
	want := runIdentityAccount(in.project)
	for _, k := range []string{"email", "id_token_email", "node_email"} {
		if e := identityField(body, k); e != want {
			return fmt.Errorf("after the upgrade, %s = %q, want %q: %s", k, e, want, body)
		}
	}
	if identityField(body, "access_token") != "local" {
		return fmt.Errorf("after the upgrade, no local access token: %s", body)
	}
	if r := identityField(body, "host_token"); r != "refused" {
		return fmt.Errorf("after the upgrade, cloudburrow-host answered the revision a token request: %s", r)
	}
	t.Logf("after the upgrade, revision %s: %s", revision, strings.TrimSpace(body))
	return nil
}

// identity GETs uri's /identity until the probe answers OK, or within.
func (in runIdentityInstance) identity(ctx context.Context, t *testing.T, uri string, within time.Duration) (string, error) {
	t.Helper()
	return in.request(ctx, http.MethodGet, uri, "/identity", "", within, func(b string) bool {
		return strings.Contains(b, "IDENTITY PROBE: OK")
	})
}

// request sends uri's service method path, through the Knative gateway,
// until it answers 200 with a body ok takes, or within.
func (in runIdentityInstance) request(ctx context.Context, method, uri, path, body string, within time.Duration, ok func(string) bool) (string, error) {
	base, stop, err := in.gateway(ctx)
	if err != nil {
		return "", err
	}
	defer stop()
	u, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(within)
	var last string
	for {
		req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Host = u.Host
		resp, err := (&http.Client{Timeout: 90 * time.Second}).Do(req)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			last = fmt.Sprintf("%d %s", resp.StatusCode, b)
			if resp.StatusCode == http.StatusOK && ok(string(b)) {
				return string(b), nil
			}
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return "", fmt.Errorf("the revision's %s %s never answered as it must: %s", method, path, last)
		}
		time.Sleep(3 * time.Second)
	}
}

// gateway port-forwards to the cluster's Knative gateway, as the compat
// harness reaches a service's URL.
func (in runIdentityInstance) gateway(ctx context.Context) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	pctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(pctx, "kubectl", "--kubeconfig", in.kubeconfig, "-n", "kourier-system",
		"port-forward", "svc/kourier-internal", fmt.Sprintf("%d:80", port))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, err
	}
	stop := func() { cancel(); _ = cmd.Wait() }
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for i := 0; i < 150; i++ {
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = c.Close()
			return "http://" + addr, stop, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	stop()
	return "", nil, fmt.Errorf("the port-forward to the Knative gateway never came up: %s", out.String())
}

// deleteRunIdentity removes the seeded service.
func (in runIdentityInstance) deleteRunIdentity(ctx context.Context, t *testing.T) {
	t.Helper()
	c := in.runClient(ctx, t)
	defer c.Close()
	op, err := c.DeleteService(ctx, &runpb.DeleteServiceRequest{
		Name: "projects/" + in.project + "/locations/" + runIdentityRegion + "/services/" + runIdentityService})
	if err == nil {
		_, _ = op.Wait(ctx)
	}
}

var identityFieldRE = map[string]*regexp.Regexp{}

// identityField is a key=value of the probe's line.
func identityField(body, k string) string {
	re, ok := identityFieldRE[k]
	if !ok {
		re = regexp.MustCompile(`(?:^| )` + k + `=(\S*)`)
		identityFieldRE[k] = re
	}
	m := re.FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return m[1]
}

// runningIdentity is running's instance, with what the identity seed and
// check need, for the tests below.
func runningIdentity(t *testing.T) runIdentityInstance {
	t.Helper()
	in := running(t)
	_, flags, _ := strings.Cut(os.Getenv("CLOUDBURROW_UPGRADE_RUNNING"), "|")
	args := strings.Fields(flags)
	var name, stateDir string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--name":
			name = args[i+1]
		case "--state-dir":
			stateDir = args[i+1]
		}
	}
	return newRunIdentityInstance(in, stateDir, name)
}

// TestSeedRunIdentityRunning and TestVerifyRunIdentityRunning are the
// Cloud Run seed and check of TestUpgradeFromOlderRelease, for an instance
// that is already running (as TestSeedRunning), for checking the upgrade
// of a revision by hand: seed with the older release, stop it, bring the
// same instance up with this one, and verify with the revision the seed
// logged (CLOUDBURROW_UPGRADE_REVISION). The check deletes the service.
func TestSeedRunIdentityRunning(t *testing.T) {
	in := runningIdentity(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	rev, err := in.seedRunIdentity(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("CLOUDBURROW_UPGRADE_REVISION=%s", rev)
}

func TestVerifyRunIdentityRunning(t *testing.T) {
	in := runningIdentity(t)
	rev := os.Getenv("CLOUDBURROW_UPGRADE_REVISION")
	if rev == "" {
		t.Skip("set CLOUDBURROW_UPGRADE_REVISION to the revision TestSeedRunIdentityRunning logged")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	defer in.deleteRunIdentity(ctx, t)
	if err := in.verifyRunIdentity(ctx, t, rev); err != nil {
		t.Fatal(err)
	}
}
