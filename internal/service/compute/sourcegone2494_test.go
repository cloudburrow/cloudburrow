package compute

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// TestSourceGone2494: a disk whose source snapshot's storage went before
// the copy read it (a vault force-deleted during a restore) fails its
// insert with the snapshot's notFound; other errors pass through.
func TestSourceGone2494(t *testing.T) {
	snap := "projects/p/global/snapshots/s1"
	err := sourceGone(fmt.Errorf("copy a to b: %w", ErrSourceGone), obj{"sourceSnapshot": snap})
	var ae *apiError
	if !errors.As(err, &ae) || ae.code != http.StatusNotFound || err.Error() != "The resource '"+snap+"' was not found" {
		t.Errorf("source gone: %v, want 404 The resource '%s' was not found", err, snap)
	}
	other := errors.New("boom")
	if got := sourceGone(other, obj{"sourceSnapshot": snap}); got != other {
		t.Errorf("another error: %v, want it unchanged", got)
	}
	if got := sourceGone(ErrSourceGone, obj{}); !errors.Is(got, ErrSourceGone) {
		t.Errorf("no sourceSnapshot: %v, want ErrSourceGone", got)
	}
}
