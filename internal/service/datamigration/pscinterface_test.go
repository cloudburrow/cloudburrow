package datamigration

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	dmsrest "google.golang.org/api/datamigration/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// TestPrivateConnectionPSCInterface (#2257 round 6), through the official
// REST client: a private connection's pscInterfaceConfig connects to its
// network attachment as the project's tenant project and is CREATED; a
// malformed attachment, one in another region, two connectivities at once
// and validateOnly on a VPC peering are refused; reserved public IPs are
// UNIMPLEMENTED; validateOnly names the tenant project and creates
// nothing; an attachment that refuses the producer fails the create, or
// leaves it FAILED with skipValidation; a source profile takes the private
// connection, which cannot be deleted while used, and deleting it
// releases the interface.
func TestPrivateConnectionPSCInterface(t *testing.T) {
	connected := map[string]string{}
	refuse := false
	s, err := NewServer("", Options{Backend: newFake(), CloudSQL: true, Poll: 10 * time.Millisecond,
		NetworkAttachment: func(link, producer, key string) (string, error) {
			if refuse {
				return "", errors.New("the producer project is in the reject list")
			}
			if !strings.HasPrefix(producer, "dms-tp-") {
				t.Errorf("producer %q", producer)
			}
			connected[key] = link
			return "10.9.0.2", nil
		},
		ReleaseNetworkAttachment: func(link, key string) { delete(connected, key) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	srv := httptest.NewServer(NewRESTHandler(s))
	t.Cleanup(srv.Close)
	c, err := dmsrest.NewService(context.Background(), option.WithEndpoint(srv.URL+"/"), option.WithoutAuthentication(), option.WithHTTPClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	pcs := c.Projects.Locations.PrivateConnections
	const parent = "projects/p1/locations/us-central1"
	att := "projects/p1/regions/us-central1/networkAttachments/dms"
	code := func(err error) int {
		var e *googleapi.Error
		if errors.As(err, &e) {
			return e.Code
		}
		return 0
	}
	for _, b := range []struct {
		why  string
		pc   *dmsrest.PrivateConnection
		want int
	}{
		{"nothing", &dmsrest.PrivateConnection{}, 400},
		{"a malformed attachment", &dmsrest.PrivateConnection{PscInterfaceConfig: &dmsrest.PscInterfaceConfig{NetworkAttachment: "dms"}}, 400},
		{"another region's attachment", &dmsrest.PrivateConnection{PscInterfaceConfig: &dmsrest.PscInterfaceConfig{
			NetworkAttachment: "projects/p1/regions/us-east1/networkAttachments/dms"}}, 400},
		{"two connectivities", &dmsrest.PrivateConnection{PscInterfaceConfig: &dmsrest.PscInterfaceConfig{NetworkAttachment: att},
			VpcPeeringConfig: &dmsrest.VpcPeeringConfig{VpcName: "projects/p1/global/networks/default", Subnet: "10.8.0.0/29"}}, 400},
		{"reserved public IPs", &dmsrest.PrivateConnection{ReservedPublicIpConfig: &dmsrest.ReservedPublicIpConfig{NatIpsCount: 2}}, 501},
	} {
		if _, err := pcs.Create(parent, b.pc).PrivateConnectionId("bad").Do(); code(err) != b.want {
			t.Errorf("%s: %v, want %d", b.why, err, b.want)
		}
	}
	if _, err := pcs.Create(parent, &dmsrest.PrivateConnection{VpcPeeringConfig: &dmsrest.VpcPeeringConfig{
		VpcName: "projects/p1/global/networks/default", Subnet: "10.8.0.0/29"}}).PrivateConnectionId("bad").ValidateOnly(true).Do(); code(err) != 400 {
		t.Errorf("validateOnly on a VPC peering: %v", err)
	}
	op, err := pcs.Create(parent, &dmsrest.PrivateConnection{PscInterfaceConfig: &dmsrest.PscInterfaceConfig{NetworkAttachment: att}}).
		PrivateConnectionId("psc").ValidateOnly(true).Do()
	if err != nil || !op.Done || op.Error != nil || !strings.Contains(string(op.Metadata), TenantProject("p1")) {
		t.Fatalf("validateOnly: %+v %v", op, err)
	}
	if _, err := pcs.Get(parent + "/privateConnections/psc").Do(); code(err) != 404 || len(connected) != 0 {
		t.Fatalf("validateOnly created it: %v %v", err, connected)
	}
	refuse = true
	if _, err := pcs.Create(parent, &dmsrest.PrivateConnection{PscInterfaceConfig: &dmsrest.PscInterfaceConfig{NetworkAttachment: att}}).
		PrivateConnectionId("psc").Do(); code(err) != 400 {
		t.Errorf("a refusing attachment: %v", err)
	}
	if _, err := pcs.Create(parent, &dmsrest.PrivateConnection{PscInterfaceConfig: &dmsrest.PscInterfaceConfig{NetworkAttachment: att}}).
		PrivateConnectionId("failed").SkipValidation(true).Do(); err != nil {
		t.Fatal(err)
	}
	if got, _ := pcs.Get(parent + "/privateConnections/failed").Do(); got == nil || got.State != "FAILED" || got.Error == nil {
		t.Errorf("skipValidation on a refusing attachment: %+v", got)
	}
	refuse = false
	if _, err := pcs.Create(parent, &dmsrest.PrivateConnection{DisplayName: "PSC", PscInterfaceConfig: &dmsrest.PscInterfaceConfig{NetworkAttachment: att}}).
		PrivateConnectionId("psc").Do(); err != nil {
		t.Fatal(err)
	}
	name := parent + "/privateConnections/psc"
	got, err := pcs.Get(name).Do()
	if err != nil || got.State != "CREATED" || got.PscInterfaceConfig == nil || got.PscInterfaceConfig.NetworkAttachment != att ||
		got.VpcPeeringConfig != nil || connected[name] != att {
		t.Fatalf("the private connection: %+v %v (connected %v)", got, err, connected)
	}
	list, err := pcs.List(parent).Do()
	if err != nil || len(list.PrivateConnections) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}

	// A source profile reaches its server through it.
	op, err = c.Projects.Locations.ConnectionProfiles.Create(parent, &dmsrest.ConnectionProfile{Mysql: &dmsrest.MySqlConnectionProfile{
		Host: "10.9.9.9", Port: 3306, Username: "root", Password: "pw", PrivateConnectivity: &dmsrest.PrivateConnectivity{PrivateConnection: name}}}).
		ConnectionProfileId("src").Do()
	if err != nil {
		t.Fatal(err)
	}
	if op.Error != nil {
		t.Fatalf("the source profile: %v", op.Error.Message)
	}
	if _, err := pcs.Delete(name).Do(); code(err) != 400 {
		t.Errorf("deleting a used private connection: %v", err)
	}
	if _, err := c.Projects.Locations.ConnectionProfiles.Delete(parent + "/connectionProfiles/src").Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := pcs.Delete(name).Do(); err != nil {
		t.Fatal(err)
	}
	if _, ok := connected[name]; ok {
		t.Error("deleting the private connection left its interface")
	}
}
