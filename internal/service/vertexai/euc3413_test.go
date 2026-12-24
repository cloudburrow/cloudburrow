package vertexai

import (
	"context"
	"testing"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
)

type callerKey struct{}

// #3413: a runtime's code has its runtime user's credentials only when
// end-user credentials are on and the caller assigning or starting it is
// that user or the instance's owner (Caller ""): another caller, a
// service account included, cannot obtain a user's token this way.
func TestRuntimeEndUserCredentialsNeedTheRuntimeUser3413(t *testing.T) {
	s := NewServer(nil)
	s.SetIdentity(Identity{Caller: func(ctx context.Context) string { c, _ := ctx.Value(callerKey{}).(string); return c }})
	const user = "alice@example.com"
	on := &aiplatformpb.NotebookRuntime{RuntimeUser: user, EucConfig: &aiplatformpb.NotebookEucConfig{}}
	off := &aiplatformpb.NotebookRuntime{RuntimeUser: user, EucConfig: &aiplatformpb.NotebookEucConfig{EucDisabled: true}}
	as := func(c string) context.Context { return context.WithValue(context.Background(), callerKey{}, c) }
	for _, tc := range []struct {
		caller string
		rt     *aiplatformpb.NotebookRuntime
		want   bool
	}{
		{"", on, true},                              // the owner (or enforcement off)
		{user, on, true},                            // the runtime user
		{"ALICE@example.com", on, true},             // emails compare without case
		{"sa@p.iam.gserviceaccount.com", on, false}, // a service account
		{"bob@example.com", on, false},              // another user
		{"", off, false},                            // end-user credentials disabled
		{user, off, false},                          //
		{"", &aiplatformpb.NotebookRuntime{RuntimeUser: ""}, false}, // no runtime user
	} {
		if got := s.eucAllowed(as(tc.caller), tc.rt); got != tc.want {
			t.Errorf("caller %q, eucDisabled %v: eucAllowed = %v, want %v", tc.caller, tc.rt.GetEucConfig().GetEucDisabled(), got, tc.want)
		}
	}
}

// An execution runs as its service account, or as its execution user:
// the creator, or the user it names when the owner creates it; never as
// the instance (#3413).
func TestExecutionIdentityIsNeverTheInstance3413(t *testing.T) {
	for _, tc := range []struct{ sa, user, creator, want string }{
		{"serviceAccount:sa@p.iam.gserviceaccount.com", "", "", "sa@p.iam.gserviceaccount.com"},
		{"", "alice@example.com", "", "alice@example.com"},
		{"", "alice@example.com", "bob@example.com", "bob@example.com"},
	} {
		if got := jobIdentity(tc.sa, tc.user, tc.creator); got != tc.want {
			t.Errorf("jobIdentity(%q, %q, %q) = %q, want %q", tc.sa, tc.user, tc.creator, got, tc.want)
		}
	}
}
