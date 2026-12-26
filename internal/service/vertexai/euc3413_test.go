package vertexai

import (
	"context"
	"testing"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
)

type callerKey struct{}

// #3413: a runtime's code has its runtime user's credentials only when
// end-user credentials are on and the caller assigning or starting it is
// the instance's owner, or (IAM enforcement on) that user: another caller,
// a service account included, cannot obtain a user's token this way, and
// the owner's runtime runs no post-startup script but the owner's.
func TestRuntimeEndUserCredentialsNeedTheRuntimeUser3413(t *testing.T) {
	s := NewServer(nil)
	caller := func(ctx context.Context) string { c, _ := ctx.Value(callerKey{}).(string); return c }
	s.SetIdentity(Identity{Caller: caller, Owner: func(ctx context.Context) bool { return caller(ctx) == "owner" }})
	st := &notebookStore{ownerTemplates: map[string]bool{"projects/p/locations/l/notebookRuntimeTemplates/mine": true}}
	script := func(tpl string) *aiplatformpb.NotebookRuntime {
		return &aiplatformpb.NotebookRuntime{RuntimeUser: "alice@example.com", EucConfig: &aiplatformpb.NotebookEucConfig{},
			NotebookRuntimeTemplateRef: &aiplatformpb.NotebookRuntimeTemplateRef{NotebookRuntimeTemplate: tpl},
			SoftwareConfig:             &aiplatformpb.NotebookSoftwareConfig{PostStartupScriptConfig: &aiplatformpb.PostStartupScriptConfig{PostStartupScript: "echo hi"}}}
	}
	const user = "alice@example.com"
	on := &aiplatformpb.NotebookRuntime{RuntimeUser: user, EucConfig: &aiplatformpb.NotebookEucConfig{}}
	off := &aiplatformpb.NotebookRuntime{RuntimeUser: user, EucConfig: &aiplatformpb.NotebookEucConfig{EucDisabled: true}}
	as := func(c string) context.Context { return context.WithValue(context.Background(), callerKey{}, c) }
	for _, tc := range []struct {
		caller string
		rt     *aiplatformpb.NotebookRuntime
		want   bool
	}{
		{"owner", on, true}, // the owner
		{"", on, false},     // anyone else with enforcement off
		{"owner", script("projects/p/locations/l/notebookRuntimeTemplates/mine"), true},    // the owner's template's script
		{"owner", script("projects/p/locations/l/notebookRuntimeTemplates/theirs"), false}, // another's script
		{user, on, true},                            // the runtime user
		{"ALICE@example.com", on, true},             // emails compare without case
		{"sa@p.iam.gserviceaccount.com", on, false}, // a service account
		{"bob@example.com", on, false},              // another user
		{"owner", off, false},                       // end-user credentials disabled
		{user, off, false},                          //
		{"owner", &aiplatformpb.NotebookRuntime{RuntimeUser: ""}, false}, // no runtime user
		// The local user is the owner: only the owner's credential runs
		// a runtime as it, not a token minted for its email.
		{"owner", &aiplatformpb.NotebookRuntime{RuntimeUser: LocalUser, EucConfig: &aiplatformpb.NotebookEucConfig{}}, true},
		{LocalUser, &aiplatformpb.NotebookRuntime{RuntimeUser: LocalUser, EucConfig: &aiplatformpb.NotebookEucConfig{}}, false},
	} {
		if got := s.eucAllowed(as(tc.caller), st, tc.rt); got != tc.want {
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
		{"", "alice@example.com", unknownCreator, ""},
	} {
		if got := jobIdentity(tc.sa, tc.user, tc.creator); got != tc.want {
			t.Errorf("jobIdentity(%q, %q, %q) = %q, want %q", tc.sa, tc.user, tc.creator, got, tc.want)
		}
	}
}
