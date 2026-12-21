// Command alloydbimages builds the images AlloyDB's PostgreSQL-engine
// servers run, ahead of an instance: each version's extensions image
// (components.AlloyDBExtBuild, #2302), its PostGIS image over that
// (components.AlloyDBPostGISBuild, #2310) and its plv8 and rdkit image over
// that (components.AlloyDBPLV8RDKitBuild, #2315), built with RDKit's
// libraries' image (components.AlloyDBRDKitBuild), its pgAudit image
// over that (components.AlloyDBPgAuditBuildFrom, #2278, #3331), and its
// google_ml_integration images over the plv8 and rdkit image and over the
// pgAudit image (components.AlloyDBMLBuild, #2285, #3335), one for every
// version, with the tags, Dockerfiles and build arguments the CLI uses, so
// an instance that finds one built loads it into its cluster instead of
// building it.
//
//	go run ./tools/alloydbimages -versions POSTGRES_18 -save "$RUNNER_TEMP/alloydb-18.tar"
//
// -stage ext builds only the extensions images; -stage rdkit only RDKit's
// libraries' image; -stage postgis only the PostGIS images and the plv8
// and rdkit, pgAudit and google_ml_integration images over them, over
// extensions images and an RDKit libraries' image already built or loaded
// (it fails when one is missing); -stage all, the default, builds them all. -save writes the
// images the stage leaves: ext the extensions images, rdkit the libraries'
// image (or, when -budget ran out before it was built, the step image to
// continue), postgis and all the versions' images.
//
// -print-rdkit-tag prints RDKit's libraries' image's tag, which CI caches
// the image by, and builds nothing.
//
// -budget, with -stage rdkit, bounds the libraries' build: it continues the
// step image already built or loaded, if one is, for that long, and builds
// the libraries' image when the step completed them. RDKit's libraries take
// 5.5 minutes to compile with 4 jobs on an M-series Mac, more on a CI
// runner, so CI builds them in jobs that each continue the last, under
// 15 minutes each, the last with no budget; the libraries' image is cached
// by its tag, which changes only with the release and the Dockerfiles.
//
// A version's extensions image takes about 1.5 minutes to build on an
// M-series Mac (#2302's and #2311's extensions), its PostGIS image about
// 2 and its plv8 and rdkit image about 1, and each google_ml_integration
// image about 10 seconds (8.2 s measured for #3335: 6 fetching Alpine's
// packages, 2 compiling), several times that on a CI
// runner, which an instance's first server of that version would otherwise
// wait for. CI builds each version's extensions image in one job and its
// PostGIS and plv8 and rdkit images in another that loads it, to keep each
// job well under 15 minutes, and its AlloyDB parts load them (docs/ci.md,
// "No job over 15 minutes"). The images are built for this machine's
// Docker platform. PostGIS and pgRouting are GPL: they are compiled from
// their upstream sources into the local image, and nothing of them is
// written to this repository.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

func main() {
	versions := flag.String("versions", "POSTGRES_14,POSTGRES_15,POSTGRES_16,POSTGRES_17,POSTGRES_18", "comma-separated database versions")
	save := flag.String("save", "", "write the built images to this file with docker save")
	stage := flag.String("stage", "all", "ext (the extensions images), rdkit (RDKit's libraries' image), postgis (the PostGIS, plv8 and rdkit, pgAudit and google_ml_integration images over them) or all")
	budget := flag.Duration("budget", 0, "with -stage rdkit: compile RDKit's libraries for at most this long, continuing the step image built or loaded (0: to the end)")
	printTag := flag.Bool("print-rdkit-tag", false, "print RDKit's libraries' image's tag (CI's cache key) and build nothing")
	flag.Parse()
	if *printTag {
		lib, _ := components.AlloyDBRDKitBuild("")
		fmt.Println(lib)
		return
	}
	if *stage != "all" && *stage != "ext" && *stage != "rdkit" && *stage != "postgis" {
		fail("-stage %q: want ext, rdkit, postgis or all", *stage)
	}
	if *budget != 0 && *stage != "rdkit" {
		fail("-budget is for -stage rdkit")
	}
	ctx := context.Background()
	var tags []string
	rdkit := ""
	switch *stage {
	case "rdkit", "all":
		var ok bool
		rdkit, ok = buildRDKit(ctx, *budget)
		if !ok {
			// The step image, to continue.
			tags = append(tags, rdkit)
			rdkit = ""
		} else if *stage == "rdkit" {
			tags = append(tags, rdkit)
		}
	case "postgis":
		rdkit, _ = components.AlloyDBRDKitBuild("")
		if !built(ctx, rdkit) {
			fail("RDKit's libraries' image %s is not built or loaded (build it with -stage rdkit)", rdkit)
		}
	}
	if *stage == "rdkit" {
		saveImages(ctx, *save, tags)
		return
	}
	if *stage == "all" && rdkit == "" {
		fail("RDKit's libraries are not built")
	}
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
		chem, args, ok := components.AlloyDBPLV8RDKitBuild(v, gis, rdkit)
		if !ok {
			fail("%s has no plv8 and rdkit image", v)
		}
		build(ctx, chem, args, components.AlloyDBPLV8RDKitDockerfile)
		// And its pgAudit image over that (#2278), which a server with
		// alloydb.enable_pgaudit runs: an AlloyDB part, which builds
		// nothing (CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES), loads it rather
		// than fetch Alpine's packages and pgAudit's source at test time
		// (#3331).
		audit, _, args, ok := components.AlloyDBPgAuditBuildFrom(v, chem)
		if !ok {
			fail("%s has no pgAudit image", v)
		}
		build(ctx, audit, args, components.PgAuditDockerfile)
		tags = append(tags, gis, chem, audit)
		// And its google_ml_integration images (#2285), over each of those
		// two, which every server runs (the model gateway is always on): an
		// AlloyDB part loads them rather than fetch Alpine's packages and
		// compile the extensions at test time (#3335).
		for _, base := range []string{chem, audit} {
			ml, args, ok := components.AlloyDBMLBuild(v, base)
			if !ok {
				fail("%s has no google_ml_integration image over %s", v, base)
			}
			buildContext(ctx, ml, args, components.AlloyDBMLContext)
			tags = append(tags, ml)
		}
	}
	saveImages(ctx, *save, tags)
}

// buildRDKit builds RDKit's libraries' image unless it is built: the step
// image, continued from the one built or loaded if there is one, for
// budget (0: to the end), and the libraries' image from it once the step
// completed them. It answers the libraries' image and true, or the step
// image and false when the budget ran out first.
func buildRDKit(ctx context.Context, budget time.Duration) (string, bool) {
	lib, _ := components.AlloyDBRDKitBuild("")
	if built(ctx, lib) {
		fmt.Fprintf(os.Stderr, "%s is built\n", lib)
		return lib, true
	}
	step, _ := components.AlloyDBRDKitStepBuild("", 0)
	from := ""
	if built(ctx, step) {
		from = step
	}
	_, args := components.AlloyDBRDKitStepBuild(from, int(budget.Seconds()))
	start := time.Now()
	buildAlways(ctx, step, args, components.AlloyDBRDKitStepDockerfile)
	fmt.Fprintf(os.Stderr, "RDKit's libraries' step took %s\n", time.Since(start).Round(time.Second))
	if exec.CommandContext(ctx, "docker", "run", "--rm", "--entrypoint", "test", step, "-f", "/opt/rdkit/build/.complete").Run() != nil {
		if budget == 0 {
			fail("RDKit's libraries' step image %s is not complete", step)
		}
		fmt.Fprintf(os.Stderr, "RDKit's libraries are not complete after %s: continue with -stage rdkit from %s\n", budget, step)
		return step, false
	}
	_, args = components.AlloyDBRDKitBuild(step)
	build(ctx, lib, args, components.AlloyDBRDKitDockerfile)
	return lib, true
}

// saveImages writes tags to file with docker save, when file is set, and
// prints them.
func saveImages(ctx context.Context, file string, tags []string) {
	if file != "" {
		cmd := exec.CommandContext(ctx, "docker", append([]string{"save", "-o", file}, tags...)...)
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
	buildAlways(ctx, tag, args, dockerfile)
}

// buildAlways builds tag from dockerfile with args.
func buildAlways(ctx context.Context, tag string, args []string, dockerfile string) {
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

// buildContext builds tag with args from the build context (a tar of
// the Dockerfile and its files) tarball makes, unless it is built.
func buildContext(ctx context.Context, tag string, args []string, tarball func() ([]byte, error)) {
	if built(ctx, tag) {
		fmt.Fprintf(os.Stderr, "%s is built\n", tag)
		return
	}
	b, err := tarball()
	if err != nil {
		fail("the build context of %s: %v", tag, err)
	}
	a := []string{"build", "-t", tag}
	for _, x := range args {
		a = append(a, "--build-arg", x)
	}
	start := time.Now()
	cmd := exec.CommandContext(ctx, "docker", append(a, "-")...)
	cmd.Stdin = bytes.NewReader(b)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		fail("docker build %s: %v", tag, err)
	}
	fmt.Fprintf(os.Stderr, "%s built in %s\n", tag, time.Since(start).Round(time.Second))
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "alloydbimages: "+format+"\n", a...)
	os.Exit(1)
}
