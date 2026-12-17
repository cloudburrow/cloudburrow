// Command spannerlicences checks the patched Spanner emulator's licence
// bundle (#2719): the licenses.txt.gz in each
// spanner-emulator-<version>-linux-<arch>.tar.gz, published beside it as
// LICENSES-spanner-emulator-linux-<arch>.txt and shipped in every release
// archive as LICENSES-spanner-emulator.txt.
//
//	spannerlicences -check FILE...
//	    fails if a bundle (gzip-compressed or not) is empty, holds a text
//	    licensecheck finds to be of the GPL family (GPL, LGPL, AGPL) or the
//	    SSPL, or holds a repository none of whose files it recognises a
//	    licence in. The only GPL texts allowed are the sections of combined
//	    licence files that exceptions names, each for files under a special
//	    exception (Bison's, Autoconf's) or used only to build. It writes
//	    nothing.
//
//	spannerlicences -list FILE...
//	    prints each file in a bundle with the licences licensecheck finds.
//
// third_party/spanner-emulator/licences/bundle.sh writes the bundle from
// the code emulator_main and gateway_main link, in the format of Google's
// emulator Dockerfile: each file is a line "----", its path, "----", then
// its text. scripts/spanner-emulator-binaries.sh runs -check on each build
// before it writes an archive, and spanner-emulator-publish.yml and
// release.yml run it again on what they publish, as tools/clilicences
// -check does for the CLI's modules.
package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/tools/clilicences/bundle"
	"github.com/google/licensecheck"
)

func main() {
	check := flag.Bool("check", false, "fail on a GPL-family, SSPL or unrecognised licence file")
	list := flag.Bool("list", false, "print each file with the licences licensecheck finds")
	flag.Parse()
	if *check == *list || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: spannerlicences -check|-list FILE...")
		os.Exit(2)
	}
	failed := false
	for _, name := range flag.Args() {
		files, err := read(name)
		if err != nil {
			fmt.Fprintln(os.Stderr, "spannerlicences:", err)
			os.Exit(1)
		}
		if *list {
			for _, f := range files {
				fmt.Printf("%s\t%s\n", f.Path, strings.Join(licences(f.Text), " "))
			}
			continue
		}
		problems := Check(files)
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "spannerlicences: %s: %s\n", name, p)
		}
		if len(problems) > 0 {
			failed = true
			continue
		}
		fmt.Printf("spannerlicences: %s: %d files, no GPL, LGPL, AGPL or SSPL text outside the excepted sections\n", name, len(files))
	}
	if failed {
		os.Exit(1)
	}
}

// File is one file of a bundle.
type File struct {
	Path string
	Text []byte
}

// read reads a bundle file, gunzipping it when it is gzip-compressed.
func read(name string) ([]File, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(b, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, fmt.Errorf("%s: %v", name, err)
		}
		if b, err = io.ReadAll(zr); err != nil {
			return nil, fmt.Errorf("%s: %v", name, err)
		}
	}
	return Parse(b), nil
}

// Parse splits a bundle into its files. A file starts at a line "----"
// followed by its path and another "----"; text before the first is not a
// file's.
func Parse(b []byte) []File {
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 1<<20), 1<<26)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	var files []File
	var cur *File
	for i := 0; i < len(lines); i++ {
		if lines[i] == "----" && i+2 < len(lines) && lines[i+2] == "----" && isPath(lines[i+1]) {
			files = append(files, File{Path: lines[i+1]})
			cur = &files[len(files)-1]
			i += 2
			continue
		}
		if cur != nil {
			cur.Text = append(cur.Text, lines[i]...)
			cur.Text = append(cur.Text, '\n')
		}
	}
	return files
}

// isPath reports whether a line between two "----" lines names a file:
// bundle.sh's external/<repository>/... and cloud-spanner-emulator/...,
// or bazel-src/external/... as Google's Dockerfile writes them.
func isPath(s string) bool {
	for _, p := range []string{"external/", "cloud-spanner-emulator/", "bazel-src/"} {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// licences is the sorted licensecheck IDs found in a text.
func licences(text []byte) []string {
	ids := map[string]bool{}
	for _, m := range licensecheck.Scan(text).Match {
		ids[m.ID] = true
	}
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// excepted is a GPL-family text a bundle may hold: one section ("File:
// ...") of a combined licence file, for files under the GPL with a
// special exception that lets them be distributed under other terms, or
// that only run when building. Check allows such a match only when it
// lies in the named section and that section states the exception.
type excepted struct {
	file    string // the bundle path's key (see key)
	section string // the section's "File:" line
	id      string // the licensecheck ID
}

var exceptions = map[excepted]string{
	// PostgreSQL's parsers, which the emulator's PostgreSQL dialect links,
	// are generated by Bison, whose skeleton is under the GPL with Bison's
	// exception: a larger work holding it may be distributed under terms of
	// its choice.
	{"cloud-spanner-emulator/third_party/spanner_pg/LICENSE", "File: src/backend/bootstrap/bootparse.c", "GPL-3.0-or-later"}: "Bison-generated parsers, under Bison's exception",
	// ICU's configure script's inputs, under the GPL with the Autoconf
	// exception; build-only, no part of the ICU libraries.
	{"icu/LICENSE", "File: aclocal.m4 (only for ICU4C)", "GPL-2.0-or-later"}:   "ICU4C's configure macros (pkg.m4), under the Autoconf exception; build-only",
	{"icu/LICENSE", "File: config.guess (only for ICU4C)", "GPL-3.0-or-later"}: "ICU4C's config.guess, under the Autoconf exception; build-only",
}

// key is a bundle path without its Bazel repository's canonical prefix:
// external/googlesql~~googlesql_http_archive_deps~icu/LICENSE is
// icu/LICENSE, as the repository's apparent name in GoogleSQL's
// http_archive is, and external/lz4~/lib/LICENSE is lz4/lib/LICENSE;
// cloud-spanner-emulator/... is itself.
func key(path string) string {
	rest, ok := strings.CutPrefix(strings.TrimPrefix(path, "bazel-src/"), "external/")
	if !ok {
		return path
	}
	repo, file, _ := strings.Cut(rest, "/")
	repo = strings.TrimRight(repo, "~") // a module's own repository, lz4~
	if i := strings.LastIndex(repo, "~"); i >= 0 {
		repo = repo[i+1:]
	}
	return repo + "/" + file
}

// repository is the Bazel repository (or the emulator's own tree) a bundle
// path is in.
func repository(path string) string {
	if rest, ok := strings.CutPrefix(strings.TrimPrefix(path, "bazel-src/"), "external/"); ok {
		repo, _, _ := strings.Cut(rest, "/")
		return repo
	}
	return "cloud-spanner-emulator"
}

// section returns the "File:" line of the section of a combined licence
// file that holds offset at, and that section's text ("" and nil when
// the offset is before any such line).
func section(text []byte, at int) (string, []byte) {
	start := bytes.LastIndex(text[:at], []byte("\nFile: "))
	if start < 0 {
		return "", nil
	}
	start++
	end := len(text)
	if i := bytes.Index(text[at:], []byte("\nFile: ")); i >= 0 {
		end = at + i
	}
	line, _, _ := bytes.Cut(text[start:end], []byte("\n"))
	return strings.TrimSpace(string(line)), text[start:end]
}

// Check returns one line for each GPL-family or SSPL text a bundle holds
// (but an excepted one), one for each repository none of whose files
// licensecheck recognises a licence in, and one for an empty bundle.
// A file of its own may be unrecognised: LZ4's root LICENSE only says
// that lib/, whose LICENSE is BSD-2-Clause, and the rest differ.
func Check(files []File) []string {
	if len(files) == 0 {
		return []string{"the bundle holds no files"}
	}
	var problems []string
	recognised := map[string]bool{}
	var repos []string
	for _, f := range files {
		repo := repository(f.Path)
		if _, seen := recognised[repo]; !seen {
			recognised[repo] = false
			repos = append(repos, repo)
		}
		for _, m := range licensecheck.Scan(f.Text).Match {
			recognised[repo] = true
			if !bundle.Forbidden(m.ID) {
				continue
			}
			name, text := section(f.Text, m.Start)
			if _, ok := exceptions[excepted{key(f.Path), name, m.ID}]; ok && bytes.Contains(text, []byte("special exception")) {
				continue
			}
			where := ""
			if name != "" {
				where = " (" + name + ")"
			}
			problems = append(problems, fmt.Sprintf("%s%s: %s; the emulator's binaries may not link GPL, LGPL, AGPL or SSPL code", f.Path, where, m.ID))
		}
	}
	for _, repo := range repos {
		if !recognised[repo] {
			problems = append(problems, fmt.Sprintf("%s: licensecheck recognises no licence in any of its files", repo))
		}
	}
	return problems
}
