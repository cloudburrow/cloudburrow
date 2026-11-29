// Command prebuild builds, ahead of the tests that use them, what a
// CloudBurrow instance otherwise builds on first use and keeps, so that
// nightly-sql-ephemeral.yml's parts (docs/ci.md, "No job over 15
// minutes", #2276) are given the builds rather than each making its own:
//
//	prebuild dataflow-modules
//	    prints ProvidedModules, the DataflowTemplates modules, one a line
//	prebuild dataflow-templates -cache DIR -module MODULE
//	    builds MODULE of Google's DataflowTemplates (Maven in Docker, as the
//	    instance's first launch of one of its templates does) into
//	    DIR/dataflow-templates, the instance's state directory's
//	prebuild dataflow-libraries -cache DIR -module MODULE
//	    fetches the libraries and plugins MODULE's build reads from Maven
//	    Central into DIR/dataflow-templates/m2, the builds' Maven
//	    repository, building nothing: v1's cold build is longer than a
//	    nightly job may be, so its downloads are a job of their own
//	ranger
//	    builds the Dataproc RANGER component's Admin image (Apache Ranger
//	    from its pinned source release) and prints its tag
//
// Nothing here reaches Google: the sources and libraries are the ones the
// instance would fetch (GitHub's archive, Maven Central, PyPI), each
// checked against its pin.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		log.Fatalf("prebuild %s: %v", os.Args[1], err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: prebuild dataflow-modules | dataflow-templates|dataflow-libraries -cache DIR -module MODULE | ranger")
	os.Exit(2)
}

func run(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "dataflow-modules":
		fmt.Println(strings.Join(beamrun.ProvidedModules(), "\n"))
		return nil
	case "dataflow-templates", "dataflow-libraries":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		cache := fs.String("cache", "", "the directory the builds are kept in (an instance's --state-dir)")
		module := fs.String("module", "", "the DataflowTemplates module to build")
		_ = fs.Parse(args)
		if *cache == "" || *module == "" {
			usage()
		}
		p := &beamrun.Provided{D: &beamrun.Docker{Logf: log.Printf}, Cache: *cache}
		if cmd == "dataflow-libraries" {
			if err := p.PrefetchModule(ctx, *module); err != nil {
				return err
			}
			log.Printf("the libraries of DataflowTemplates %s %s are in %s", beamrun.TemplatesRelease, *module, filepath.Join(*cache, "dataflow-templates", "m2"))
			return nil
		}
		if err := p.BuildModule(ctx, *module); err != nil {
			return err
		}
		log.Printf("DataflowTemplates %s %s is built in %s", beamrun.TemplatesRelease, *module, p.Dir(*module))
		return nil
	case "ranger":
		if len(args) != 0 {
			usage()
		}
		tag, err := sparkproc.RangerImage(ctx, "")
		if err != nil {
			return err
		}
		fmt.Println(tag)
		return nil
	}
	usage()
	return nil
}
