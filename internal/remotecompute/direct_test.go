package remotecompute

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPipelineFailsOnAnyCommand (#2297): a direct copy's pipeline exits
// with its first failed command's status, as the relay checks each end.
func TestPipelineFailsOnAnyCommand(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "st")
	for _, tc := range []struct {
		cmds []string
		want int
		out  string
	}{
		{[]string{"printf abc", "cat", "wc -c"}, 0, "3"},
		{[]string{"printf abc; exit 3", "cat", "wc -c"}, 3, "3"},
		{[]string{"printf abc", "cat >/dev/null; exit 4", "true"}, 4, ""},
		{[]string{"printf abc", "cat", "cat >/dev/null; exit 5"}, 5, ""},
		{[]string{"printf abc"}, 0, "abc"},
	} {
		cmd := exec.Command("sh", "-c", pipeline(tmp, tc.cmds...))
		out, err := cmd.Output()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != tc.want || strings.TrimSpace(string(out)) != tc.out {
			t.Errorf("%q: exit %d, %q; want %d, %q", tc.cmds, code, out, tc.want, tc.out)
		}
		if left, _ := filepath.Glob(tmp + ".*"); len(left) != 0 {
			t.Errorf("%q left %v", tc.cmds, left)
		}
	}
}

// TestRevokeScriptRemovesOnlyTheMoveKeys (#2297): the move's cleanup takes
// its keys out of authorized_keys, and its directories, and leaves the
// rest, CloudBurrow's own key included.
func TestRevokeScriptRemovesOnlyTheMoveKeys(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".cloudburrow", "cloudburrow-move-inst-1234", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".cloudburrow", "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	keys := "ssh-ed25519 AAAAown cloudburrow-inst\n" +
		`restrict,expiry-time="202612010000",command="sh /x/receive" ssh-ed25519 AAAAmove cloudburrow-move-inst-1234` + "\n" +
		"ssh-ed25519 AAAAother cloudburrow-move-instance2-99\n"
	ak := filepath.Join(home, ".ssh", "authorized_keys")
	if err := os.WriteFile(ak, []byte(keys), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", revokeScript(moveTag("inst")+"-"))
	cmd.Env = append(os.Environ(), "HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	b, _ := os.ReadFile(ak)
	if got := string(b); got != "ssh-ed25519 AAAAown cloudburrow-inst\nssh-ed25519 AAAAother cloudburrow-move-instance2-99\n" {
		t.Fatalf("authorized_keys after the cleanup:\n%s", got)
	}
	if info, _ := os.Stat(ak); info.Mode().Perm() != 0o600 {
		t.Fatalf("authorized_keys is %v", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(home, ".cloudburrow", "cloudburrow-move-inst-1234")); !os.IsNotExist(err) {
		t.Fatalf("the move's directory stays: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".cloudburrow", "other")); err != nil {
		t.Fatalf("another directory went: %v", err)
	}
}
