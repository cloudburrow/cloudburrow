package main

import (
	"testing"
	"time"
)

// TestRunDeployBudgetIsTheAdaptersReadyTimeout (#2259): the console's
// Cloud Run deploy waits until the revision is ready for as long as the
// adapter's operation can, and 30 s more for the operation's answer, as a
// Cloud Run instance's create does (#1348), not the default minute, which
// ended a deploy still pulling its image onto a remote compute host. Write
// a function keeps its build's budget.
func TestRunDeployBudgetIsTheAdaptersReadyTimeout(t *testing.T) {
	if got := (runProvider{readyTimeout: 5 * time.Minute}).MutationBudget(); got != 5*time.Minute+30*time.Second {
		t.Errorf("Cloud Run's budget with a 5m ready timeout = %v; want 5m30s", got)
	}
	if got := (runProvider{}).MutationBudget(); got != 0 {
		t.Errorf("Cloud Run's budget with no ready timeout = %v; want 0 (the console's default)", got)
	}
	fn := &functionsProvider{storage: true}
	if got := (runProvider{readyTimeout: 5 * time.Minute, functions: fn}).MutationBudget(); got != fn.MutationBudget() {
		t.Errorf("Cloud Run's budget with Write a function = %v; want the functions build's %v", got, fn.MutationBudget())
	}
}
