// Package sched provides cancellable background work, due-time scheduling and
// bounded retry and backoff over an injected clock, so that tests advance
// virtual time instead of sleeping.
//
// The clock is injected for code CloudBurrow owns. External components cannot
// have their clocks advanced, so waiting on those is bounded polling instead
// (docs/architecture.md §9).
package sched

import (
	"sort"
	"sync"
	"time"
)

// Clock abstracts time so scheduling can be tested deterministically.
type Clock interface {
	Now() time.Time
	// After returns a channel that receives once d has elapsed.
	After(d time.Duration) <-chan time.Time
}

// RealClock is the production clock.
type RealClock struct{}

func (RealClock) Now() time.Time                         { return time.Now() }
func (RealClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// FakeClock is a controllable clock for tests.
//
// Advancing it fires every waiter whose deadline has passed, so a test can
// verify retry and backoff behaviour in microseconds rather than waiting for
// real delays. A test that sleeps to observe a retry is a defect.
type FakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*waiter
}

type waiter struct {
	deadline time.Time
	ch       chan time.Time
}

// NewFakeClock returns a clock started at the given instant.
func NewFakeClock(start time.Time) *FakeClock {
	return &FakeClock{now: start}
}

func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *FakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, &waiter{deadline: c.now.Add(d), ch: ch})
	return ch
}

// AfterAt returns a channel that receives once the clock reaches deadline,
// at once if it already has. The deadline is absolute, so an Advance that
// lands between a caller's Now and its arming cannot move it (#3205).
func (c *FakeClock) AfterAt(deadline time.Time) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if !deadline.After(c.now) {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, &waiter{deadline: deadline, ch: ch})
	return ch
}

// At returns a channel that receives once c reaches deadline.
//
// A loop that sleeps until an absolute time must arm through At rather
// than c.After(deadline.Sub(c.Now())): on a FakeClock an Advance between
// the Now and the After pushes the timer past the deadline by the size of
// the Advance, and the loop sleeps through the time it was waiting for
// (#3205). A clock with an AfterAt arms the absolute deadline atomically;
// on any other the gap is real time already passing, so the timer is late
// only by that gap.
func At(c Clock, deadline time.Time) <-chan time.Time {
	if a, ok := c.(interface {
		AfterAt(time.Time) <-chan time.Time
	}); ok {
		return a.AfterAt(deadline)
	}
	return c.After(deadline.Sub(c.Now()))
}

// Advance moves time forward and fires every waiter whose deadline has passed.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now

	var due []*waiter
	var remaining []*waiter
	for _, w := range c.waiters {
		if !w.deadline.After(now) {
			due = append(due, w)
		} else {
			remaining = append(remaining, w)
		}
	}
	c.waiters = remaining
	c.mu.Unlock()

	// Fire in deadline order so a test observes the same sequence real time
	// would produce.
	sort.Slice(due, func(i, j int) bool { return due[i].deadline.Before(due[j].deadline) })
	for _, w := range due {
		w.ch <- now
	}
}

// HasWaiterAt reports whether a timer is armed for exactly the given
// deadline.
//
// Waiters counts stale timers too — a loop that woke on another channel
// leaves its timer behind — so "some timer exists" does not mean the one a
// test is about to advance past has been armed (#358).
func (c *FakeClock) HasWaiterAt(deadline time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, w := range c.waiters {
		if w.deadline.Equal(deadline) {
			return true
		}
	}
	return false
}

// Waiters reports how many timers are outstanding, so a test can wait for a
// worker to actually arm its timer before advancing.
func (c *FakeClock) Waiters() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}
