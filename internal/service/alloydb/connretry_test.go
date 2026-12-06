package alloydb

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestRetryTransientConnect: a connection the tunnel dropped before the
// server answered is tried again, as is the server's "starting up"; an
// answer from the server (a wrong password) and the caller's own deadline
// are not (main run 47667083504: AlloyDB Studio's options call failed on
// one dropped connection).
func TestRetryTransientConnect(t *testing.T) {
	ctx := context.Background()
	run := func(errs ...error) (int, error) {
		n := 0
		_, err := retryTransient(ctx, func() (struct{}, error) {
			n++
			if n <= len(errs) {
				return struct{}{}, errs[n-1]
			}
			return struct{}{}, nil
		})
		return n, err
	}
	if n, err := run(io.ErrUnexpectedEOF); err != nil || n != 2 {
		t.Errorf("a dropped connection, then a good one: %d attempts, %v", n, err)
	}
	if n, err := run(&pgconn.PgError{Code: "57P03"}, &pgconn.PgError{Code: "57P03"}); err != nil || n != 3 {
		t.Errorf("a server starting up: %d attempts, %v", n, err)
	}
	auth := &pgconn.PgError{Code: "28P01", Message: "password authentication failed"}
	if n, err := run(auth); !errors.Is(err, auth) || n != 1 {
		t.Errorf("a wrong password: %d attempts, %v; want 1 attempt and its error", n, err)
	}
	if n, err := run(context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) || n != 1 {
		t.Errorf("a deadline: %d attempts, %v", n, err)
	}
	drops := make([]error, 10)
	for i := range drops {
		drops[i] = io.EOF
	}
	start := time.Now()
	if n, err := run(drops...); !errors.Is(err, io.EOF) || n != connectAttempts {
		t.Errorf("a tunnel that stays down: %d attempts, %v; want %d and its error", n, err, connectAttempts)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("retrying took %v", d)
	}
	// A cancelled caller is not kept waiting for the next attempt.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	n := 0
	if _, err := retryTransient(cctx, func() (int, error) { n++; return 0, io.EOF }); err == nil || n != 1 {
		t.Errorf("a cancelled caller: %d attempts, %v", n, err)
	}
}
