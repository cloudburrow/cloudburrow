package backupdr

import (
	"fmt"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// TestApplianceMethodsAnswer501NamingThem (#2623): the six data source
// methods of the backup/recovery appliance's protocol, the ones
// tools/coverage marks unimplemented, answer 501 with a message naming
// the method.
func TestApplianceMethodsAnswer501NamingThem(t *testing.T) {
	s := NewServer("", &fakeSQL{runs: map[string]Run{}}, "")
	const ds = "/v1/projects/p/locations/us-central1/backupVaults/v/dataSources/d:"
	for _, verb := range []string{"initiateBackup", "finalizeBackup", "abandonBackup", "fetchAccessToken", "setInternalStatus", "remove"} {
		id := "backupdr.projects.locations.backupVaults.dataSources." + verb
		code, out := call(t, s, "POST", ds+verb, "{}")
		if msg := fmt.Sprint(out["error"]); code != 501 || !apierror.NamesMethod(msg, id) {
			t.Errorf("%s = %d %s; want 501 naming the method", id, code, msg)
		}
	}
}
