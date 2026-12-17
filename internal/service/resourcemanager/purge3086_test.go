package resourcemanager

import (
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestAPurgeHookCannotBringTheProjectBack: an OnPurge hook (a service's
// per-project reset) that looks the project up through EnsureExists, as
// the services resolving a project ID or number do, must not register the
// purged project again (#3086: Dataplex's reset did, so GetProject still
// found it and CreateProject under the ID was AlreadyExists). It holds for
// POST /admin/purge's Purge and for a purge found on reading a project past
// RetentionPeriod; once the purge is over EnsureExists registers again.
func TestAPurgeHookCannotBringTheProjectBack(t *testing.T) {
	r := New(store.NewMemory())
	now := time.Now()
	r.now = func() time.Time { return now }
	var hookErrs []error
	r.OnPurge(func(id string) error {
		_, err := r.EnsureExists(id)
		if status.Code(err) != codes.NotFound {
			hookErrs = append(hookErrs, err)
		}
		return nil
	})
	for _, id := range []string{"purged-now", "purged-later"} {
		if _, err := r.Create(Project{ProjectID: id}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Delete(id); err != nil {
			t.Fatal(err)
		}
	}

	if err := r.Purge("purged-now"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(RetentionPeriod + time.Hour)
	if _, err := r.Get("purged-later"); status.Code(err) != codes.NotFound {
		t.Errorf("Get past RetentionPeriod = %v, want NotFound", err)
	}
	if len(hookErrs) != 0 {
		t.Errorf("EnsureExists inside a purge hook = %v, want NotFound", hookErrs)
	}
	for _, id := range []string{"purged-now", "purged-later"} {
		if p, err := r.Get(id); status.Code(err) != codes.NotFound {
			t.Errorf("Get(%s) after its purge = %+v, %v; want NotFound", id, p, err)
		}
		if len(r.purging) != 0 {
			t.Errorf("still marked as purging after the hooks: %v", r.purging)
		}
		if _, err := r.Create(Project{ProjectID: id}); err != nil {
			t.Errorf("CreateProject %s after its purge: %v", id, err)
		}
	}
	// Outside a purge EnsureExists registers a project it is asked for.
	if _, err := r.EnsureExists("referred-to"); err != nil {
		t.Errorf("EnsureExists outside a purge: %v", err)
	}
}
