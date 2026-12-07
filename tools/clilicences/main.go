// Command clilicences bundles the licence and notice files of every Go
// module a release archive's binaries link (#2625). The MIT, BSD and
// Apache licences of most of those modules require their notices to ship
// with a binary distribution; NOTICE names the components that need a
// word of explanation, and this bundle carries the full texts of all of
// them, as LICENSES-bigquery-emulator.txt does for the embedded emulator.
//
//	clilicences [-out FILE] [-targets GOOS/GOARCH,...]
//	    writes the bundle (standard output without -out) for the CLI
//	    built for each target, plus the Linux storage server and logging
//	    agent every CLI embeds.
//
//	clilicences -list [-targets GOOS/GOARCH,...]
//	    prints each linked module with the licences licensecheck finds.
//
//	clilicences -check [-targets GOOS/GOARCH,...]
//	    fails if a linked module has no licence file at its root, or a
//	    licence of the GPL family (GPL, LGPL, AGPL) or the SSPL. It writes
//	    nothing. test/repo runs the same check (TestCLILicencesComplete).
//
// release.yml runs it in each archive's build step with that archive's
// GOOS/GOARCH as the only target, as LICENSES-cli.txt. It runs with GOOS
// and GOARCH empty, built for the runner: under a target GOOS/GOARCH, go
// run builds a binary it cannot exec.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/cloudburrow/cloudburrow/tools/clilicences/bundle"
)

func main() {
	out := flag.String("out", "", "write the bundle to this file (default: standard output)")
	targets := flag.String("targets", "", "comma-separated GOOS/GOARCH list (default: every release target)")
	check := flag.Bool("check", false, "only check every linked module's licence; write nothing")
	list := flag.Bool("list", false, "print each linked module and its licences; write nothing")
	flag.Parse()

	ts, err := bundle.ParseTargets(*targets)
	if err != nil {
		fmt.Fprintln(os.Stderr, "clilicences:", err)
		os.Exit(2)
	}
	mods, err := bundle.Modules(".", ts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "clilicences:", err)
		os.Exit(1)
	}
	if *list {
		for _, m := range mods {
			ids, err := bundle.Licences(m)
			if err != nil {
				fmt.Fprintln(os.Stderr, "clilicences:", err)
				os.Exit(1)
			}
			fmt.Printf("%s\t%s\n", strings.TrimSpace(m.Path+" "+m.Version), strings.Join(ids, " "))
		}
		return
	}
	if *check {
		problems := bundle.Check(mods)
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "clilicences:", p)
		}
		if len(problems) > 0 {
			os.Exit(1)
		}
		fmt.Printf("clilicences: %d modules, each with a permissive licence file\n", len(mods))
		return
	}
	var buf bytes.Buffer
	if err := bundle.Write(&buf, mods, ts); err != nil {
		fmt.Fprintln(os.Stderr, "clilicences:", err)
		os.Exit(1)
	}
	if *out == "" {
		os.Stdout.Write(buf.Bytes())
		return
	}
	if err := os.WriteFile(*out, buf.Bytes(), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "clilicences:", err)
		os.Exit(1)
	}
}
