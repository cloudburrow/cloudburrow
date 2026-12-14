package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// gkeNodeStubs are the network tools a node's script calls, as stubs
// that note each call in $STUB/calls. The stub ip keeps whether vpc0
// exists (and its VNI) in $STUB/vpc0, and the stub nft, like nft, refuses
// a ruleset whose dup rule names vpc0 as its device while vpc0 is
// missing ("Error: Interface does not exist"), and notes the VNI of the
// vpc0 each load bound to.
var gkeNodeStubs = map[string]string{
	"ip": `#!/bin/sh
echo "ip $*" >> "$STUB/calls"
case "$*" in
"link show vpc0") [ -f "$STUB/vpc0" ] ;;
"link del vpc0") [ -f "$STUB/vpc0" ] && rm "$STUB/vpc0" ;;
"link add vpc0 type vxlan id "*) set -- $*; echo "$7" > "$STUB/vpc0" ;;
"rule del"*|*" rule del"*) exit 1 ;;
*) exit 0 ;;
esac
`,
	"nft": `#!/bin/sh
f=$2; [ "$f" = - ] && { cat > "$STUB/stdin.nft"; f="$STUB/stdin.nft"; }
if grep -q 'device "vpc0"' "$f" && [ ! -f "$STUB/vpc0" ]; then
  echo "$f:6:64-69: Error: Interface does not exist" >&2
  grep 'device "vpc0"' "$f" >&2
  echo "      ^^^^^^" >&2
  echo "nft failed" >> "$STUB/calls"
  exit 1
fi
if grep -q 'device "vpc0"' "$f"; then echo "nft dup bound to vni $(cat "$STUB/vpc0")" >> "$STUB/calls"; else echo "nft" >> "$STUB/calls"; fi
`,
	"bridge":    "#!/bin/sh\necho \"bridge $*\" >> \"$STUB/calls\"\n",
	"iptables":  "#!/bin/sh\ncase \"$*\" in *\" -D \"*) exit 1;; esac\nexit 0\n",
	"ip6tables": "#!/bin/sh\nexit 0\n",
	"sysctl":    "#!/bin/sh\nexit 0\n",
	"setsid":    "#!/bin/sh\nexit 0\n",
}

// runGKENodeScript runs the node script on conf with the stubs, in dir.
func runGKENodeScript(t *testing.T, dir, conf string) (string, error) {
	t.Helper()
	script := strings.NewReplacer("RUN=/run/cloudburrow-vpc", "RUN="+filepath.Join(dir, "run"),
		"/sys/class/net/eth0/mtu", filepath.Join(dir, "eth0mtu")).Replace(gkeNodeScript)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"), "STUB="+dir)
	cmd.Stdin = strings.NewReader(conf)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestGKENodeMirrorsBeforeItsFirstConfiguration2893 (#2893): Packet
// Mirroring mirrors a node's packets from the moment a policy selects it
// ("Packet Mirroring copies ... traffic" of the mirrored sources
// continuously, vpc/docs/packet-mirroring), even a node the policy
// selected before the node got its network configuration. A node's
// mirror rules name vpc0 as their dup device, which nft resolves when it
// loads them: the script makes vpc0 (down) before it loads the ruleset,
// so its first configuration, mirror rules and all, applies, rather than
// failing on every pass with no vpc0 ever made (main run 49172733506's
// TestPacketMirroringGKENodes2562, its node's nft "Interface does not
// exist" for 3 minutes). A vpc0 made again for a new VNI gets the
// ruleset loaded again after it, so the dup rules bind to the new vpc0,
// not the old one's interface index.
func TestGKENodeMirrorsBeforeItsFirstConfiguration2893(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the node script is POSIX sh")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range gkeNodeStubs {
		if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "eth0mtu"), []byte("1500\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conf := func(vni int) string {
		return "vni " + strconv.Itoa(vni) + "\nmtu 1460\naddr 10.94.0.4\nmac 42:01:0a:5e:00:04\nroute 10.94.0.0/24\nnft\n" +
			"table inet cloudburrow {\n  chain egress {\n    type filter hook output priority filter; policy accept;\n  }\n}\n" +
			"table ip cloudburrow-mirror {\n  chain egress {\n    type filter hook postrouting priority 0; policy accept;\n" +
			"    oifname \"vpc0\" meta l4proto { 17 } counter dup to 10.94.0.3 device \"vpc0\" accept comment \"pm\"\n  }\n}\n"
	}
	calls := func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "calls"))
		_ = os.Remove(filepath.Join(dir, "calls"))
		return string(b)
	}

	// The node's first configuration, a policy already selecting it.
	if out, err := runGKENodeScript(t, dir, conf(7)); err != nil {
		t.Fatalf("first configuration with a mirror rule: %v\n%s", err, out)
	}
	c := calls()
	add, load := strings.Index(c, "ip link add vpc0"), strings.Index(c, "nft dup bound to vni 7")
	if add < 0 || load < 0 || add > load || strings.Contains(c, "nft failed") {
		t.Fatalf("vpc0 must be made before the ruleset loads:\n%s", c)
	}
	if up := strings.Index(c, "ip link set vpc0"); up < load {
		t.Errorf("vpc0 must stay down until the firewall holds:\n%s", c)
	}

	// Again, unchanged: vpc0 is kept, the ruleset reloaded.
	if out, err := runGKENodeScript(t, dir, conf(7)); err != nil {
		t.Fatalf("second pass: %v\n%s", err, out)
	}
	if c := calls(); strings.Contains(c, "ip link add vpc0") || !strings.Contains(c, "nft dup bound to vni 7") {
		t.Errorf("an unchanged configuration must keep vpc0:\n%s", c)
	}

	// A new VNI: vpc0 made again, then the ruleset loaded on it.
	if out, err := runGKENodeScript(t, dir, conf(9)); err != nil {
		t.Fatalf("new VNI: %v\n%s", err, out)
	}
	c = calls()
	add, load = strings.Index(c, "ip link add vpc0 type vxlan id 9"), strings.Index(c, "nft dup bound to vni 9")
	if add < 0 || load < 0 || add > load {
		t.Fatalf("the ruleset must load after vpc0 is made again:\n%s", c)
	}

	// A failing load names nft's error in the last line, which is all the
	// caller (vmTail) keeps with the rule and its caret.
	if err := os.Remove(filepath.Join(dir, "bin", "ip")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "ip"), []byte("#!/bin/sh\necho \"ip $*\" >> \"$STUB/calls\"\ncase \"$*\" in \"link add\"*|\"link show vpc0\"|\"rule del\"*) exit 1;; esac\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, "vpc0"))
	if out, err := runGKENodeScript(t, dir, "vni \nnft\n"+strings.SplitN(conf(9), "nft\n", 2)[1]); err == nil ||
		!strings.Contains(vmTail(out, 3), "cannot apply the firewall rules: Interface does not exist") {
		t.Errorf("a failing load must name nft's error last: %v\n%s", err, out)
	}
}
