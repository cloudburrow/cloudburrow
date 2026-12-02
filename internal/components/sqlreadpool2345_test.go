package components

import (
	"strings"
	"testing"
)

// A Cloud SQL read pool's read endpoint (#1524) serves its nodes' server
// port, and with managed connection pooling on the pool their poolers'
// too (#2345), selecting every node by the pool's label.
func TestSQLReadPoolService(t *testing.T) {
	plain := SQLReadPoolService("rp", "ns", 5432, 0)
	pooled := SQLReadPoolService("rp", "ns", 5432, 6432)
	for _, m := range []string{plain, pooled} {
		for _, want := range []string{"name: " + SQLInstancePrefix + "rp", SQLReadPoolLabel + `: "rp"`, "port: 5432", "targetPort: 5432"} {
			if !strings.Contains(m, want) {
				t.Errorf("the read endpoint's Service lacks %q:\n%s", want, m)
			}
		}
	}
	if strings.Contains(plain, "6432") {
		t.Errorf("a pool without pooling serves a pooler port:\n%s", plain)
	}
	if !strings.Contains(pooled, "name: pooler") || !strings.Contains(pooled, "port: 6432") || !strings.Contains(pooled, "targetPort: 6432") {
		t.Errorf("a pooling pool's read endpoint does not serve 6432:\n%s", pooled)
	}
}
