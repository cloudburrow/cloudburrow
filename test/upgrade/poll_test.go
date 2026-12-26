//go:build upgrade

package upgrade

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A poll the test's time cuts short reports what it last saw, the VM's
// status, not only the call its context ended (#3430); it needs no
// instance, so CI's TestSeedFailures step is where it runs.
func TestSeedFailuresPollKeepsTheLastState(t *testing.T) {
	old := pollEvery
	pollEvery = time.Millisecond
	t.Cleanup(func() { pollEvery = old })
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	err := poll(ctx, time.Hour, func() error {
		if n++; n < 3 {
			return errors.New("the VM is TERMINATED")
		}
		cancel()
		return ctx.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "the VM is TERMINATED") || !errors.Is(err, context.Canceled) {
		t.Errorf("poll = %v; want the VM's last status and that the time ran out", err)
	}
	if err := poll(context.Background(), 0, func() error { return errors.New("not yet") }); err == nil || err.Error() != "not yet" {
		t.Errorf("poll past its own limit = %v", err)
	}
	if d := testBudget(t, time.Second); d != time.Second {
		t.Errorf("testBudget = %s; want the shorter bound", d)
	}
	if end, ok := t.Deadline(); ok {
		if d := testBudget(t, 1000*time.Hour); d > time.Until(end)-evidenceTime+time.Second {
			t.Errorf("testBudget = %s; want %s kept before %s", d, evidenceTime, end)
		}
	}
}
