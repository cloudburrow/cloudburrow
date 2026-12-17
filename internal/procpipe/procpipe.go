// Package procpipe streams what a writer writes into a process's standard
// input without the writer outliving the process.
//
// With an io.Pipe as cmd.Stdin, os/exec copies the pipe into the process
// until the process exits, then stops reading it. A writer still writing
// into the pipe then blocks for good: a cancelled `docker load` left
// tarball.Write blocked, and the job that loaded the image never ended
// (#3088, #3092). Feed closes the pipe's read side once the process has
// exited, so the writer fails instead.
package procpipe

import (
	"errors"
	"io"
	"os/exec"
	"time"
)

// ErrEnded is what writing into the process's input meets once the
// process has exited.
var ErrEnded = errors.New("the process exited before it read all of its input")

// WaitDelay bounds the wait for cmd after its context is done or it has
// exited, when cmd sets no WaitDelay of its own: a child left holding the
// process's output does not keep Feed waiting.
const WaitDelay = 10 * time.Second

// Feed starts cmd with what write writes as its standard input, and waits
// for cmd. werr is write's error (ErrEnded, or wrapping it, when cmd
// exited first); err is cmd's, from Start or Wait (Wait reports
// write's own error too, which os/exec's copy into cmd meets).
func Feed(cmd *exec.Cmd, write func(io.Writer) error) (werr, err error) {
	pr, pw := io.Pipe()
	cmd.Stdin = pr
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = WaitDelay
	}
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		return nil, err
	}
	waited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = pr.CloseWithError(ErrEnded)
		waited <- err
	}()
	werr = write(pw)
	_ = pw.CloseWithError(werr)
	return werr, <-waited
}
