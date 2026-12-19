package redisadmin

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// copyTarget is the file a copy's shell command (copyCommand) writes.
func copyTarget(cmd string) string {
	_, file, _ := strings.Cut(cmd, " > ")
	file, _, _ = strings.Cut(file, " && ")
	return file
}

// heldShell runs each program on this machine, its stdin written and held
// open until the program ends, as the provisioner's exec holds it (#3124).
type heldShell struct{}

func (heldShell) Exec(ctx context.Context, _ string, stdin []byte, argv ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if stdin == nil {
		return cmd.Output()
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _, _ = in.Write(stdin) }() // closed by Wait, once the program ends
	err = cmd.Wait()
	return out.Bytes(), err
}

// #3124: main run 50141835589's self-service maintenance copied a 206 byte
// RDB file into the server's pod, and both copies arrived empty: the end of
// the exec's stdin overtook its data. The exec now holds stdin open until
// the copy ends, so the copy must end by itself once it has read the data:
// it reads exactly len(data) bytes, where `cat > file` would wait for an end
// that does not come until the copy's bound.
func TestCopyEndsWithoutTheEndOfStdin3124(t *testing.T) {
	defer func(d time.Duration) { loadExecTimeout = d }(loadExecTimeout)
	loadExecTimeout = 5 * time.Second
	dir := t.TempDir()
	ctx := context.Background()
	for _, data := range [][]byte{[]byte("REDIS0011\xfe\x00\x00"), bytes.Repeat([]byte{0, 1, 2, 0xff}, 300_000)} {
		file := filepath.Join(dir, "cloudburrow-import.rdb")
		start := time.Now()
		if err := copyWhole(ctx, heldShell{}, "s", file, data); err != nil {
			t.Fatalf("copyWhole of %d bytes: %v", len(data), err)
		}
		if took := time.Since(start); took > loadExecTimeout {
			t.Errorf("copyWhole of %d bytes took %s: the copy waited for the end of stdin", len(data), took)
		}
		if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, data) {
			t.Errorf("the file holds %d bytes, %v; want the %d copied", len(got), err, len(data))
		}
	}

	// What it replaced: a copy to the end of stdin does not end while the
	// exec holds stdin open.
	ectx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := (heldShell{}).Exec(ectx, "s", []byte("abc"), "sh", "-c", "cat > "+filepath.Join(dir, "cat")); err == nil {
		t.Errorf("cat > file ended with stdin held open; the held stdin is not being held")
	}
}
