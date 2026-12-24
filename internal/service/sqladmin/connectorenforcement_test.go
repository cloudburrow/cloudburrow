package sqladmin

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// enforcingProv is a fakeProv that records what EnforceConnectors saw.
type enforcingProv struct {
	*fakeProv
	srv  *Server
	emu  sync.Mutex
	last map[string]bool
}

func (p *enforcingProv) EnforceConnectors(_ context.Context, server string) error {
	p.emu.Lock()
	defer p.emu.Unlock()
	if p.last == nil {
		p.last = map[string]bool{}
	}
	p.last[server] = p.srv.DirectRefused(server)
	return nil
}

func (p *enforcingProv) enforced(server string) (bool, bool) {
	p.emu.Lock()
	defer p.emu.Unlock()
	v, ok := p.last[server]
	return v, ok
}

// TestConnectorEnforcement (#1524): REQUIRED refuses direct connections
// (DirectRefused, which the tunnels' gates ask) and has the provisioner
// apply its policy; NOT_REQUIRED takes it back; another value is 400; and
// a Private Service Connect instance cannot have both read replicas and
// connector enforcement.
func TestConnectorEnforcement(t *testing.T) {
	srv := NewServer("", newFake())
	prov := &enforcingProv{fakeProv: newFakeProv(), srv: srv}
	srv.EnableInstanceWrites(prov, "")
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "gated", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", ConnectorEnforcement: "REQUIRED"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	if !srv.DirectRefused("gated") {
		t.Error("an instance created with REQUIRED does not refuse direct connections")
	}
	in, err := svc.Instances.Get("proj", "gated").Do()
	if err != nil || in.Settings.ConnectorEnforcement != "REQUIRED" {
		t.Fatalf("get: %v %+v", err, in)
	}
	eventually := func(want bool) {
		t.Helper()
		for i := 0; i < 200; i++ {
			if v, ok := prov.enforced("gated"); ok && v == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("the provisioner's policy was not made %v", want)
	}
	eventually(true)
	if _, err := svc.Instances.Patch("proj", "gated", &sqladmin.DatabaseInstance{
		Settings: &sqladmin.Settings{ConnectorEnforcement: "SOMETIMES"}}).Do(); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("connectorEnforcement SOMETIMES: %v, want 400", err)
	}
	op, err = svc.Instances.Patch("proj", "gated", &sqladmin.DatabaseInstance{
		Settings: &sqladmin.Settings{ConnectorEnforcement: "NOT_REQUIRED"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	if srv.DirectRefused("gated") {
		t.Error("NOT_REQUIRED still refuses direct connections")
	}
	eventually(false)

	// An instance requiring the connectors with no private services
	// access has no read replica, and one with replicas cannot require
	// them.
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "psc", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", ConnectorEnforcement: "REQUIRED",
			IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: false, ForceSendFields: []string{"Ipv4Enabled"},
				PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{"proj"}}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	for _, master := range []string{"psc", "gated"} {
		if master == "gated" {
			op, err = svc.Instances.Patch("proj", "gated", &sqladmin.DatabaseInstance{
				Settings: &sqladmin.Settings{ConnectorEnforcement: "REQUIRED"}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			wait(t, svc, "proj", op)
		}
		if _, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: master + "-r", MasterInstanceName: master}).Do(); err == nil ||
			!strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "private services access") {
			t.Errorf("a read replica of %s, which requires the connectors: %v, want 400", master, err)
		}
	}
}
