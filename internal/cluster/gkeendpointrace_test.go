package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// iptablesRunner keeps a control plane's iptables rules: -C answers
// whether a rule is there, -A adds it and -D removes it. Adding the
// refusal of the old port blocks until release is closed, after the rule
// is in place, as a slow docker exec would.
type iptablesRunner struct {
	mu      sync.Mutex
	rules   map[string]bool
	added   chan struct{}
	release chan struct{}
}

func (r *iptablesRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	line := name + " " + strings.Join(args, " ")
	switch {
	case strings.HasPrefix(line, "docker port"):
		return "127.0.0.1:41234\n", nil
	case strings.HasPrefix(line, "docker network inspect"):
		return "172.18.0.1", nil
	}
	i := strings.Index(line, "iptables ")
	if i < 0 {
		return "", errors.New("unexpected " + line)
	}
	rule := line[i:]
	var op string
	for _, o := range []string{" -C ", " -A ", " -D "} {
		if strings.Contains(rule, o) {
			op = strings.TrimSpace(o)
			rule = strings.Replace(rule, o, " ", 1)
		}
	}
	r.mu.Lock()
	switch op {
	case "-C":
		ok := r.rules[rule]
		r.mu.Unlock()
		if !ok {
			return "", errors.New("no such rule")
		}
		return "", nil
	case "-A":
		r.rules[rule] = true
		r.mu.Unlock()
		if strings.Contains(rule, "REJECT") && r.added != nil {
			close(r.added)
			r.added = nil
			<-r.release
		}
		return "", nil
	case "-D":
		delete(r.rules, rule)
	}
	r.mu.Unlock()
	return "", nil
}

func (r *iptablesRunner) refuses() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for rule := range r.rules {
		if strings.Contains(rule, "REJECT") {
			return true
		}
	}
	return false
}

// The minute's KeepEndpoint, run while a completing rotation closes the
// old port, leaves the old port refused: it waits for the rotation's state
// to be saved instead of reading both ports as serving and taking the
// refusal away (CI run 46314075305, TestGKERotationLocationsAndUpgradeInfo).
func TestKeepEndpointDuringCompletionKeepsTheOldPortRefused(t *testing.T) {
	r := &iptablesRunner{rules: map[string]bool{}, added: make(chan struct{}), release: make(chan struct{})}
	g := &GKE{Dir: t.TempDir(), Runner: r}
	kind := OwnerPrefix + "race"
	if err := os.MkdirAll(filepath.Join(g.Dir, kind), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := g.saveEndpointPorts(kind, endpointState{Serving: defaultAPIPort, Next: spareAPIPort}); err != nil {
		t.Fatal(err)
	}
	added := r.added
	var wg sync.WaitGroup
	wg.Add(2)
	var closeErr, keepErr error
	go func() { defer wg.Done(); closeErr = g.closePreviousEndpoint(context.Background(), kind) }()
	<-added
	go func() { defer wg.Done(); keepErr = g.KeepEndpoint(context.Background(), kind) }()
	time.Sleep(200 * time.Millisecond)
	close(r.release)
	wg.Wait()
	if closeErr != nil || keepErr != nil {
		t.Fatalf("closePreviousEndpoint: %v; KeepEndpoint: %v", closeErr, keepErr)
	}
	if !r.refuses() {
		t.Errorf("after the rotation completed, the old port is no longer refused: %v", r.rules)
	}
	if st := g.endpointPorts(kind); st.Serving != spareAPIPort || st.Next != 0 {
		t.Errorf("endpoint state = %+v, want serving %d alone", st, spareAPIPort)
	}
}
