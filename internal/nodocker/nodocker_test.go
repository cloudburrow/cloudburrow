package nodocker

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// The guard answers docker, and kind's docker, with a failure and records
// each call; Close puts PATH back. Nothing reaches the real Docker.
func TestGuardAnswersAndRecordsDocker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guard is a shell script")
	}
	before := os.Getenv("PATH")
	g, err := Install()
	if err != nil {
		t.Fatal(err)
	}
	if c := g.Calls(); len(c) != 0 {
		t.Fatalf("calls before any: %q", c)
	}
	out, err := exec.Command("docker", "image", "inspect", "dev.local/x:1").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "#2397") {
		t.Errorf("docker image inspect: %v %s", err, out)
	}
	// What kind and every other child does: find docker on PATH.
	if err := exec.Command("sh", "-c", "docker ps -a").Run(); err == nil {
		t.Error("docker ps through a shell succeeded")
	}
	if got := g.Calls(); strings.Join(got, "|") != "docker image inspect dev.local/x:1|docker ps -a" {
		t.Errorf("calls %q", got)
	}
	g.Close()
	if os.Getenv("PATH") != before {
		t.Errorf("PATH after Close: %s", os.Getenv("PATH"))
	}
	if _, err := os.Stat(g.dir); !os.IsNotExist(err) {
		t.Errorf("the guard's directory is left: %v", err)
	}
}
