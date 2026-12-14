package compat

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// This file carries no build tag, so `go test ./...` runs its unit test
// without an instance; the compat tests whose fixtures print a "RESULT "
// line call runForResult.

// runForResult runs cmd, a fixture that prints its result as one stdout
// line ("RESULT " and JSON), and returns its stdout alone, for that line,
// and its stdout and stderr together, for a failure message.
//
// The result must never be read from the combined output: `docker run`
// copies the container's stdout and stderr through separate pipes, so a
// stderr write (a logged warning, "the run failed: ...") can land inside a
// long stdout line. Main run 49209574142's TestPythonGCPCDatasets read
// `RESULT {...}the run failed: Job failed with:` that way.
func runForResult(cmd *exec.Cmd) (stdout, combined []byte, err error) {
	var out bytes.Buffer
	all := &lockedBuffer{}
	cmd.Stdout = io.MultiWriter(&out, all)
	cmd.Stderr = all
	err = cmd.Run()
	return out.Bytes(), all.Bytes(), err
}

// lockedBuffer is a bytes.Buffer that two copying goroutines (exec's for
// stdout and for stderr) may write at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// TestRunForResultReadsTheResultFromStdoutAlone: a stderr write in the
// middle of the RESULT line, as main run 49209574142 saw, splits that line
// in the combined output but not in stdout.
func TestRunForResultReadsTheResultFromStdoutAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	const script = `printf 'RESULT {"run": '; printf 'the run failed: Job failed with:\n' >&2; printf '{"state": "FAILED"}}\n'`
	result := func(out []byte) string {
		line := ""
		for _, l := range strings.Split(string(out), "\n") {
			if s, ok := strings.CutPrefix(l, "RESULT "); ok {
				line = s
			}
		}
		return line
	}

	// The failure: the combined output's RESULT line is not JSON.
	both, err := exec.Command("sh", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("sh: %v\n%s", err, both)
	}
	if json.Valid([]byte(result(both))) {
		t.Fatalf("the combined output's RESULT line parsed; the fixture no longer reproduces the split:\n%s", both)
	}

	stdout, combined, err := runForResult(exec.Command("sh", "-c", script))
	if err != nil {
		t.Fatalf("runForResult: %v\n%s", err, combined)
	}
	var res struct {
		Run struct{ State string }
	}
	if err := json.Unmarshal([]byte(result(stdout)), &res); err != nil || res.Run.State != "FAILED" {
		t.Fatalf("the RESULT line from stdout = %q (%v), want the run's JSON", result(stdout), err)
	}
	if !strings.Contains(string(combined), "the run failed: Job failed with:") || !strings.Contains(string(combined), `"FAILED"`) {
		t.Fatalf("the combined output lost a stream:\n%s", combined)
	}
	if strings.Contains(string(stdout), "the run failed") {
		t.Fatalf("stdout holds stderr's text:\n%s", stdout)
	}
}
