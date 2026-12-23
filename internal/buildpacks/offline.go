package buildpacks

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

// Offline builds (#2696). Google's builder installs each language runtime
// during the build: with no other setting, from dl.google.com/runtimes
// (Go from dl.google.com/go, its version from go.dev). Its own Trusted
// Partner Cloud settings (GoogleCloudPlatform/buildpacks pkg/tpc,
// pkg/runtime/install.go) point that install at another registry instead:
// GOOGLE_TPC_TARBALL_PROJECT and GOOGLE_TPC_HOSTNAME name it, and with
// GOOGLE_RUNTIME_IMAGE_REGION set the builder lists the runtime's versions
// there too (HOST/PROJECT/runtimes-OS/RUNTIME, tagged by version) and
// pulls the newest that matches. `up --offline` sets them to the build's
// own registry, into which it pushes the runtime images below from the
// offline cache (prefetch's buildpacks group): the build reaches nothing
// outside the machine.

// RuntimeOS is the OS both builders' stacks (google-22, google-gae-22)
// install runtimes for.
const RuntimeOS = "ubuntu2204"

// TPCProject is the project path the build's registry holds the runtimes
// under (GOOGLE_TPC_TARBALL_PROJECT).
const TPCProject = "cloudburrow"

// RuntimeImage is one language runtime the builder installs: the
// gae-runtimes image of its version, pinned by digest, which an offline
// build finds in its registry as REGISTRY/cloudburrow/runtimes-ubuntu2204/
// Runtime:Version.
type RuntimeImage struct {
	// Runtime is the builder's name for it (its Artifact Registry
	// repository), such as "nodejs" or "canonicaljdk".
	Runtime string
	// Version is the tag the builder resolves its constraint against.
	Version string
	// Image is the pinned image, or for Go the image this CLI builds from
	// the pinned Go release (GoRuntimeImage).
	Image string
	// Languages are the Detect runtimes whose builds install it.
	Languages []string
}

// RuntimeImages are the runtimes an offline build installs: for each
// language the newest release of the version the builder picks when the
// source names none (Node.js 22, Python 3.13, PHP 8.4, Ruby 3.4, Java 21
// from Canonical's JDK, the .NET 8 SDK and ASP.NET Core runtime), read
// from the builder's own logs, and Go 1.27, as of the pinned builder.
// Recorded in dependencies.json; re-resolve them with the builder. A
// source that asks for another version (GOOGLE_RUNTIME_VERSION, engines in
// package.json, .python-version, ...) is refused offline by the builder,
// which names the constraint and the versions it found.
var RuntimeImages = []RuntimeImage{
	{Runtime: "nodejs", Version: "22.24.0", Languages: []string{"nodejs", "ruby"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/nodejs@sha256:502629ab06ef40e31d75c4d695211abfd4f6ac8703f042ca3b63cd4cab956607"},
	{Runtime: "python", Version: "3.13.18", Languages: []string{"python"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/python@sha256:8e141e130355f061b7c0235ef5a9ac94deb68a75a2d579d54ea7f3ff8c499195"},
	{Runtime: "php", Version: "8.4.28", Languages: []string{"php"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/php@sha256:5b00a5c09520cef77a499d4d06f2a6cfa06b8d281ae674702513ff998167ca03"},
	{Runtime: "ruby", Version: "3.4.13", Languages: []string{"ruby"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/ruby@sha256:b35fcb6548855339c07fb144088ebaba342dde1d94010f49e7e1084f78d584ba"},
	{Runtime: "canonicaljdk", Version: "21.0.13_1.2-1-22.04.1-Ubuntu", Languages: []string{"java"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/canonicaljdk@sha256:e83368b508a3c613f393d1d4b0a242522bd95b5d07a3fc969fdb77d379d7b9c8"},
	{Runtime: "dotnetsdk", Version: "8.0.428", Languages: []string{"dotnet"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/dotnetsdk@sha256:1e0cc6995c9c4e70eabc0337d34c6986ff0f89323116030422472bf4e32f6fa6"},
	{Runtime: "aspnetcore", Version: "8.0.34", Languages: []string{"dotnet"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/aspnetcore@sha256:12b7364e941c37cb1689465f5df627fa828f14ce2665df4219c230a09f483e84"},
	// The ASP.NET Core runtime a net8.0 project's runtimeconfig names,
	// 8.0.0, which the builder installs at exactly that version (#2759:
	// "Using exact version 8.0.0", read from an offline build's log).
	{Runtime: "aspnetcore", Version: "8.0.0", Languages: []string{"dotnet"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/aspnetcore@sha256:0dc8f96aaf974e5564e19d1cab22cdb42246a55caefeda5f2683e090259145d5"},
	// nginx, which a PHP app's build installs to serve it with php-fpm
	// (google.utils.nginx, "^1.21.6"): the newest release (#2759).
	{Runtime: "nginx", Version: "1.31.10", Languages: []string{"php"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/nginx@sha256:0d3afb77a35452bfb68de25135b35cd8592b9a9e12fb2d180daa4c55eb8d2bef"},
	// pid1, which the same buildpack installs to start nginx and
	// php-fpm ("^1.0.0"): the newest release (#2759).
	{Runtime: "pid1", Version: "1.0.9", Languages: []string{"php"},
		Image: "us-docker.pkg.dev/gae-runtimes/runtimes-ubuntu2204/pid1@sha256:84b989706c3e43885e174a2a4ccb91506b52a65b7fb06c624e0b8a84d7906a5a"},
	{Runtime: "golang", Version: GoVersion, Languages: []string{"go"}, Image: GoRuntimeImage()},
}

// Go has no gae-runtimes image: the builder downloads the release from
// dl.google.com/go, after asking go.dev for the newest 1.27. An offline
// build pins the version (GOOGLE_GO_VERSION) and installs it from this
// image, which prefetch builds (GoRuntimeDockerfile) from the release as
// Docker's official golang image carries it, unpacked in /usr/local/go:
// one layer holding the release's tree at its root, as the builder
// unpacks a runtime image (nothing to strip). Docker pulls it; this CLI
// sends no request to a Google host (internal/egress).
const (
	GoVersion = "1.27.5"
	// GoBuildImage is Docker's official golang image of GoVersion,
	// pinned by its index digest; the runtime image takes its
	// linux/amd64 /usr/local/go.
	GoBuildImage = "golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb"
)

// GoRuntimeImage is the tag of the Go runtime image this CLI builds.
func GoRuntimeImage() string {
	return "cloudburrow-buildpacks-go:" + GoVersion + "-" + strings.TrimPrefix(GoBuildImage, "golang:"+GoVersion+"@sha256:")[:12]
}

// RuntimesFor are the runtime images a build of the detected language
// installs; every one when the language is unknown (empty) or several.
func RuntimesFor(languages ...string) []RuntimeImage {
	var out []RuntimeImage
	for _, r := range RuntimeImages {
		if len(languages) != 1 || languages[0] == "" {
			out = append(out, r)
			continue
		}
		for _, l := range r.Languages {
			if l == languages[0] {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// RuntimeRef is where an offline build's registry holds r.
func RuntimeRef(registry string, r RuntimeImage) string {
	return fmt.Sprintf("%s/%s/runtimes-%s/%s:%s", registry, TPCProject, RuntimeOS, r.Runtime, r.Version)
}

// OfflineEnv is the build environment that makes the builder install
// runtimes from registry (an insecure, loopback one, which the builder's
// registry client reaches over HTTP) rather than from Google: env is the
// build's own, whose Go version it keeps when set.
func OfflineEnv(registry string, env map[string]string) map[string]string {
	out := map[string]string{
		"GOOGLE_TPC_TARBALL_PROJECT":  TPCProject,
		"GOOGLE_TPC_HOSTNAME":         registry,
		"GOOGLE_RUNTIME_IMAGE_REGION": "local",
	}
	// The builder resolves a Go constraint against go.dev; an exact
	// version it takes as it is.
	if env["GOOGLE_GO_VERSION"] == "" && env["GOOGLE_RUNTIME_VERSION"] == "" {
		out["GOOGLE_GO_VERSION"] = GoVersion
	}
	return out
}

// GoRuntimeDockerfile builds GoRuntimeImage: GoBuildImage's Go tree, in
// one layer, at the root of an image of nothing else.
func GoRuntimeDockerfile() string {
	return "FROM " + GoBuildImage + " AS go\nFROM scratch\nCOPY --from=go /usr/local/go/ /\n"
}

// BuildGoRuntime builds GoRuntimeImage for the builder's platform.
func BuildGoRuntime(ctx context.Context, out io.Writer) error {
	cmd := hostdocker.CommandContext(ctx, "docker", "build", "--platform", BuilderPlatform, "-t", GoRuntimeImage(), "-")
	cmd.Stdin = strings.NewReader(GoRuntimeDockerfile())
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build %s: %w", GoRuntimeImage(), err)
	}
	return nil
}

// RuntimeImageRefs are every runtime image's reference, sorted.
func RuntimeImageRefs() []string {
	out := make([]string, 0, len(RuntimeImages))
	for _, r := range RuntimeImages {
		out = append(out, r.Image)
	}
	sort.Strings(out)
	return out
}
