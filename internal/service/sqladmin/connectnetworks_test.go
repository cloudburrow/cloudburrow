package sqladmin

import (
	"net/http/httptest"
	"reflect"
	"testing"
)

// TestConnectNetworks: a Managed Kafka Connect worker's relay names its
// networks (#2358 round 5); on the instance's own network its PRIVATE
// address is the one pods dial.
func TestConnectNetworks(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	if _, ok := connectNetworks(r); ok {
		t.Error("no header")
	}
	r.Header.Set(ConnectNetworksHeader, "projects/p/global/networks/a, projects/p/global/networks/b")
	if got, ok := connectNetworks(r); !ok || !reflect.DeepEqual(got, []string{"projects/p/global/networks/a", "projects/p/global/networks/b"}) {
		t.Errorf("networks: %v %v", got, ok)
	}
	r.Header.Set(ConnectNetworksHeader, "")
	if got, ok := connectNetworks(r); !ok || len(got) != 0 {
		t.Errorf("an empty header (a Connect cluster with no network): %v %v", got, ok)
	}
	ips := []any{map[string]any{"type": "PRIMARY", "ipAddress": "h"}, map[string]any{"type": "PRIVATE", "ipAddress": "10.1.2.3"}}
	got := privateAt(ips, "i.p.us-central1.sql.cloudburrow.internal")
	if got[1].(map[string]any)["ipAddress"] != "i.p.us-central1.sql.cloudburrow.internal" || got[0].(map[string]any)["ipAddress"] != "h" {
		t.Errorf("privateAt: %v", got)
	}
}
