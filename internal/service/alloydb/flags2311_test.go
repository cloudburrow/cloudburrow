package alloydb

import (
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestSystemManagedFlags2311: shared_preload_libraries is system-managed
// ("Requests to set system-managed flags are rejected"), so it is not a
// supported flag and setting it is INVALID_ARGUMENT on every version;
// pg_prewarm.autoprewarm, which the extensions page says can't be
// configured, is not a flag either.
func TestSystemManagedFlags2311(t *testing.T) {
	if _, ok := flagByName("shared_preload_libraries"); ok {
		t.Error("shared_preload_libraries is a supported flag")
	}
	for _, v := range []alloydbpb.DatabaseVersion{alloydbpb.DatabaseVersion_POSTGRES_14, alloydbpb.DatabaseVersion_POSTGRES_18} {
		err := checkFlags(map[string]string{"shared_preload_libraries": "pg_prewarm"}, v)
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "system-managed") {
			t.Errorf("%s: shared_preload_libraries: %v, want INVALID_ARGUMENT, system-managed", v, err)
		}
		if err := checkFlags(map[string]string{"pg_prewarm.autoprewarm": "on"}, v); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: pg_prewarm.autoprewarm: %v, want INVALID_ARGUMENT", v, err)
		}
	}
}
