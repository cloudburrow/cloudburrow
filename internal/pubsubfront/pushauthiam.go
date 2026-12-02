package pubsubfront

// The Pub/Sub service agent's permission at push delivery (#2341), with
// `up --iam-enforcement=on`. Google's push authentication page
// (https://docs.cloud.google.com/pubsub/docs/authenticate-push-subscriptions,
// read 2026-11-30): "To create the token, Pub/Sub must call an internal
// Google service using a separate signing service account identity, which
// is the service agent service-${PROJECT_NUMBER}@gcp-sa-pubsub.iam.gserviceaccount.com.
// This signing service account must have the
// iam.serviceAccounts.getOpenIdToken permission or a Service Account Token
// Creator role (roles/iam.serviceAccountTokenCreator) on the push auth
// service account (or on any ancestor resource, such as the project, of
// the push auth service account)." Cloud Run's Pub/Sub tutorial
// (https://docs.cloud.google.com/run/docs/tutorials/pubsub, read
// 2026-11-30) says when that needs a grant: "If your project was created on
// or before April 8, 2021, you must grant the iam.serviceAccountTokenCreator
// role to the service agent ... However, if your project was created after
// that date, you do not need to grant it this role because it has the
// roles/pubsub.serviceAgent role with identical permissions."
//
// So the permission is checked for every push, by the host's evaluator:
// the agent of the subscription's project holds it by a grant on the
// account, its project or their ancestors, or, every project here being
// created after that date, by roles/pubsub.serviceAgent on its own project,
// which reaches the accounts of that project and no other. That role is
// implicit: no project's policy lists it, and it cannot be removed (Google
// lists the binding and lets it be removed). A push whose agent lacks the
// permission is not sent: the relay answers the emulator 502, which retries
// it as any failed push, the message kept, and it is delivered once the
// permission is granted. What Google's endpoint sees then (nothing, or a
// request without the header) is UNVERIFIED (re-read 2026-11-30: the pages
// above and https://docs.cloud.google.com/pubsub/docs/push-troubleshooting
// do not say).
// Setting the account is checked too: actAs on it (enforce.go).

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
)

// pushSignerPermission is what the agent needs on the push auth account.
const pushSignerPermission = "iam.serviceAccounts.getOpenIdToken"

// pushSignerCache is how long a push signer check's answer is trusted.
var pushSignerCache = 2 * time.Second

// checkPushSigner refuses a push of sub with a token of account when the
// Pub/Sub service agent of sub's project does not hold getOpenIdToken on
// account; nil with enforcement off, or for the agent's own token.
func (f *Front) checkPushSigner(ctx context.Context, sub, account string) error {
	if !f.iamCheck.Enabled() {
		return nil
	}
	project := projectOf(sub)
	agent := pushServiceAgent(sub)
	if strings.EqualFold(account, agent) {
		return nil
	}
	key := sub + "\x00" + account
	f.mu.Lock()
	c, ok := f.pushSigners[key]
	f.mu.Unlock()
	if ok && time.Since(c.at) < pushSignerCache {
		return c.err
	}
	err := f.checkPushSignerNow(ctx, project, agent, account)
	f.mu.Lock()
	if f.pushSigners == nil {
		f.pushSigners = map[string]writerCheck{}
	}
	f.pushSigners[key] = writerCheck{at: time.Now(), err: err}
	f.mu.Unlock()
	return err
}

func (f *Front) checkPushSignerNow(ctx context.Context, project, agent, account string) error {
	res, saProject := serviceAccountResource(account, project)
	req := iamcheck.Request{AgentDomain: pubsubAgentDomain, AgentProject: project, Service: "iam.googleapis.com",
		Permissions: []string{pushSignerPermission}, Resource: res, Type: "iam.googleapis.com/ServiceAccount",
		Project: saProject, HostPolicies: []string{res}}
	if saProject == project {
		// The agent's roles/pubsub.serviceAgent on its own project.
		req.Own = append(req.Own, iamcheck.Policy{Resource: "//cloudresourcemanager.googleapis.com/projects/" + project,
			Policy: &iampolicy.Stored{Bindings: []iampolicy.Binding{{Role: "roles/pubsub.serviceAgent", Members: []string{"serviceAccount:" + agent}}}}})
	}
	d, err := f.iamCheck.Check(ctx, req)
	if err != nil {
		return fmt.Errorf("IAM check unavailable: %v", err)
	}
	if !d.Holds(pushSignerPermission) {
		return fmt.Errorf("the Pub/Sub service agent %s does not hold %s on the push auth service account %s",
			agentName(d, project), pushSignerPermission, account)
	}
	return nil
}
