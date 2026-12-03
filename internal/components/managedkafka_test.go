package components

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestConnectStartWritesSecretsAsTheyAre (#2358 round 6): the workers'
// start script writes each mounted secret's bytes, with no newline added,
// and does not stop on the CB_SECRET_<n>_NAME variables (set -e).
func TestConnectStartWritesSecretsAsTheyAre(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	start := strings.Index(connectStart, "for v in")
	end := strings.Index(connectStart, "done\n")
	if start < 0 || end < start {
		t.Fatalf("connectStart has no secrets loop:\n%s", connectStart)
	}
	// Kubernetes expands a container command first: "$$" is "$", and
	// "$(NAME)" a variable's value.
	if regexp.MustCompile(`\$\$|\$\([A-Za-z_][A-Za-z0-9_]*\)`).MatchString(connectStart) {
		t.Fatalf("connectStart has a $$ or $(NAME) Kubernetes would expand:\n%s", connectStart)
	}
	script := "set -e\n" + strings.ReplaceAll(connectStart[start:end+len("done\n")], "/var/secrets", dir) + "echo reached\n"
	cmd := exec.Command(sh, "-c", script)
	want := map[string]string{"p-s-1": "Root-pass1", "p-t-2": "a'b\"c $x\n"}
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"),
		"CB_SECRET_0=" + want["p-s-1"], "CB_SECRET_0_NAME=p-s-1",
		"CB_SECRET_1=" + want["p-t-2"], "CB_SECRET_1_NAME=p-t-2"}
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "reached") {
		t.Fatalf("the secrets loop: %v\n%s", err, out)
	}
	for name, v := range want {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != v {
			t.Errorf("%s = %q, %v; want %q", name, got, err, v)
		}
	}
}
