package procpipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"testing"
	"time"
)

// endless writes until its writer fails, as tarball.Write does with an
// image larger than the pipe's buffer.
func endless(w io.Writer) error {
	chunk := make([]byte, 32<<10)
	for {
		if _, err := w.Write(chunk); err != nil {
			return err
		}
	}
}

// feedReturns runs Feed and fails if it does not return within a minute.
func feedReturns(t *testing.T, cmd *exec.Cmd, write func(io.Writer) error) (werr, err error) {
	t.Helper()
	type result struct{ werr, err error }
	done := make(chan result, 1)
	go func() {
		werr, err := Feed(cmd, write)
		done <- result{werr, err}
	}()
	select {
	case r := <-done:
		return r.werr, r.err
	case <-time.After(time.Minute):
		t.Fatal("Feed never returned: the writer blocks on a pipe the process no longer reads")
		return nil, nil
	}
}

// TestFeedCancelled3092: a process that never reads its input, killed
// because its context is done, ends the write with ErrEnded.
func TestFeedCancelled3092(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	werr, err := feedReturns(t, exec.CommandContext(ctx, "sh", "-c", "exec sleep 60"), endless)
	if err == nil {
		t.Error("Feed of a killed process: err = nil, want its exit")
	}
	if !errors.Is(werr, ErrEnded) {
		t.Errorf("Feed of a killed process: werr = %v, want ErrEnded", werr)
	}
}

// TestFeedExitsEarly3092: a process that exits on its own without reading
// its input ends the write too.
func TestFeedExitsEarly3092(t *testing.T) {
	werr, err := feedReturns(t, exec.Command("sh", "-c", "exit 3"), endless)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Errorf("Feed of a failing process: err = %v, want exit status 3", err)
	}
	if !errors.Is(werr, ErrEnded) {
		t.Errorf("Feed of a failing process: werr = %v, want ErrEnded", werr)
	}
}

// TestFeedReadsAll: a process that reads all of its input gets all of it,
// and neither side fails.
func TestFeedReadsAll(t *testing.T) {
	cmd := exec.Command("sh", "-c", "wc -c")
	var out bytes.Buffer
	cmd.Stdout = &out
	data := bytes.Repeat([]byte("x"), 1<<20)
	werr, err := feedReturns(t, cmd, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
	if werr != nil || err != nil {
		t.Fatalf("Feed = %v, %v; want nil, nil", werr, err)
	}
	if got := bytes.TrimSpace(out.Bytes()); string(got) != "1048576" {
		t.Errorf("the process read %s bytes, want 1048576", got)
	}
	if cmd.WaitDelay != WaitDelay {
		t.Errorf("WaitDelay = %v, want %v", cmd.WaitDelay, WaitDelay)
	}
}

// TestFeedWriteError: write's own error is werr, and the process sees its
// input end. os/exec's copy into the process meets that error too, so Wait
// may report it as well.
func TestFeedWriteError(t *testing.T) {
	boom := errors.New("boom")
	werr, err := feedReturns(t, exec.Command("sh", "-c", "cat >/dev/null"), func(w io.Writer) error {
		_, _ = w.Write([]byte("part"))
		return boom
	})
	if werr != boom {
		t.Errorf("werr = %v, want boom", werr)
	}
	if err != nil && err != boom {
		t.Errorf("err = %v, want nil or boom (cat reads to its input's end)", err)
	}
}
