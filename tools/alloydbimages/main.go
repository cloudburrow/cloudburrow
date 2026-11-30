// Command alloydbimages builds the images AlloyDB's PostgreSQL-engine
// servers run, ahead of an instance: each version's extensions image
// (components.AlloyDBExtBuild, #2302) and its PostGIS image over that
// (components.AlloyDBPostGISBuild, #2310), with the tags, Dockerfiles and
// build arguments the CLI uses, so an instance that finds one built loads
// it into its cluster instead of building it.
//
//	go run ./tools/alloydbimages -versions POSTGRES_18 -save "$RUNNER_TEMP/alloydb-18.tar"
//
// A version's PostGIS image takes about 1.5 minutes to build on an
// M-series Mac and several on a CI runner, which an instance's first server
// of that version would otherwise wait for; CI builds each version once a
// run, a job each, and its AlloyDB parts load them (docs/ci.md, "No job
// over 15 minutes"). The images are built for this machine's Docker
// platform. PostGIS and pgRouting are GPL: they are compiled from their
// upstream sources into the local image, and nothing of them is written
// to this repository.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

func main() {
	versions := flag.String("versions", "POSTGRES_14,POSTGRES_15,POSTGRES_16,POSTGRES_17,POSTGRES_18", "comma-separated database versions")
	save := flag.String("save", "", "write the built images to this file with docker save")
	flag.Parse()
	ctx := context.Background()
	var tags []string
	for _, v := range strings.Split(*versions, ",") {
		v = strings.TrimSpace(v)
		ext, args, ok := components.AlloyDBExtBuild(v)
		if !ok {
			fail("%s has no extensions image", v)
		}
		build(ctx, ext, args, components.AlloyDBExtDockerfile)
		gis, args, ok := components.AlloyDBPostGISBuild(v, ext)
		if !ok {
			fail("%s has no PostGIS image", v)
		}
		build(ctx, gis, args, components.AlloyDBPostGISDockerfile)
		tags = append(tags, ext, gis)
	}
	if *save != "" {
		cmd := exec.CommandContext(ctx, "docker", append([]string{"save", "-o", *save}, tags...)...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fail("docker save: %v", err)
		}
	}
	for _, t := range tags {
		fmt.Println(t)
	}
}

// build builds tag from dockerfile with args unless it is built.
func build(ctx context.Context, tag string, args []string, dockerfile string) {
	if exec.CommandContext(ctx, "docker", "image", "inspect", tag).Run() == nil {
		fmt.Fprintf(os.Stderr, "%s is built\n", tag)
		return
	}
	a := []string{"build", "-t", tag}
	for _, x := range args {
		a = append(a, "--build-arg", x)
	}
	cmd := exec.CommandContext(ctx, "docker", append(a, "-")...)
	cmd.Stdin = strings.NewReader(dockerfile)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		fail("docker build %s: %v", tag, err)
	}
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "alloydbimages: "+format+"\n", a...)
	os.Exit(1)
}
