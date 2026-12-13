package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeIptables is iptables and iptables-restore over files, one a table's
// chain ($FAKE/TABLE.CHAIN, as `iptables -S` prints it), for -S, -D and
// -I; iptables-restore applies a table's lines to copies and writes them
// at COMMIT, all or none, as the real one does. Each write appends the
// chain as it then is to $FAKE/history.
const fakeLib = `apply() { # file op chain [pos] spec...
  f=$1; op=$2; c=$3; shift 3
  [ "$op" = -I ] && shift
  s="-A $c $*"
  case $op in
  -D) awk -v s="$s" '!d && $0 == s {d = 1; next} {print} END {exit d ? 0 : 1}' "$f" > "$f.new" || { rm -f "$f.new"; return 1; } ;;
  -I) awk -v s="$s" 'NR == 1 {print; print s; next} {print}' "$f" > "$f.new" ;;
  *) return 2 ;;
  esac
  mv "$f.new" "$f"
}
snap() { { echo "== $1"; cat "$FAKE/$1"; } >> "$FAKE/history"; }
`

const fakeIptables = `#!/bin/sh
. "$FAKE/lib.sh"
t=filter
if [ "$1" = -t ]; then t=$2; shift 2; fi
op=$1; c=$2; shift 2
case $op in
-S) cat "$FAKE/$t.$c" ;;
-D|-I) apply "$FAKE/$t.$c" "$op" "$c" "$@" || exit 1; snap "$t.$c" ;;
*) exit 2 ;;
esac
`

const fakeRestore = `#!/bin/sh
. "$FAKE/lib.sh"
[ "$1" = --noflush ] || exit 2
work=$(mktemp -d)
while read -r line; do
  case $line in
  "*"*) t=${line#\*} ;;
  COMMIT)
    for w in "$work"/*; do
      [ -e "$w" ] || continue
      b=$(basename "$w"); cp "$w" "$FAKE/$b"; snap "$b"
    done ;;
  -D*|-I*)
    set -- $line; op=$1; c=$2; shift 2
    w="$work/$t.$c"
    [ -e "$w" ] || cp "$FAKE/$t.$c" "$w"
    apply "$w" "$op" "$c" "$@" || exit 1 ;;
  *) exit 2 ;;
  esac
done
`

// #2876: keep's move of a jump back to the top of its chain leaves the
// chain with the jump at every moment. It was a delete and then an
// insert: in between, nat OUTPUT had no CBKB, and a new Kubernetes Engine
// node's lookup reached Docker's resolver unmarked (main run 49154379545,
// gke 15 and gke 9: refused-udp 127.0.0.11:PORT, from the node). The jump
// ends first and once; a chain whose jump is first already is not
// written.
func TestHookMovesTheJumpWithoutAGap2876(t *testing.T) {
	for _, tool := range []string{"sh", "awk", "sed", "grep", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s: %v", tool, err)
		}
	}
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("lib.sh", fakeLib, 0o644)
	write("iptables", fakeIptables, 0o755)
	write("iptables-restore", fakeRestore, 0o755)
	chains := map[string]string{
		// A new node's metadata chain, inserted first (MetadataNodeScript).
		"nat.OUTPUT": "-P OUTPUT ACCEPT\n-A OUTPUT -j CLOUDBURROW-METADATA\n-A OUTPUT -j CBKB\n" +
			"-A OUTPUT -d 172.18.0.1/32 -j DOCKER_OUTPUT\n",
		// kube-proxy's, first, and a second jump of the block's.
		"nat.PREROUTING": "-P PREROUTING ACCEPT\n-A PREROUTING -j KUBE-SERVICES\n-A PREROUTING -j CBKB\n" +
			"-A PREROUTING -d 172.18.0.1/32 -j DOCKER_OUTPUT\n-A PREROUTING -j CBKB\n",
		"filter.FORWARD": "-P FORWARD ACCEPT\n-A FORWARD -j CLOUDBURROW-METADATA-HOLD\n-A FORWARD -j CBKBF\n",
		"filter.OUTPUT":  "-P OUTPUT ACCEPT\n-A OUTPUT -j CBKBF\n-A OUTPUT -j KUBE-FIREWALL\n",
		"filter.INPUT":   "-P INPUT ACCEPT\n-A INPUT -j CBKBI\n",
	}
	for name, content := range chains {
		write(name, content, 0o644)
	}
	cmd := exec.Command("sh", "-c", hooks)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hooks: %v\n%s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "history"))
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{"nat.OUTPUT": "CBKB", "nat.PREROUTING": "CBKB", "filter.FORWARD": "CBKBF", "filter.OUTPUT": "CBKBF", "filter.INPUT": "CBKBI"}
	writes := map[string]int{}
	for _, snap := range strings.Split(strings.TrimPrefix(string(b), "== "), "\n== ") {
		name, body, _ := strings.Cut(snap, "\n")
		writes[name]++
		chain := name[strings.Index(name, ".")+1:]
		if !strings.Contains("\n"+body, "\n-A "+chain+" -j "+targets[name]+"\n") {
			t.Errorf("%s was without its jump to %s for a moment:\n%s", name, targets[name], body)
		}
	}
	for name, target := range targets {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		chain := name[strings.Index(name, ".")+1:]
		lines := strings.Split(strings.TrimSpace(string(got)), "\n")
		jump := "-A " + chain + " -j " + target
		if len(lines) < 2 || lines[1] != jump || strings.Count(string(got), jump+"\n") != 1 {
			t.Errorf("%s ends as\n%s\nwant %q first and once", name, got, jump)
		}
		if moved := strings.Split(chains[name], "\n")[1] != jump; (writes[name] > 0) != moved {
			t.Errorf("%s written %d times; its jump was first already: %v", name, writes[name], !moved)
		}
		for _, l := range strings.Split(strings.TrimSpace(chains[name]), "\n") {
			if l != jump && !strings.Contains(string(got), l+"\n") {
				t.Errorf("%s lost %q:\n%s", name, l, got)
			}
		}
	}
}
