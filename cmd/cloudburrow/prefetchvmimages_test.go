package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/vmimages"
)

// fakeVMDocker puts a docker on PATH that has no image until `docker
// load` ran, records each call in calls, and fails every `docker build`.
func fakeVMDocker(t *testing.T) (calls string) {
	t.Helper()
	bin := t.TempDir()
	calls = filepath.Join(bin, "calls")
	loaded := filepath.Join(bin, "loaded")
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> '" + calls + "'\n" +
		"case \"$1\" in\n" +
		"  load) : > '" + loaded + "'; exit 0 ;;\n" +
		"  image) [ -f '" + loaded + "' ] && { echo sha256:0; exit 0; }; exit 1 ;;\n" +
		"  *) echo 'fake docker: unexpected call' >&2; exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// TestPrefetchLoadsSavedVMImages: prefetch stores a Compute Engine
// public image saved under CLOUDBURROW_VM_IMAGES (CI's vm-images job) by
// loading it, not by building it again from the distribution's mirrors
// (main run 49075073682: instance-images' rocky-linux-9 build ran past
// every attempt at 3-10 kB/s).
func TestPrefetchLoadsSavedVMImages(t *testing.T) {
	calls := fakeVMDocker(t)
	img := compute.PublicImages[len(compute.PublicImages)-1]
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, img.Family+".tar"), []byte("saved"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(vmimages.DirEnv, dir)
	var out strings.Builder
	built, err := buildOnDemand(context.Background(), img.ImageRef(), &out)
	if !built || err != nil {
		t.Fatalf("buildOnDemand(%s) = %v, %v; want stored, nil; output:\n%s", img.ImageRef(), built, err, out.String())
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "load -q -i "+filepath.Join(dir, img.Family+".tar")) {
		t.Errorf("docker calls %q: no load of the saved tar", got)
	}
	if strings.Contains(string(got), "build") {
		t.Errorf("docker calls %q: built the image it had loaded", got)
	}
	if !strings.Contains(out.String(), "loaded "+img.ImageRef()) {
		t.Errorf("output %q does not say it loaded %s", out.String(), img.ImageRef())
	}
}

// TestPrefetchBuildsAVMImageNotSaved: without the family's tar prefetch
// still builds the image (here the fake docker's build fails, and so does
// buildOnDemand, saying so).
func TestPrefetchBuildsAVMImageNotSaved(t *testing.T) {
	calls := fakeVMDocker(t)
	img := compute.PublicImages[0]
	t.Setenv(vmimages.DirEnv, t.TempDir())
	// Stopped while it waits to retry: one attempt is enough here.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var out strings.Builder
	built, err := buildOnDemand(ctx, img.ImageRef(), &out)
	if !built || err == nil {
		t.Fatalf("buildOnDemand(%s) = %v, %v; want a failed build", img.ImageRef(), built, err)
	}
	got, _ := os.ReadFile(calls)
	if !strings.Contains(string(got), "build ") || strings.Contains(string(got), "load ") {
		t.Errorf("docker calls %q: want a build and no load", got)
	}
	if !strings.Contains(out.String(), "building it") {
		t.Errorf("output %q does not say it is building the image", out.String())
	}
}
