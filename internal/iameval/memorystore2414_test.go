package iameval

import (
	"strings"
	"testing"
)

// TestRedisClusterV1Beta1Rows (#2414): every Redis Cluster v1 method is
// checked over v1beta1 with v1's permission, and v1beta1's service is in
// the table of services.
func TestRedisClusterV1Beta1Rows(t *testing.T) {
	const v1, beta = "/google.cloud.redis.cluster.v1.CloudRedisCluster/", "/google.cloud.redis.cluster.v1beta1.CloudRedisCluster/"
	n := 0
	for full, m := range RedisCluster.Methods {
		if !strings.HasPrefix(full, v1) {
			continue
		}
		n++
		b, ok := RedisCluster.Methods[beta+strings.TrimPrefix(full, v1)]
		if !ok || b.Permission != m.Permission || b.Field != m.Field {
			t.Errorf("%s over v1beta1: %+v, %v; want %+v", full, b, ok, m)
		}
	}
	if n != 19 {
		t.Errorf("%d v1 rows, want 19", n)
	}
	if Services["google.cloud.redis.cluster.v1beta1.CloudRedisCluster"] != RedisCluster {
		t.Error("v1beta1's service is not RedisCluster's")
	}
}
