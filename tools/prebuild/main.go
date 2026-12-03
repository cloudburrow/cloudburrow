// Command prebuild builds, ahead of the tests that use them, what a
// CloudBurrow instance otherwise builds on first use and keeps, so that
// nightly-sql-ephemeral.yml's parts (docs/ci.md, "No job over 15
// minutes", #2276) are given the builds rather than each making its own:
//
//	prebuild dataflow-modules
//	    prints ProvidedModules, the DataflowTemplates modules, one a line
//	prebuild dataflow-templates -cache DIR -module MODULE [-for DURATION]
//	    builds MODULE of Google's DataflowTemplates (Maven in Docker, as the
//	    instance's first launch of one of its templates does) into
//	    DIR/dataflow-templates, the instance's state directory's: a cold
//	    build is longer than a nightly job may be (#2256), so with -for it
//	    stops the Maven build after that long, keeping what Maven fetched
//	    in DIR/dataflow-templates/m2, the builds' Maven repository, for the
//	    next stage to go on from, and exits 0 unbuilt (it prints "not
//	    built"); a stage (-for) runs the Maven build alone, not python's
//	    launcher image after it (it prints "built")
//	prebuild dataflow-libraries -cache DIR -module MODULE [-for DURATION]
//	    fetches the libraries and plugins MODULE's build reads from Maven
//	    Central into DIR/dataflow-templates/m2, building nothing (Maven's
//	    go-offline, which fetches more than the build reads): with -for it
//	    stops after that long, keeping what it fetched;
//	    DIR/dataflow-templates/m2/.complete-MODULE marks them all fetched
//	ranger [-timeout DURATION]
//	    builds the Dataproc RANGER component's Admin image (Apache Ranger
//	    from its pinned source release) and prints its tag; docker build's
//	    output streams to stderr step by step, each attempt is stopped
//	    after sparkproc.RangerAttemptTimeout and run again, and with
//	    -timeout it fails after that long, saying where it was (#2338)
//
// Nothing here reaches Google: the sources and libraries are the ones the
// instance would fetch (GitHub's archive, Maven Central, PyPI), each
// checked against its pin.
package main

import (
	"context"
	"errors"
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
	fmt.Fprintln(os.Stderr, "usage: prebuild dataflow-modules | dataflow-templates|dataflow-libraries -cache DIR -module MODULE [-for DURATION] | ranger [-timeout DURATION]")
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
		limit := fs.Duration("for", 0, "stop Maven after this long, keeping what it fetched (0: until done)")
		_ = fs.Parse(args)
		if *cache == "" || *module == "" {
			usage()
		}
		p := &beamrun.Provided{D: &beamrun.Docker{Logf: log.Printf}, Cache: *cache}
		if cmd == "dataflow-libraries" {
			m2 := filepath.Join(*cache, "dataflow-templates", "m2")
			done := filepath.Join(m2, ".complete-"+strings.ReplaceAll(*module, "/", "-"))
			if _, err := os.Stat(done); err == nil {
				log.Printf("the libraries of DataflowTemplates %s %s are in %s already", beamrun.TemplatesRelease, *module, m2)
				return nil
			}
			fctx := ctx
			if *limit > 0 {
				var cancel context.CancelFunc
				fctx, cancel = context.WithTimeout(ctx, *limit)
				defer cancel()
			}
			if err := p.PrefetchModule(fctx, *module); err != nil {
				// Stopped by -for: what Maven fetched stays in m2 (it
				// renames each file into place whole), for the next
				// run to go on from.
				if ctx.Err() == nil && errors.Is(fctx.Err(), context.DeadlineExceeded) {
					log.Printf("stopped after %v; the libraries fetched so far are in %s, not yet all of them", *limit, m2)
					return nil
				}
				return err
			}
			if err := os.WriteFile(done, []byte(beamrun.TemplatesRelease+"\n"), 0o644); err != nil {
				return err
			}
			log.Printf("the libraries of DataflowTemplates %s %s are in %s", beamrun.TemplatesRelease, *module, m2)
			return nil
		}
		if *limit > 0 {
			// A stage: the Maven build alone, stopped in time. The
			// rest (python's launcher image) is BuildModule's, in the
			// last stage, which has no -for.
			fctx, cancel := context.WithTimeout(ctx, *limit)
			defer cancel()
			if err := p.BuildMaven(fctx, *module); err != nil {
				if ctx.Err() == nil && errors.Is(fctx.Err(), context.DeadlineExceeded) {
					log.Printf("stopped after %v: DataflowTemplates %s %s is not built; the libraries Maven fetched are in %s",
						*limit, beamrun.TemplatesRelease, *module, filepath.Join(*cache, "dataflow-templates", "m2"))
					fmt.Println("not built")
					return nil
				}
				return err
			}
			log.Printf("DataflowTemplates %s %s's Maven build is in %s", beamrun.TemplatesRelease, *module, p.Dir(*module))
			fmt.Println("built")
			return nil
		}
		if err := p.BuildModule(ctx, *module); err != nil {
			return err
		}
		log.Printf("DataflowTemplates %s %s is built in %s", beamrun.TemplatesRelease, *module, p.Dir(*module))
		return nil
	case "ranger":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		timeout := fs.Duration("timeout", 0, "stop building after this long, failing, when not 0 (CI: before its job's timeout, so the failure is reported)")
		_ = fs.Parse(args)
		if fs.NArg() != 0 {
			usage()
		}
		if *timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, *timeout)
			defer cancel()
		}
		tag, err := sparkproc.RangerImageStreaming(ctx, "", os.Stderr)
		if err != nil {
			return err
		}
		fmt.Println(tag)
		return nil
	}
	usage()
	return nil
}
