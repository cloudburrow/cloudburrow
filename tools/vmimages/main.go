// Command vmimages builds the container images Compute Engine's public
// images run as (compute.PublicImages), ahead of an instance, with the
// tags, Dockerfiles and build arguments the CLI uses (internal/vmimages),
// so an instance that finds one built loads it into its cluster instead
// of building it.
//
//	go run ./tools/vmimages -families debian-12 -save "$RUNNER_TEMP/vm-images/debian-12.tar"
//
// The debian-12 build fetches its packages from snapshot.debian.org and
// Google's package repository, a few minutes on a CI runner and many more
// when those are slow (main run 46370230558: a part's first VM test
// passed its job's 15 minutes; another part's build failed in apt-get).
// CI builds each family once a run, a job each, and the compat parts load
// them (docs/ci.md, "No job over 15 minutes"); a developer's instance
// still builds what it does not find. The images are built for this
// machine's Docker platform.
//
// docker build's output is streamed to stderr step by step, and each
// attempt is stopped after vmimages.AttemptTimeout and run again (main run
// 46394824719: the ubuntu-2404-lts build printed nothing for the job's
// whole 15 minutes).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/vmimages"
)

func main() {
	var all []string
	for _, p := range compute.PublicImages {
		all = append(all, p.Family)
	}
	families := flag.String("families", strings.Join(all, ","), "comma-separated image families")
	save := flag.String("save", "", "write the built images to this file with docker save")
	timeout := flag.Duration("timeout", 0, "stop building after this long, failing, when not 0 (CI: before its job's timeout, so the failure is reported)")
	flag.Parse()
	ctx := context.Background()
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	var tags []string
	for _, f := range strings.Split(*families, ",") {
		f = strings.TrimSpace(f)
		img, ok := family(f)
		if !ok {
			fail("no public image of family %q (want one of %s)", f, strings.Join(all, ", "))
		}
		if vmimages.Built(ctx, img) {
			fmt.Fprintf(os.Stderr, "%s is built\n", img.ImageRef())
		} else {
			start := time.Now()
			if _, err := vmimages.BuildStreaming(ctx, img, nil, os.Stderr); err != nil {
				fail("%v", err)
			}
			fmt.Fprintf(os.Stderr, "built %s in %s\n", img.ImageRef(), time.Since(start).Round(time.Second))
		}
		tags = append(tags, img.ImageRef())
	}
	if *save != "" {
		cmd := exec.Command("docker", append([]string{"save", "-o", *save}, tags...)...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fail("docker save: %v", err)
		}
	}
	for _, t := range tags {
		fmt.Println(t)
	}
}

func family(f string) (compute.PublicImage, bool) {
	for _, p := range compute.PublicImages {
		if p.Family == f {
			return p, true
		}
	}
	return compute.PublicImage{}, false
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "vmimages: "+format+"\n", a...)
	os.Exit(1)
}
