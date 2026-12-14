package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// script answers each call with the next of its errors, then with nil.
type script struct {
	calls int
	errs  []error
}

func (s *script) Run(_ context.Context, _ string, _ ...string) (string, error) {
	s.calls++
	if s.calls <= len(s.errs) {
		return "", s.errs[s.calls-1]
	}
	return "", nil
}

// raceErr is what kubectl apply prints when another apply created the
// object between its read and its create (main run 49198198654's
// TestRelayServesOfficialClientsByName2689).
var raceErr = &RunError{Err: errors.New("exit status 1"), Stderr: `Error from server (AlreadyExists): error when creating "STDIN": mutatingadmissionpolicies.admissionregistration.k8s.io "cloudburrow-run-k-env" already exists`}

// An apply that lost a create race to a concurrent apply of the same
// object runs again, and then patches what the other created.
func TestApplyRunsAgainAfterLosingACreateRace(t *testing.T) {
	s := &script{errs: []error{raceErr}}
	if err := NewWith(s, "", "", "ns").Apply(context.Background(), "m", ApplyOptions{}); err != nil {
		t.Fatalf("Apply after one lost create race: %v", err)
	}
	if s.calls != 2 {
		t.Errorf("kubectl ran %d times, want 2", s.calls)
	}
}

// The retries are bounded, and the last failure is the one reported.
func TestApplyGivesUpAfterItsTries(t *testing.T) {
	s := &script{errs: []error{raceErr, raceErr, raceErr, raceErr}}
	err := NewWith(s, "", "", "ns").Apply(context.Background(), "m", ApplyOptions{})
	if err == nil || !strings.Contains(err.Error(), "AlreadyExists") {
		t.Fatalf("Apply = %v, want the AlreadyExists failure", err)
	}
	if s.calls != applyCreateRaceTries {
		t.Errorf("kubectl ran %d times, want %d", s.calls, applyCreateRaceTries)
	}
}

// Any other failure, an AlreadyExists that is not a create's among them,
// is reported at once.
func TestApplyDoesNotRetryOtherFailures(t *testing.T) {
	for _, e := range []error{
		&RunError{Err: errors.New("exit status 1"), Stderr: `The Service "s" is invalid: spec.ports: Required value`},
		&RunError{Err: errors.New("exit status 1"), Stderr: `Error from server (AlreadyExists): object is being deleted`},
	} {
		s := &script{errs: []error{e}}
		if err := NewWith(s, "", "", "ns").Apply(context.Background(), "m", ApplyOptions{}); err == nil {
			t.Errorf("Apply after %q = nil", e)
		}
		if s.calls != 1 {
			t.Errorf("after %q kubectl ran %d times, want 1", e, s.calls)
		}
	}
}
