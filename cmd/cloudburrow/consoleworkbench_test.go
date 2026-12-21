package main

import (
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// TestWorkbenchStartAndResetAnswerOnceStarted (#3347): an instance's Start
// and Reset answer once their operation has started, as Google's
// StartInstance and ResetInstance do, so Reset's confirm dialog closes on
// the request and the kernel's start goes on in the notifications. Stop,
// which ends at once, is still performed within the request.
func TestWorkbenchStartAndResetAnswerOnceStarted(t *testing.T) {
	var p console.Provider = workbenchProvider{}
	sa, ok := p.(console.StartingActor)
	if !ok {
		t.Fatal("the Workbench instances provider is not a console.StartingActor")
	}
	for action, want := range map[string]bool{"start": true, "reset": true, "stop": false, "open-jupyterlab": false} {
		if got := sa.Starts(action); got != want {
			t.Errorf("Starts(%q) = %v, want %v", action, got, want)
		}
	}
}
