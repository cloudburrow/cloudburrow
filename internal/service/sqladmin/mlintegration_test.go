package sqladmin

import (
	"net/http"
	"strings"
	"testing"
)

// TestMLIntegrationRefusal2420: Google's refusals of
// enableGoogleMlIntegration, and when the server answers model calls.
func TestMLIntegrationRefusal2420(t *testing.T) {
	on := map[string]any{"enableGoogleMlIntegration": true}
	for _, c := range []struct {
		spec Spec
		code int
		want string
	}{
		{Spec{DatabaseVersion: "POSTGRES_17", Tier: "db-custom-2-7680", Settings: on}, 0, ""},
		{Spec{DatabaseVersion: "POSTGRES_12", Tier: "db-custom-2-7680", Settings: on}, 0, ""},
		{Spec{DatabaseVersion: "POSTGRES_11", Tier: "db-custom-2-7680", Settings: on}, http.StatusBadRequest, "supported only on Postgres version 12 or above."},
		{Spec{DatabaseVersion: "POSTGRES_9_6", Tier: "db-custom-2-7680", Settings: on}, http.StatusBadRequest, "supported only on Postgres version 12 or above."},
		{Spec{DatabaseVersion: "POSTGRES_17", Tier: "db-f1-micro", Settings: on}, http.StatusBadRequest, "not supported on shared core instance."},
		{Spec{DatabaseVersion: "POSTGRES_17", Tier: "db-g1-small", Settings: on}, http.StatusBadRequest, "not supported on shared core instance."},
		{Spec{DatabaseVersion: "SQLSERVER_2022_STANDARD", Tier: "db-custom-2-7680", Settings: on}, http.StatusNotImplemented, "enableGoogleMlIntegration"},
		// MySQL (#2428): 8.0.36 and later, not on a shared core.
		{Spec{DatabaseVersion: "MYSQL_8_0", Tier: "db-custom-2-7680", Settings: on}, 0, ""},
		{Spec{DatabaseVersion: "MYSQL_8_0_36", Tier: "db-custom-2-7680", Settings: on}, 0, ""},
		{Spec{DatabaseVersion: "MYSQL_8_0_41", Tier: "db-custom-2-7680", Settings: on}, 0, ""},
		{Spec{DatabaseVersion: "MYSQL_8_4", Tier: "db-custom-2-7680", Settings: on}, 0, ""},
		{Spec{DatabaseVersion: "MYSQL_8_0_35", Tier: "db-custom-2-7680", Settings: on}, http.StatusBadRequest, "Google ML integration API is supported only on MySQL version 8.0.36 or above."},
		{Spec{DatabaseVersion: "MYSQL_8_0_18", Tier: "db-custom-2-7680", Settings: on}, http.StatusBadRequest, "supported only on MySQL version 8.0.36 or above."},
		{Spec{DatabaseVersion: "MYSQL_5_7", Tier: "db-custom-2-7680", Settings: on}, http.StatusBadRequest, "supported only on MySQL version 8.0.36 or above."},
		{Spec{DatabaseVersion: "MYSQL_8_0", Tier: "db-g1-small", Settings: on}, http.StatusBadRequest, "Google ML Integration API is not supported on shared core instance. Please upsize your machine type."},
		{Spec{DatabaseVersion: "MYSQL_5_7", Tier: "db-f1-micro"}, 0, ""},
		{Spec{DatabaseVersion: "POSTGRES_11", Tier: "db-f1-micro"}, 0, ""},
	} {
		err := mlIntegrationRefusal(c.spec)
		if c.code == 0 {
			if err != nil {
				t.Errorf("%s %s: %v", c.spec.DatabaseVersion, c.spec.Tier, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) || statusOf(err) != c.code {
			t.Errorf("%s %s: %v, want %d %q", c.spec.DatabaseVersion, c.spec.Tier, err, c.code, c.want)
		}
	}
	s := Spec{Settings: on, Flags: []Flag{{Name: MLIntegrationFlag, Value: "on"}}}
	if !s.MLIntegrationOn() {
		t.Error("setting and flag on: not on")
	}
	s.Flags[0].Value = "off"
	if s.MLIntegrationOn() {
		t.Error("flag off: on")
	}
	if (Spec{Flags: []Flag{{Name: MLIntegrationFlag, Value: "on"}}}).MLIntegrationOn() {
		t.Error("setting off: on")
	}
}

func statusOf(err error) int {
	if e, ok := err.(*apiError); ok {
		return e.code
	}
	return 0
}
