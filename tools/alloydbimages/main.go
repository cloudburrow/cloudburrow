// Command alloydbimages builds the images AlloyDB's PostgreSQL-engine
// servers run, ahead of an instance: each version's extensions image
// (components.AlloyDBExtBuild, #2302) and its PostGIS image over that
// (components.AlloyDBPostGISBuild, #2310), with the tags, Dockerfiles and
// build arguments the CLI uses, so an instance that finds one built loads
// it into its cluster instead of building it.
//
//	go run ./tools/alloydbimages -versions POSTGRES_18 -save "$RUNNER_TEMP/alloydb-18.tar"
//
// -stage ext builds only the extensions images and -stage postgis only the
// PostGIS images, over extensions images already built or loaded (it fails
// when one is missing); -stage all, the default, builds both. -save writes
// the images the stage leaves: ext the extensions images, postgis and all
// both.
//
// A version's extensions image takes about 1.5 minutes to build on an
// M-series Mac (#2302's and #2311's extensions) and its PostGIS image about
// 2, several times that on a CI runner, which an instance's first server of
// that version would otherwise wait for. CI builds each version's
// extensions image in one job and its PostGIS image in another that loads
// it, to keep each job well under 15 minutes, and its AlloyDB parts load
// them (docs/ci.md, "No job over 15 minutes"). The images are built for
// this machine's Docker platform. PostGIS and pgRouting are GPL: they are
// compiled from their upstream sources into the local image, and nothing
// of them is written to this repository.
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
	stage := flag.String("stage", "all", "ext (the extensions images), postgis (the PostGIS images over them) or all")
	flag.Parse()
	if *stage != "all" && *stage != "ext" && *stage != "postgis" {
		fail("-stage %q: want ext, postgis or all", *stage)
	}
	ctx := context.Background()
	var tags []string
	for _, v := range strings.Split(*versions, ",") {
		v = strings.TrimSpace(v)
		ext, args, ok := components.AlloyDBExtBuild(v)
		if !ok {
			fail("%s has no extensions image", v)
		}
		switch *stage {
		case "postgis":
			if !built(ctx, ext) {
				fail("%s's extensions image %s is not built or loaded (build it with -stage ext)", v, ext)
			}
		default:
			build(ctx, ext, args, components.AlloyDBExtDockerfile)
		}
		tags = append(tags, ext)
		if *stage == "ext" {
			continue
		}
		gis, args, ok := components.AlloyDBPostGISBuild(v, ext)
		if !ok {
			fail("%s has no PostGIS image", v)
		}
		build(ctx, gis, args, components.AlloyDBPostGISDockerfile)
		tags = append(tags, gis)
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

// built reports whether tag is an image in this machine's Docker.
func built(ctx context.Context, tag string) bool {
	return exec.CommandContext(ctx, "docker", "image", "inspect", tag).Run() == nil
}

// build builds tag from dockerfile with args unless it is built.
func build(ctx context.Context, tag string, args []string, dockerfile string) {
	if built(ctx, tag) {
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
