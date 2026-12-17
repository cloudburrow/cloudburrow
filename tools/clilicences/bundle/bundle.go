// Package bundle lists the Go modules a release archive's binaries link
// and bundles their licence and notice files (#2625). tools/clilicences
// writes the bundle; test/repo checks that it is complete.
package bundle

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/google/licensecheck"
)

// Target is one GOOS/GOARCH a release archive is built for.
type Target struct{ GOOS, GOARCH string }

func (t Target) String() string { return t.GOOS + "/" + t.GOARCH }

// name is a module's path and version, or a third_party/ directory's path.
func (m Module) name() string { return strings.TrimSpace(m.Path + " " + m.Version) }

// ReleaseTargets are release.yml's build matrix.
var ReleaseTargets = []Target{{"darwin", "arm64"}, {"darwin", "amd64"}, {"linux", "arm64"}, {"linux", "amd64"}}

// ParseTargets reads a comma-separated GOOS/GOARCH list. Empty means every
// release target.
func ParseTargets(s string) ([]Target, error) {
	if s == "" {
		return ReleaseTargets, nil
	}
	var ts []Target
	for _, f := range strings.Split(s, ",") {
		goos, goarch, ok := strings.Cut(strings.TrimSpace(f), "/")
		if !ok || goos == "" || goarch == "" {
			return nil, fmt.Errorf("target %q is not GOOS/GOARCH", f)
		}
		ts = append(ts, Target{goos, goarch})
	}
	return ts, nil
}

// embedded are the Linux binaries every CLI embeds, whatever its own
// platform (release.yml's build step builds them before the CLI).
var embedded = []string{"./cmd/cloudburrow-storage", "./cmd/cloudburrow-logging-agent"}

// Module is one linked module and its licence files.
type Module struct {
	Path, Version, Dir string
	// Files are the licence and notice file names at the module's root.
	Files []string
}

// licenceFile matches the files a module's licence terms are in, as
// tools/bqengine's bundle does.
var licenceFile = regexp.MustCompile(`(?i)^(licen[cs]e|copying|notice|patents)([._-].*)?$`)

// Modules lists every module linked into the CLI for each target and into
// the embedded Linux binaries, sorted by path, with the licence files at
// each module's root. root is the repository's root.
//
// The third_party/ directories of CloudBurrow's own module whose packages
// are linked come first, as Modules with Path "third_party/NAME", no
// Version, and Files that include those under the directory's licenses/.
func Modules(root string, targets []Target) ([]Module, error) {
	seen := map[string]Module{}
	thirdParty := map[string]bool{}
	list := func(t Target, pkg string) error {
		cmd := exec.Command("go", "list", "-e", "-deps", "-f",
			"{{with .Module}}{{if .Main}}main\t{{$.ImportPath}}\t{{else}}{{.Path}}\t{{with .Replace}}{{.Version}}\t{{.Dir}}{{else}}{{.Version}}\t{{.Dir}}{{end}}{{end}}{{end}}", pkg)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOOS="+t.GOOS, "GOARCH="+t.GOARCH, "CGO_ENABLED=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("go list %s for %s: %w\n%s", pkg, t, err, stderr.String())
		}
		for _, l := range strings.Split(string(out), "\n") {
			f := strings.Split(l, "\t")
			if len(f) != 3 || f[0] == "" {
				continue
			}
			if f[0] == "main" {
				// A package of CloudBurrow's own module: note the
				// third_party/ directory it is in, if any.
				if rest, ok := strings.CutPrefix(f[1], mainModule+"/third_party/"); ok {
					name, _, _ := strings.Cut(rest, "/")
					thirdParty[name] = true
				}
				continue
			}
			if _, ok := seen[f[0]]; ok {
				continue
			}
			dir := f[2]
			if dir != "" && !filepath.IsAbs(dir) {
				dir = filepath.Join(root, dir)
			}
			seen[f[0]] = Module{Path: f[0], Version: f[1], Dir: dir}
		}
		return nil
	}
	for _, t := range targets {
		if err := list(t, "./cmd/cloudburrow"); err != nil {
			return nil, err
		}
	}
	for _, arch := range []string{"amd64", "arm64"} {
		for _, pkg := range embedded {
			if err := list(Target{"linux", arch}, pkg); err != nil {
				return nil, err
			}
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("go list named no linked modules")
	}
	mods := make([]Module, 0, len(seen))
	for _, m := range seen {
		if m.Dir == "" {
			return nil, fmt.Errorf("%s %s is not downloaded (go mod download)", m.Path, m.Version)
		}
		entries, err := os.ReadDir(m.Dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.Type().IsRegular() && licenceFile.MatchString(e.Name()) {
				m.Files = append(m.Files, e.Name())
			}
		}
		mods = append(mods, m)
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].Path < mods[j].Path })
	var own []Module
	for name := range thirdParty {
		m := Module{Path: "third_party/" + name, Dir: filepath.Join(root, "third_party", name)}
		entries, err := os.ReadDir(m.Dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.Type().IsRegular() && licenceFile.MatchString(e.Name()) {
				m.Files = append(m.Files, e.Name())
			}
		}
		lics, err := os.ReadDir(filepath.Join(m.Dir, "licenses"))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, e := range lics {
			if e.Type().IsRegular() {
				m.Files = append(m.Files, "licenses/"+e.Name())
			}
		}
		own = append(own, m)
	}
	sort.Slice(own, func(i, j int) bool { return own[i].Path < own[j].Path })
	return append(own, mods...), nil
}

// mainModule is CloudBurrow's module path.
const mainModule = "github.com/cloudburrow/cloudburrow"

// forbidden is a licensecheck ID of a licence a linked module may not
// have: GPL, LGPL and AGPL in every version (not
// "CNRI-Python-GPL-Compatible", which is permissive), and the SSPL.
var forbidden = regexp.MustCompile(`^((A|L)?GPL(-|LR|$)|SSPL)`)

// Forbidden reports whether id, a licensecheck ID, is a licence release
// binaries may not link: the GPL family (GPL, LGPL, AGPL) or the SSPL.
// tools/spannerlicences holds the Spanner emulator's bundle to it too.
func Forbidden(id string) bool { return forbidden.MatchString(id) }

// Licences is the licensecheck IDs found in a module's licence files.
func Licences(m Module) ([]string, error) {
	ids := map[string]bool{}
	for _, f := range m.Files {
		b, err := os.ReadFile(filepath.Join(m.Dir, f))
		if err != nil {
			return nil, err
		}
		for _, match := range licensecheck.Scan(b).Match {
			ids[match.ID] = true
		}
	}
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// Check returns one line for each module with no licence file at its root,
// with no licence licensecheck recognises, or with a forbidden licence.
func Check(mods []Module) []string {
	var problems []string
	for _, m := range mods {
		if len(m.Files) == 0 {
			problems = append(problems, fmt.Sprintf("%s has no licence file at its root (%s)", m.name(), m.Dir))
			continue
		}
		ids, err := Licences(m)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", m.name(), err))
			continue
		}
		if len(ids) == 0 {
			problems = append(problems, fmt.Sprintf("%s: licensecheck recognises no licence in %v", m.name(), m.Files))
		}
		for _, id := range ids {
			if Forbidden(id) {
				problems = append(problems, fmt.Sprintf("%s: %s in %v; release binaries may not link GPL, LGPL, AGPL or SSPL code", m.name(), id, m.Files))
			}
		}
	}
	return problems
}

// Write writes the bundle: a header, then each module's licence and notice
// files in path order.
func Write(w io.Writer, mods []Module, targets []Target) error {
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.String()
	}
	fmt.Fprintf(w, "Licences and notices of the Go modules linked into the CloudBurrow CLI\n"+
		"(%s) and the Linux storage server and logging agent it embeds, and of the\n"+
		"third-party code in CloudBurrow's repository (third_party/) they link.\n"+
		"CloudBurrow's own licence is in LICENSE; NOTICE describes the third-party\n"+
		"components; the embedded emulators' modules are in LICENSES-bigquery-emulator.txt\n"+
		"and LICENSES-spanner-emulator.txt.\n", strings.Join(names, ", "))
	for _, m := range mods {
		if len(m.Files) == 0 {
			return fmt.Errorf("%s has no licence file at its root", m.name())
		}
		for _, f := range m.Files {
			b, err := os.ReadFile(filepath.Join(m.Dir, f))
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "\n==== %s: %s ====\n\n", m.name(), f)
			w.Write(bytes.TrimRight(b, "\n"))
			io.WriteString(w, "\n")
		}
	}
	return nil
}
