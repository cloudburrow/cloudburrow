package redisadmin

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// hangShell is a Shell whose copies (sh -c "head -c N > ...") hang until their
// context ends, the first hangs of them, and whose other commands answer
// what answer gives.
type hangShell struct {
	mu     sync.Mutex
	hangs  int // copies still to hang
	copies int
	stored int // bytes the last finished copy wrote
	answer func(argv []string) ([]byte, error)
}

func (s *hangShell) Exec(ctx context.Context, server string, stdin []byte, argv ...string) ([]byte, error) {
	if len(argv) == 3 && argv[0] == "sh" && strings.HasPrefix(argv[2], "head -c ") {
		s.mu.Lock()
		s.copies++
		hang := s.hangs > 0
		if hang {
			s.hangs--
		}
		s.mu.Unlock()
		if hang {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		s.mu.Lock()
		s.stored = len(stdin)
		s.mu.Unlock()
		return nil, nil
	}
	if len(argv) == 3 && argv[0] == "sh" && strings.HasPrefix(argv[2], "wc -c < ") {
		s.mu.Lock()
		defer s.mu.Unlock()
		return []byte(strconv.Itoa(s.stored) + "\n"), nil
	}
	if s.answer != nil {
		return s.answer(argv)
	}
	return nil, nil
}

// loadOnly is a data plane whose Load replicates nothing and succeeds.
type loadOnly struct{ DataPlane }

func (loadOnly) Load(context.Context, string, int) error { return nil }

func loadingInstances() *instances {
	return &instances{dial: func(string, string, string) DataPlane { return loadOnly{} }}
}

func shortLoadTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	was := loadExecTimeout
	loadExecTimeout = d
	t.Cleanup(func() { loadExecTimeout = was })
}

// TestCopyWholeRetriesAHungCopy (#2620, main run 49234822310): a copy into
// the server's pod whose exec never ends is cancelled at its bound and made
// once more, as a short one is, rather than holding the operation for its
// 30 minutes.
func TestCopyWholeRetriesAHungCopy(t *testing.T) {
	shortLoadTimeout(t, 200*time.Millisecond)
	sh := &hangShell{hangs: 1}
	start := time.Now()
	if err := copyWhole(context.Background(), sh, "srv", "/tmp/f", []byte("REDIS0010")); err != nil {
		t.Fatalf("copyWhole after one hung copy: %v", err)
	}
	if sh.copies != 2 {
		t.Errorf("copies = %d, want 2 (the hung one, then one that ended)", sh.copies)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("copyWhole took %v", d)
	}
}

// TestCopyWholeFailsWhenEveryCopyHangs: two hung copies fail the copy,
// naming the bound, not the caller's context.
func TestCopyWholeFailsWhenEveryCopyHangs(t *testing.T) {
	shortLoadTimeout(t, 100*time.Millisecond)
	sh := &hangShell{hangs: 2}
	err := copyWhole(context.Background(), sh, "srv", "/tmp/f", []byte("REDIS0010"))
	if !errors.Is(err, errExecTimeout) || !strings.Contains(err.Error(), "copy the file to the server") {
		t.Fatalf("copyWhole with every copy hung = %v, want the copy's errExecTimeout", err)
	}
}

// TestLoadFailsWhenTheFileServerNeverAnswers: a server for the file that
// never answers PING fails load at its bound, saying so, rather than
// polling until the operation's 30 minutes end.
func TestLoadFailsWhenTheFileServerNeverAnswers(t *testing.T) {
	shortLoadTimeout(t, 300*time.Millisecond)
	sh := &hangShell{answer: func(argv []string) ([]byte, error) {
		if strings.HasSuffix(argv[0], "-cli") && argv[len(argv)-1] == "ping" {
			return []byte("Could not connect to Redis at 127.0.0.1:6380: Connection refused\n"), errors.New("exit status 1")
		}
		return nil, nil
	}}
	start := time.Now()
	err := loadingInstances().load(context.Background(), sh, "srv", "redis", "127.0.0.1:1", "", []byte("REDIS0010"))
	if err == nil || !strings.Contains(err.Error(), "did not answer PING") {
		t.Fatalf("load = %v, want the server that serves the file named", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("load took %v", d)
	}
}

// TestLoadWaitsForAServerStillLoading: one that answers LOADING is up and
// reading a large file, and is waited for past the bound.
func TestLoadWaitsForAServerStillLoading(t *testing.T) {
	shortLoadTimeout(t, 200*time.Millisecond)
	until := time.Now().Add(500 * time.Millisecond)
	sh := &hangShell{answer: func(argv []string) ([]byte, error) {
		if strings.HasSuffix(argv[0], "-cli") && argv[len(argv)-1] == "ping" {
			if time.Now().Before(until) {
				return []byte("LOADING Redis is loading the dataset in memory\n"), nil
			}
			return []byte("PONG\n"), nil
		}
		return nil, nil
	}}
	if err := loadingInstances().load(context.Background(), sh, "srv", "redis", "127.0.0.1:1", "", []byte("REDIS0010")); err != nil {
		t.Fatalf("load of a server still loading past the bound: %v", err)
	}
}
