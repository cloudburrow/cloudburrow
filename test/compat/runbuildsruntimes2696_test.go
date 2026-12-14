//go:build compat

package compat

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"

	"github.com/cloudburrow/cloudburrow/internal/buildpacks"
)

// runtimeSources are sources Google's builder builds with each language's
// runtime alone: no dependency to download, so the build needs nothing
// past the runtime it installs (#2696).
var runtimeSources = map[string]map[string][]byte{
	"go": {
		"go.mod": []byte("module hello\n\ngo 1.24\n"),
		"main.go": []byte(`package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "built with go") })
	p := os.Getenv("PORT")
	if p == "" {
		p = "8080"
	}
	http.ListenAndServe(":"+p, nil)
}
`),
	},
	// No start script: Google's Node.js buildpack (pkg/nodejs/npm.go's
	// DefaultStartCommand) then runs `node index.js`, from "main". With a
	// start script it runs `npm run start`, and npm's update check looks
	// up registry.npmjs.org from the running function, which an offline
	// instance has no route to (#2759); nodejs-npm-start below covers
	// that path, online.
	"nodejs": {
		"package.json": []byte(`{"name":"hello","version":"1.0.0","main":"index.js"}` + "\n"),
		"index.js":     []byte("require('http').createServer((q, s) => s.end('built with nodejs')).listen(process.env.PORT || 8080);\n"),
	},
	// A start script: Google's buildpack starts the function with
	// `npm run start`. offline.yml's functions job leaves this subtest
	// out (see nodejs); functions.yml's online part runs it.
	"nodejs-npm-start": {
		"package.json": []byte(`{"name":"hello","version":"1.0.0","main":"index.js","scripts":{"start":"node index.js"}}` + "\n"),
		"index.js":     []byte("require('http').createServer((q, s) => s.end('built with nodejs-npm-start')).listen(process.env.PORT || 8080);\n"),
	},
	"python": {
		"requirements.txt": []byte(""),
		"Procfile":         []byte("web: python main.py\n"),
		"main.py": []byte(`import http.server, os


class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"built with python")

    # functionRequest calls a function with POST, as the Go and Node.js
    # sources answer any method (#2759: offline.yml's amd64 run got 501
    # "Unsupported method ('POST')" from a source with do_GET alone).
    do_POST = do_GET


http.server.HTTPServer(("", int(os.environ.get("PORT", "8080"))), H).serve_forever()
`),
	},
}

// covers: google.cloud.run.v2.Builds/SubmitBuild
//
// TestFunctionsSubmitBuildRuntimes2696 builds a Go, a Node.js (started
// with node, and with npm run start) and a Python source with buildpack_build through SubmitBuild. Google's builder
// installs each language's runtime during the build: online from Google,
// under `up --offline` from the offline cache (prefetch's buildpacks
// group), through the build's own registry, with no outside name
// resolvable (#2696). Where the nodes run the builder's platform, it
// deploys each image and reads its answer. Gated with the other source
// builds (functions.yml): it pulls Google's builder and needs pack.
func TestFunctionsSubmitBuildRuntimes2696(t *testing.T) {
	requireBuildTools(t)
	h := New(t)
	bc := buildsClient(t, h)
	rc := runClient(t, h)
	removeNewPackVolumes(t)
	for _, lang := range []string{"go", "nodejs", "nodejs-npm-start", "python"} {
		t.Run(lang, func(t *testing.T) {
			buildRuntimeSource(t, h.For(t), bc, rc, lang, runtimeSources[lang], "", "built with "+lang)
		})
	}
}

// buildRuntimeSource builds files with buildpack_build through SubmitBuild
// (a function's when target is set) and, where the nodes run the builder's
// platform, deploys the image and wants answer from GET /; elsewhere it
// wants the build to succeed and only the image's load into the cluster
// refused.
func buildRuntimeSource(t *testing.T, h *Harness, bc *run.BuildsClient, rc *run.ServicesClient, name string, files map[string][]byte, target, answer string) {
	t.Helper()
	deploy := runtime.GOARCH == strings.TrimPrefix(buildpacks.BuilderPlatform, "linux/")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	object := "rt-" + name + ".tgz"
	bucketName := uploadSource(ctx, t, h, object, sourceArchive(t, files))
	parent := runParent(h)
	id := "compat-rt-" + name
	imageURI := "us-central1-docker.pkg.dev/" + h.Project() + "/cloud-run-source-deploy/" + id + ":v1"
	resp, err := bc.SubmitBuild(ctx, &runpb.SubmitBuildRequest{
		Parent:    parent,
		Source:    &runpb.SubmitBuildRequest_StorageSource{StorageSource: &runpb.StorageSource{Bucket: bucketName, Object: object}},
		ImageUri:  imageURI,
		BuildType: &runpb.SubmitBuildRequest_BuildpackBuild{BuildpackBuild: &runpb.SubmitBuildRequest_BuildpacksBuild{FunctionTarget: target}},
	})
	if err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}
	done := waitBuild(ctx, t, bc, resp.GetBuildOperation())
	if !deploy {
		// The builder makes amd64 images only, which these nodes
		// cannot run: SubmitBuild fails, as it says, when it loads
		// the image the build published into the cluster, which
		// is after the build, and its runtime install, succeeded.
		// Any other failure is the build's.
		const loadRefused = "is amd64 but the cluster nodes are " + runtime.GOARCH
		if msg := done.GetError().GetMessage(); !strings.Contains(msg, loadRefused) {
			t.Fatalf("the %s build: %v; want it built, then refused by the %s cluster (%q)", name, done.GetError(), runtime.GOARCH, loadRefused)
		}
		t.Logf("built; not deployed: the builder makes %s images, and these nodes are %s", buildpacks.BuilderPlatform, runtime.GOARCH)
		return
	}
	if done.GetError() != nil {
		t.Fatalf("the %s build failed: %v", name, done.GetError())
	}
	svc := deployFunction(ctx, t, h, rc, id, imageURI)
	code, body := functionRequest(t, ingress(t), hostOf(t, svc.GetUri()), "", nil)
	if code != http.StatusOK || !strings.Contains(body, answer) {
		t.Errorf("POST / = %d %q; want %q", code, body, answer)
	}
}
