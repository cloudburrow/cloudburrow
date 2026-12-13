package repo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// A compat part downloads Compute Engine's VM images (the three vm-image-*
// artifacts, about 940 MB) only when it needs them. main run 49089741994
// downloaded them in all 17 memorystore parts and all 21 sqlreplicas parts,
// whose instance serves Compute Engine only for its networks, and its
// memorystore 13/17 and sqlreplicas 1/21 ran out of setup's 10 minutes on
// the runner's disk. In the shards of COMPAT_VM_SIDE_SHARDS a part loads
// them only when one of its tests boots a VM (compat_part_vm over
// COMPAT_VM_IMAGE_TESTS); these tests hold that list to the tests' code.

// vmImageUse matches code that boots a Compute Engine VM or makes a disk
// from a public image: an image project, gcloud's or Terraform's instance,
// the API's instance insert, or an instance template.
var vmImageUse = regexp.MustCompile(`debian-cloud|ubuntu-os-cloud|rocky-linux-cloud|"compute", "instances", "create"|google_compute_instance\b|google_compute_instance_template|InsertInstanceRequest|InstanceTemplates|instance-templates|vmSSHAddress`)

// sideCompute matches the variables a side shard's compat tests reach its
// Compute Engine through: they export no COMPUTE, so a test that boots a
// VM through COMPUTE alone skips there.
var sideCompute = regexp.MustCompile(`envMemorystoreCompute|envSQLCompute|CLOUDBURROW_TEST_(MEMORYSTORE|SQL)_COMPUTE`)

// testsUsing is every test of dir's package whose body, or a function of
// the package it calls by name (transitively), matches re.
func testsUsing(t *testing.T, dir string, re *regexp.Regexp) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	uses := map[string]bool{}
	calls := map[string][]string{}
	var tests []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Recv != nil {
				continue
			}
			name := fd.Name.Name
			body := string(src[fset.Position(fd.Body.Pos()).Offset:fset.Position(fd.Body.End()).Offset])
			if re.MatchString(body) {
				uses[name] = true
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok {
						calls[name] = append(calls[name], id.Name)
					}
				}
				return true
			})
			if strings.HasPrefix(name, "Test") {
				tests = append(tests, name)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for f, ids := range calls {
			if uses[f] {
				continue
			}
			for _, id := range ids {
				if uses[id] {
					uses[f], changed = true, true
					break
				}
			}
		}
	}
	out := map[string]bool{}
	for _, name := range tests {
		if uses[name] {
			out[name] = true
		}
	}
	return out
}

// TestEveryPartThatBootsAVMLoadsTheVMImages: each part of a shard in
// COMPAT_VM_SIDE_SHARDS loads Compute Engine's VM images when one of its
// compat tests boots a VM through the shard's own Compute Engine variable
// (MEMORYSTORE_COMPUTE, SQL_COMPUTE) or one of its browser tests boots one,
// and no other part does; and every
// shard whose instance serves Compute Engine and is not in the list loads
// them in every part with an instance.
func TestEveryPartThatBootsAVMLoadsTheVMImages(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	compatDir := filepath.Join("..", "compat")
	booting := map[string]map[string]bool{"c": {}, "b": testsUsing(t, filepath.Join("..", "browser"), vmImageUse)}
	side := testsUsing(t, compatDir, sideCompute)
	for name := range testsUsing(t, compatDir, vmImageUse) {
		if side[name] {
			booting["c"][name] = true
		}
	}
	booting["w"] = booting["b"]
	dir := t.TempDir()
	lists := map[string]map[string]bool{"compat.list": compatTestNames(t), "browser.list": browserTestNames(t)}
	for name, tests := range lists {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(sortedKeys(tests), "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shards := strings.Fields(compatShardsVar(t, "COMPAT_VM_SIDE_SHARDS"))
	if len(shards) == 0 {
		t.Fatal("COMPAT_VM_SIDE_SHARDS is empty")
	}
	prog := `set -eu; . "$1"; shift; d=$1; shift
for s in "$@"; do
  n=$(compat_parts "$s")
  for p in $(seq 1 "$n"); do
    compat_part_items "$s" "$p" "$n" "$d/compat.list" "$d/browser.list" > "$d/items"
    echo "== $s $p $(compat_part_vm "$s" "$d/items")"
    cut -f1,2 "$d/items"
  done
done`
	out, err := exec.Command(bash, append([]string{"-c", prog, "bash", script, dir}, shards...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("compat_part_vm: %v\n%s", err, out)
	}
	type part struct {
		name, vm string
		boots    []string
	}
	var parts []*part
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if f := strings.Fields(line); len(f) == 4 && f[0] == "==" {
			parts = append(parts, &part{name: f[1] + " " + f[2], vm: f[3]})
			continue
		}
		if len(parts) == 0 {
			t.Fatalf("output before the first part: %q", line)
		}
		kind, name, _ := strings.Cut(line, "\t")
		if booting[kind][name] {
			parts[len(parts)-1].boots = append(parts[len(parts)-1].boots, name)
		}
	}
	loading := 0
	for _, p := range parts {
		switch {
		case p.vm != "true" && p.vm != "false":
			t.Errorf("part %s: compat_part_vm printed %q", p.name, p.vm)
		case len(p.boots) > 0 && p.vm != "true":
			t.Errorf("part %s does not load Compute Engine's VM images, but its tests %v boot a VM: add them to COMPAT_VM_IMAGE_TESTS (scripts/compat-shards.sh)", p.name, p.boots)
		case len(p.boots) == 0 && p.vm == "true":
			t.Errorf("part %s loads Compute Engine's VM images, but none of its tests boots a VM: COMPAT_VM_IMAGE_TESTS names a test that does not", p.name)
		}
		if p.vm == "true" {
			loading++
		}
	}
	t.Logf("%d of %d parts of %v load the VM images", loading, len(parts), shards)
	// A shard outside the list loads them in every part: compat_part_vm
	// says true whatever the items.
	all := compatShard(t, "")
	for _, s := range strings.Fields(all["COMPAT_SHARDS"]) {
		if slices.Contains(shards, s) || !slices.Contains(strings.Split(compatShard(t, s)["SERVICES"], ","), "compute") {
			continue
		}
		out, err := exec.Command(bash, "-c", `set -eu; . "$1"; compat_part_vm "$2" /dev/null`, "bash", script, s).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "true" {
			t.Errorf("compat_part_vm %s /dev/null = %q, %v; want true for a shard outside COMPAT_VM_SIDE_SHARDS", s, out, err)
		}
	}
}
