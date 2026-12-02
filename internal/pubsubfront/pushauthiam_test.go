package pubsubfront

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
)

// fakeSignerHost is the host's evaluator for the push signer check: the
// agent holds getOpenIdToken by a policy the request carries that binds it
// roles/pubsub.serviceAgent, or by a grant on the account.
type fakeSignerHost struct {
	mu     sync.Mutex
	grants map[string]bool // account resource
	reqs   []iamcheck.Request
}

func (h *fakeSignerHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req iamcheck.Request
	_ = json.NewDecoder(r.Body).Decode(&req)
	h.mu.Lock()
	h.reqs = append(h.reqs, req)
	held := h.grants[req.Resource]
	h.mu.Unlock()
	agent := "serviceAccount:service-"
	for _, p := range req.Own {
		for _, b := range p.Policy.Bindings {
			for _, m := range b.Members {
				if b.Role == "roles/pubsub.serviceAgent" && strings.HasPrefix(m, agent) {
					held = true
				}
			}
		}
	}
	d := iamcheck.Decision{}
	if held {
		d.Held = req.Permissions
	}
	_ = json.NewEncoder(w).Encode(d)
}

// With enforcement on, a push token needs the subscription's Pub/Sub
// service agent to hold iam.serviceAccounts.getOpenIdToken on the account:
// an account of the subscription's project has it by the agent's implicit
// roles/pubsub.serviceAgent there (projects created after April 8, 2021);
// another project's account only by a grant. The agent's own token needs
// nothing; answers are reused for a short while; enforcement off checks
// nothing.
func TestPushSignerNeedsGetOpenIdToken(t *testing.T) {
	host := &fakeSignerHost{grants: map[string]bool{}}
	srv := httptest.NewServer(host)
	t.Cleanup(srv.Close)
	defer func(d time.Duration) { pushSignerCache = d }(pushSignerCache)
	pushSignerCache = 0
	f := &Front{}
	ctx := context.Background()
	sub := "projects/proj-one/subscriptions/s"
	if err := f.checkPushSigner(ctx, sub, "x@other.iam.gserviceaccount.com"); err != nil {
		t.Fatalf("enforcement off: %v", err)
	}
	f.UseIAMCheck(&iamcheck.Client{Base: srv.URL})

	if err := f.checkPushSigner(ctx, sub, "pusher@proj-one.iam.gserviceaccount.com"); err != nil {
		t.Errorf("an account of the subscription's project: %v", err)
	}
	r := host.reqs[len(host.reqs)-1]
	if r.AgentDomain != pubsubAgentDomain || r.AgentProject != "proj-one" || r.Resource != "projects/proj-one/serviceAccounts/pusher@proj-one.iam.gserviceaccount.com" ||
		len(r.Permissions) != 1 || r.Permissions[0] != "iam.serviceAccounts.getOpenIdToken" || len(r.HostPolicies) != 1 || len(r.Own) != 1 {
		t.Errorf("the check asked %+v", r)
	}
	other := "pusher@proj-two.iam.gserviceaccount.com"
	err := f.checkPushSigner(ctx, sub, other)
	if err == nil || !strings.Contains(err.Error(), "getOpenIdToken") || !strings.Contains(err.Error(), "gcp-sa-pubsub") {
		t.Errorf("another project's account without a grant: %v", err)
	}
	if r := host.reqs[len(host.reqs)-1]; len(r.Own) != 0 || r.Project != "proj-two" {
		t.Errorf("another project's account was asked with %+v; want no implicit role and its project", r)
	}
	host.mu.Lock()
	host.grants["projects/proj-two/serviceAccounts/"+other] = true
	host.mu.Unlock()
	if err := f.checkPushSigner(ctx, sub, other); err != nil {
		t.Errorf("after the grant: %v", err)
	}
	n := len(host.reqs)
	if err := f.checkPushSigner(ctx, sub, pushServiceAgent(sub)); err != nil || len(host.reqs) != n {
		t.Errorf("the agent's own token: %v, %d checks", err, len(host.reqs)-n)
	}
	// Answers are reused for pushSignerCache.
	pushSignerCache = time.Hour
	host.mu.Lock()
	host.grants["projects/proj-two/serviceAccounts/"+other] = false
	host.mu.Unlock()
	_ = f.checkPushSigner(ctx, sub, other)
	n = len(host.reqs)
	if err := f.checkPushSigner(ctx, sub, other); len(host.reqs) != n {
		t.Errorf("a second check within the cache asked again (%v)", err)
	}
}
