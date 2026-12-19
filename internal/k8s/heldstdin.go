package k8s

import (
	"context"
	"strings"
)

// RunHeld never closes kubectl's stdin before kubectl exits: the command an
// exec that copies a file runs reads exactly as many bytes as it is sent
// (head -c N) and ends by itself, so it does not depend on when, or
// whether, the end of stdin reaches it (#3124).
//
// Holding stdin does not keep the data from being lost in the container
// runtime. containerd's CRI exec stops passing the exec's stdin on to the
// process once the copy of the process's stdout has ended, so a command
// that gives its stdout away (sh -c "head -c N > F", head in the shell's
// place) can read nothing, or a short file: main runs 50141835589 and
// 50403128836 copied empty files, both with stdin held (#3237). The command
// must keep the exec's stdout open until it has read stdin
// (redisadmin.copyCommand).

// Holder is an Invoker that can also run kubectl with stdin held open until
// kubectl exits (RunHeld). Subprocess is one; Runner.DoHeld runs any other
// Invoker's Run instead, whose stdin ends after the data.
type Holder interface {
	RunHeld(ctx context.Context, stdin []byte, args ...string) (string, error)
}

// RunHeld execs kubectl, writes stdin to it and leaves its stdin open
// until it exits: Wait closes it then, which also ends a write kubectl did
// not read. A failure is a *RunError, as Run's.
func (s Subprocess) RunHeld(ctx context.Context, stdin []byte, args ...string) (string, error) {
	cmd := s.command(ctx, args)
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", &RunError{Err: err}
	}
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		return "", &RunError{Err: err}
	}
	go func() { _, _ = in.Write(stdin) }()
	if err := cmd.Wait(); err != nil {
		return out.String(), &RunError{Err: err, Stderr: strings.TrimSpace(errOut.String())}
	}
	return out.String(), nil
}

// DoHeld runs kubectl [globals] ARGS as Do does, with stdin written to it
// and held open until kubectl exits (Holder): what an exec that copies a
// file in runs, its command reading exactly len(stdin) bytes. An Invoker
// that is not a Holder runs it with Run, its stdin ending after the data.
// A failure is classified as every other call's is; it is never run again.
func (r *Runner) DoHeld(ctx context.Context, stdin []byte, args ...string) (string, error) {
	h, ok := r.inv.(Holder)
	if !ok {
		return r.Do(ctx, string(stdin), args...)
	}
	out, err := h.RunHeld(ctx, stdin, r.global(args...)...)
	if err != nil {
		return out, &Error{Reason: reasonOf(err.Error()), err: err}
	}
	return out, nil
}
