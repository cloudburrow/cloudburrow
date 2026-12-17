package k8s

import (
	"context"
	"strings"
)

// An exec's stdin that ends can lose what came just before its end: kubectl
// sends the data and then closes the stream, and the close can reach the
// container's process first, which then reads end of file early. A file
// copied with `kubectl exec -i -- sh -c "cat > F"` then arrives short, or
// empty when it is small (#3124; main run 50141835589: 0 of a 206 byte file,
// twice in a row; main run 38919188966: a short RDB file; the race
// kubernetes/kubernetes#112834 reports for dd). RunHeld never closes
// kubectl's stdin before kubectl exits, so there is no close to race the
// data: the command run reads exactly as many bytes as it is sent (head -c
// N) and ends by itself.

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
