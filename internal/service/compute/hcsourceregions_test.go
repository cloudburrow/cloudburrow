package compute

import "testing"

// TestHealthCheckSourceRegions: the restrictions of a health check with
// sourceRegions, which Cloud DNS's routing policies probe external
// endpoints with (#2350).
func TestHealthCheckSourceRegions(t *testing.T) {
	three := []string{"us-central1", "us-east1", "europe-west1"}
	for _, c := range []struct {
		name string
		sr   []string
		typ  string
		o    obj
		sub  obj
		ok   bool
	}{
		{"three regions, 30 s", three, "TCP", obj{"checkIntervalSec": 30.0}, obj{}, true},
		{"two regions", three[:2], "TCP", obj{"checkIntervalSec": 30.0}, obj{}, false},
		{"not a region", []string{"us-central1", "us-east1", "nowhere"}, "HTTP", obj{"checkIntervalSec": 30.0}, obj{}, false},
		{"interval under 30", three, "HTTP", obj{"checkIntervalSec": 5.0}, obj{}, false},
		{"SSL", three, "SSL", obj{"checkIntervalSec": 30.0}, obj{}, false},
		{"a TCP request", three, "TCP", obj{"checkIntervalSec": 30.0}, obj{"request": "PING"}, false},
		{"a proxy header", three, "HTTP", obj{"checkIntervalSec": 30.0}, obj{"proxyHeader": "PROXY_V1"}, false},
	} {
		if err := checkSourceRegions(c.sr, c.typ, c.o, c.sub); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
