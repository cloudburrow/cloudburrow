//go:build compat

package compat

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
)

// localImage3297Server is the image's whole program: an HTTP server on
// $PORT that answers with a marker, built from the standard library alone
// so the image is FROM scratch and nothing is pulled.
const localImage3297Server = `package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "local-image-3297") })
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	_ = http.ListenAndServe(":"+port, nil)
}
`

// buildLocalImage3297 builds ref in the host's Docker, for the Docker
// daemon's architecture (the kind node's), and removes it by its ID when
// the test ends, with every tag the run gave it (the dev.local one too).
func buildLocalImage3297(t *testing.T, ctx context.Context, ref string) {
	t.Helper()
	arch, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("read the Docker daemon's architecture: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(localImage3297Server), 0o644); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", filepath.Join(dir, "server"), filepath.Join(dir, "main.go"))
	build.Dir = dir
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0", "GO111MODULE=off")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile the server: %v\n%s", err, b)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nCOPY server /server\nENTRYPOINT [\"/server\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	iid := filepath.Join(dir, "iid")
	if b, err := exec.CommandContext(ctx, "docker", "build", "--iidfile", iid, "-t", ref, dir).CombinedOutput(); err != nil {
		t.Fatalf("docker build %s: %v\n%s", ref, err, b)
	}
	id, err := os.ReadFile(iid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", strings.TrimSpace(string(id))).Run() })
}

// covers: google.cloud.run.v2.Services/CreateService
//
// TestRunServiceFromLocalImage3297 is #3297's repro: a service created
// through the official v2 client with a bare locally built image
// (name:tag) runs it. CloudBurrow loads it into the node as
// dev.local/name:tag before the revision starts, so the operation
// completes with the service Ready and it answers through the ingress;
// before, the pod waited in ErrImageNeverPull and the operation never
// completed. An image that exists nowhere fails the operation with
// "Image '...' not found" instead of hanging.
func TestRunServiceFromLocalImage3297(t *testing.T) {
	for _, bin := range []string{"docker", "go"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is required to build the local image", bin)
		}
	}
	h := New(t)
	c := runClient(t, h)
	ctx := runWait(t)
	const ref = "cb-localimage-3297:v1"
	buildLocalImage3297(t, ctx, ref)

	id := "compat-localimage"
	name := runParent(h) + "/services/" + id
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: id,
		Service: &runpb.Service{Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{Image: ref}}}}})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: name}) })
	svc, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("waiting for the service from the local image: %v", err)
	}
	if s := svc.GetTerminalCondition().GetState(); s != runpb.Condition_CONDITION_SUCCEEDED {
		t.Fatalf("terminal condition = %v (%s), want SUCCEEDED", s, svc.GetTerminalCondition().GetMessage())
	}
	if code, body := functionRequest(t, ingress(t), hostOf(t, svc.GetUri()), "", nil); code != http.StatusOK || !strings.Contains(body, "local-image-3297") {
		t.Errorf("GET the service = %d %q, want 200 from the local image", code, body)
	}
	// The API reports the image as sent, not the dev.local reference the
	// cluster runs (#3327), on the operation's service, Get and the
	// serving revision.
	if im := svc.GetTemplate().GetContainers()[0].GetImage(); im != ref {
		t.Errorf("the operation's service image = %q, want %q as sent (#3327)", im, ref)
	}
	if got, err := c.GetService(ctx, &runpb.GetServiceRequest{Name: name}); err != nil {
		t.Errorf("GetService: %v", err)
	} else if im := got.GetTemplate().GetContainers()[0].GetImage(); im != ref {
		t.Errorf("GetService image = %q, want %q as sent (#3327)", im, ref)
	}
	rc, err := run.NewRevisionsClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	if rev, err := rc.GetRevision(ctx, &runpb.GetRevisionRequest{Name: svc.GetLatestReadyRevision()}); err != nil {
		t.Errorf("GetRevision: %v", err)
	} else if im := rev.GetContainers()[0].GetImage(); im != ref {
		t.Errorf("revision image = %q, want %q as sent (#3327)", im, ref)
	}

	// An image neither the host nor the nodes have: the operation fails
	// with the reason, and no service is left waiting.
	missing := "compat-localimage-missing"
	mop, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: runParent(h), ServiceId: missing,
		Service: &runpb.Service{Template: &runpb.RevisionTemplate{Containers: []*runpb.Container{{Image: "cb-localimage-3297-absent:v1"}}}}})
	if err != nil {
		t.Fatalf("CreateService of a missing image: %v, want a failed operation", err)
	}
	t.Cleanup(func() {
		_, _ = c.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: runParent(h) + "/services/" + missing})
	})
	if _, err := waitLRO(ctx, mop); err == nil || !strings.Contains(err.Error(), "Image 'cb-localimage-3297-absent:v1' not found") {
		t.Errorf("the missing image's operation = %v, want Image '...' not found", err)
	}
}
