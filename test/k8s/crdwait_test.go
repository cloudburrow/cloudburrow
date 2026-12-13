//go:build integration

package k8s

import "testing"

// TestCRDEstablishedReading covers how waitCRDEstablished reads a CRD
// (#2620), including the "conditions": null a fresh CRD carries, which made
// kubectl wait fail at once.
func TestCRDEstablishedReading(t *testing.T) {
	for _, c := range []struct {
		name, crd string
		want      bool
	}{
		{"conditions null", `{"metadata":{"generation":1},"status":{"conditions":null,"storedVersions":["v1"]}}`, false},
		{"no status", `{"metadata":{"generation":1}}`, false},
		{"names accepted only", `{"metadata":{"generation":1},"status":{"conditions":[{"type":"NamesAccepted","status":"True"}]}}`, false},
		{"established false", `{"metadata":{"generation":1},"status":{"conditions":[{"type":"Established","status":"False","reason":"Installing"}]}}`, false},
		{"established for an older generation", `{"metadata":{"generation":2},"status":{"conditions":[{"type":"Established","status":"True","observedGeneration":1}]}}`, false},
		{"status observed an older generation", `{"metadata":{"generation":2},"status":{"observedGeneration":1,"conditions":[{"type":"Established","status":"True"}]}}`, false},
		{"established", `{"metadata":{"generation":1},"status":{"conditions":[{"type":"NamesAccepted","status":"True"},{"type":"Established","status":"True"}]}}`, true},
		{"established for this generation", `{"metadata":{"generation":2},"status":{"conditions":[{"type":"Established","status":"True","observedGeneration":2}]}}`, true},
	} {
		got, state, err := crdEstablished([]byte(c.crd))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: established = %v (%s), want %v", c.name, got, state, c.want)
		}
	}
	if _, _, err := crdEstablished([]byte("not json")); err == nil {
		t.Error("a CRD that is not JSON was read without an error")
	}
}
