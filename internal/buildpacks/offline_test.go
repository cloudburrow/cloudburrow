package buildpacks

import (
	"slices"
	"strings"
	"testing"
)

// An offline build's environment sends the builder's runtime install to
// the build's registry, and pins Go unless the build pins a version
// (#2696).
func TestOfflineEnv2696(t *testing.T) {
	env := OfflineEnv("127.0.0.1:20001", nil)
	want := map[string]string{"GOOGLE_TPC_TARBALL_PROJECT": TPCProject, "GOOGLE_TPC_HOSTNAME": "127.0.0.1:20001",
		"GOOGLE_RUNTIME_IMAGE_REGION": "local", "GOOGLE_GO_VERSION": GoVersion}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
	for _, own := range []string{"GOOGLE_GO_VERSION", "GOOGLE_RUNTIME_VERSION"} {
		if _, ok := OfflineEnv("r", map[string]string{own: "1.26.1"})["GOOGLE_GO_VERSION"]; ok {
			t.Errorf("with %s set, OfflineEnv still pins GOOGLE_GO_VERSION", own)
		}
	}
	if got := RuntimeRef("127.0.0.1:20001", RuntimeImages[0]); got != "127.0.0.1:20001/cloudburrow/runtimes-ubuntu2204/nodejs:"+RuntimeImages[0].Version {
		t.Errorf("RuntimeRef = %s", got)
	}
}

// Each language's build gets its runtimes; an unknown one gets them all
// (#2696). Every runtime but Go's is pinned by digest.
func TestRuntimesFor2696(t *testing.T) {
	names := func(rs []RuntimeImage) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.Runtime)
		}
		return out
	}
	for lang, want := range map[string][]string{"go": {"golang"}, "nodejs": {"nodejs"}, "python": {"python"}, "java": {"canonicaljdk"},
		"dotnet": {"dotnetsdk", "aspnetcore", "aspnetcore"}, "ruby": {"nodejs", "ruby"}, "php": {"php", "nginx", "pid1"}} {
		if got := names(RuntimesFor(lang)); !slices.Equal(got, want) {
			t.Errorf("RuntimesFor(%s) = %v, want %v", lang, got, want)
		}
	}
	if len(RuntimesFor("")) != len(RuntimeImages) || len(RuntimesFor("go", "nodejs")) != len(RuntimeImages) {
		t.Error("an unknown language does not get every runtime")
	}
	for _, r := range RuntimeImages {
		if r.Runtime == "golang" {
			if r.Image != GoRuntimeImage() {
				t.Errorf("go's image is %s", r.Image)
			}
			continue
		}
		if !strings.HasPrefix(r.Image, "us-docker.pkg.dev/gae-runtimes/runtimes-"+RuntimeOS+"/"+r.Runtime+"@sha256:") {
			t.Errorf("%s is not its gae-runtimes image pinned by digest: %s", r.Runtime, r.Image)
		}
	}
}

// The Go runtime image is the pinned golang image's Go tree alone, at the
// root of its one layer, as the builder unpacks a runtime image in place
// (#2696).
func TestGoRuntimeDockerfile2696(t *testing.T) {
	want := "FROM golang:" + GoVersion + "@sha256:"
	if !strings.HasPrefix(GoRuntimeDockerfile(), want) || !strings.Contains(GoRuntimeDockerfile(), "\nFROM scratch\nCOPY --from=go /usr/local/go/ /\n") {
		t.Errorf("Dockerfile:\n%s", GoRuntimeDockerfile())
	}
	if !strings.HasPrefix(GoRuntimeImage(), "cloudburrow-buildpacks-go:"+GoVersion+"-") || len(GoRuntimeImage()) != len("cloudburrow-buildpacks-go:"+GoVersion+"-")+12 {
		t.Errorf("GoRuntimeImage = %s", GoRuntimeImage())
	}
}
