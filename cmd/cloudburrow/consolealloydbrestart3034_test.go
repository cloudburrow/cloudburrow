package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// TestAlloyDBPageShowsARestartingPrimary3034: while an Edit's restart
// holds a cluster's primary in MAINTENANCE (database flags; the console's
// Edit closes after 5 s, the restart runs on), the cluster stays Ready and
// AlloyDB Studio refuses the primary, as Google's does; the cluster's page
// says so in the primary's row, "Status":"Maintenance", which the browser
// tests' wait (alloyDBBusy, test/browser/alloydb_test.go) reads. Main run
// 49923569636 opened Studio during the restart: its wait read the
// cluster's status alone. Once the primary is READY again, Studio no
// longer refuses it.
func TestAlloyDBPageShowsARestartingPrimary3034(t *testing.T) {
	ctx := context.Background()
	state := filepath.Join(t.TempDir(), "alloydb.json")
	api, err := alloydb.NewServer(state, "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	p := alloyDBProvider{svc: &alloyDBService{api: api, engine: newAlloyDBEngine(config.Config{}, nil)},
		savedQueries: filepath.Join(t.TempDir(), "saved.json")}
	// Without an engine the cluster is made and its primary refused: the
	// primary is written into the saved state, in the state its restart
	// leaves it, and the state read back.
	_, _ = p.Create(ctx, "p1", map[string]string{"clusterId": "vec-cl", "password": "pw", "version": "POSTGRES_17", "region": "us-central1",
		"network": "default", "instanceId": "primary", "cpu": "2"})
	api.Wait()
	cluster := "projects/p1/locations/us-central1/clusters/vec-cl"
	withPrimary := func(s alloydbpb.Instance_State) {
		t.Helper()
		var st map[string]json.RawMessage
		b, err := os.ReadFile(state)
		if err == nil {
			err = json.Unmarshal(b, &st)
		}
		if err != nil {
			t.Fatal(err)
		}
		in, _ := protojson.Marshal(&alloydbpb.Instance{Name: cluster + "/instances/primary", InstanceType: alloydbpb.Instance_PRIMARY,
			State: s, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}})
		st["instances"], _ = json.Marshal([]json.RawMessage{in})
		b, _ = json.Marshal(st)
		if err := os.WriteFile(state, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if p.svc.api, err = alloydb.NewServer(state, "", alloydb.Options{ConnectorHost: "127.0.0.1"}); err != nil {
			t.Fatal(err)
		}
	}
	page := func() string {
		t.Helper()
		d, err := p.Detail(ctx, "p1", []string{cluster})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(d)
		return string(b)
	}
	options := func() error {
		_, err := p.StudioCall(ctx, "p1", "options", json.RawMessage(`{"instance":"`+cluster+`"}`))
		return err
	}
	const refused = "the cluster's primary instance is Maintenance: AlloyDB Studio queries only a running instance"

	withPrimary(alloydbpb.Instance_MAINTENANCE)
	d := page()
	if !strings.Contains(d, `{"label":"Status","value":"Ready"}`) || strings.Contains(d, `{"label":"Status","value":"Maintenance"}`) {
		t.Errorf("during the primary's restart the cluster's own status is not Ready alone: %.600s", d)
	}
	if !strings.Contains(d, `"Status":"Maintenance"`) || !strings.Contains(d, `"status":"MAINTENANCE"`) {
		t.Errorf("the cluster's page does not show its primary in Maintenance: %.600s", d)
	}
	if err := options(); err == nil || err.Error() != refused {
		t.Errorf("Studio's options during the restart = %v, want %q", err, refused)
	}

	withPrimary(alloydbpb.Instance_READY)
	if d := page(); strings.Contains(d, `"Status":"Maintenance"`) || strings.Contains(d, `"status":"MAINTENANCE"`) {
		t.Errorf("the READY primary's row still shows Maintenance: %.600s", d)
	}
	// No engine runs a server here: past the state check, options stops
	// at reading the users.
	if err := options(); err != nil && strings.Contains(err.Error(), "queries only a running instance") {
		t.Errorf("Studio refuses the READY primary: %v", err)
	}
}
