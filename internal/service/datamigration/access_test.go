package datamigration

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// iamBackend records the principal each destination query signs in as.
type iamBackend struct {
	*catalogBackend
	mu     sync.Mutex
	logins []string
}

func (b *iamBackend) QueryTarget(ctx context.Context, t Target, db, q string) ([][]string, error) {
	b.mu.Lock()
	b.logins = append(b.logins, t.IAMEmail)
	b.mu.Unlock()
	return b.catalogBackend.QueryTarget(ctx, t, db, q)
}

const testAttachment = "projects/123456789/regions/us-central1/serviceAttachments/a-1-psc-service-attachment-2"

func pgDestination(id string, edit func(*dmspb.PostgreSqlConnectionProfile)) *dmspb.CreateConnectionProfileRequest {
	pg := &dmspb.PostgreSqlConnectionProfile{CloudSqlId: "pg1", Host: "pg1.p1.sql.goog.", Port: 5432}
	if edit != nil {
		edit(pg)
	}
	p := &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Postgresql{Postgresql: pg}}
	setStr(p, "role", "DESTINATION")
	return &dmspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: id, ConnectionProfile: p}
}

func TestIAMAuthenticationAndPrivateServiceConnect(t *testing.T) {
	ctx := context.Background()
	f := &iamBackend{catalogBackend: &catalogBackend{fakeBackend: newFake()}}
	f.existing["pg1"] = "POSTGRES_16"
	f.existing["pg2"] = "POSTGRES_16"
	s, err := NewServer("", Options{Backend: f, CloudSQL: true, AlloyDB: true, Poll: 10 * time.Millisecond,
		ServiceAttachment: func(link string) (PSCInstance, bool) {
			if link == testAttachment {
				return PSCInstance{Project: "p1", Instance: "pg1", DNSName: "pg1.p1.sql.goog.", DatabaseVersion: "POSTGRES_16"}, true
			}
			return PSCInstance{}, false
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	iam := func(pg *dmspb.PostgreSqlConnectionProfile) {
		_ = overlay.Set(pg, "enable_iam_authentication", protoreflect.ValueOfBool(true))
		pg.Username, pg.Password = "ignored", "ignored"
	}

	// IAM database authentication is a PostgreSQL destination's.
	src := pgSource("src", "pw")
	_ = overlay.Set(src.ConnectionProfile.GetPostgresql(), "enable_iam_authentication", protoreflect.ValueOfBool(true))
	if _, err := s.CreateConnectionProfile(ctx, src); apierror.From(err).Code != codes.InvalidArgument ||
		!strings.Contains(err.Error(), "only supported for PostgreSQL destinations") {
		t.Fatalf("an IAM source: %v", err)
	}
	op := wait(t, s)(s.CreateConnectionProfile(ctx, pgDestination("iamdst", iam)))
	mustOK(t, op)
	p, err := s.GetConnectionProfile(ctx, &dmspb.GetConnectionProfileRequest{Name: parent + "/connectionProfiles/iamdst"})
	if err != nil {
		t.Fatal(err)
	}
	// "The username will be overridden by the DMS service agent principal."
	want := ServiceAgent("p1")
	if !strings.HasPrefix(want, "service-") || !strings.HasSuffix(want, "@gcp-sa-datamigration.iam.gserviceaccount.com") ||
		p.GetPostgresql().GetUsername() != want || p.GetPostgresql().GetPasswordSet() || !boolField(p.GetPostgresql(), "enable_iam_authentication") {
		t.Fatalf("the IAM profile: %v", p)
	}

	// Private Service Connect: the attachment's instance, or none named.
	bad := pgDestination("bad", func(pg *dmspb.PostgreSqlConnectionProfile) {
		pg.Connectivity = &dmspb.PostgreSqlConnectionProfile_PrivateServiceConnectConnectivity{
			PrivateServiceConnectConnectivity: &dmspb.PrivateServiceConnectConnectivity{ServiceAttachment: "attachment-1"}}
	})
	if _, err := s.CreateConnectionProfile(ctx, bad); apierror.From(err).Code != codes.InvalidArgument {
		t.Fatalf("a bad attachment name: %v", err)
	}
	other := pgDestination("other", func(pg *dmspb.PostgreSqlConnectionProfile) {
		pg.CloudSqlId = "pg2"
		pg.Connectivity = &dmspb.PostgreSqlConnectionProfile_PrivateServiceConnectConnectivity{
			PrivateServiceConnectConnectivity: &dmspb.PrivateServiceConnectConnectivity{ServiceAttachment: testAttachment}}
	})
	if _, err := s.CreateConnectionProfile(ctx, other); apierror.From(err).Code != codes.InvalidArgument || !strings.Contains(err.Error(), "not the profile's pg2") {
		t.Fatalf("another instance's attachment: %v", err)
	}
	wrongHost := pgDestination("wronghost", func(pg *dmspb.PostgreSqlConnectionProfile) {
		pg.Host = "10.0.0.9"
		pg.Connectivity = &dmspb.PostgreSqlConnectionProfile_PrivateServiceConnectConnectivity{
			PrivateServiceConnectConnectivity: &dmspb.PrivateServiceConnectConnectivity{ServiceAttachment: testAttachment}}
	})
	if _, err := s.CreateConnectionProfile(ctx, wrongHost); apierror.From(err).Code != codes.InvalidArgument || !strings.Contains(err.Error(), "dns_name") {
		t.Fatalf("a host other than the instance's DNS name: %v", err)
	}
	pscSrc := pgSource("pscsrc", "pw")
	pscSrc.ConnectionProfile.GetPostgresql().Connectivity = &dmspb.PostgreSqlConnectionProfile_PrivateServiceConnectConnectivity{
		PrivateServiceConnectConnectivity: &dmspb.PrivateServiceConnectConnectivity{ServiceAttachment: testAttachment}}
	if _, err := s.CreateConnectionProfile(ctx, pscSrc); apierror.From(err).Code != codes.Unimplemented {
		t.Fatalf("a source through Private Service Connect: %v", err)
	}
	psc := pgDestination("psc", func(pg *dmspb.PostgreSqlConnectionProfile) {
		iam(pg)
		pg.CloudSqlId = ""
		pg.Connectivity = &dmspb.PostgreSqlConnectionProfile_PrivateServiceConnectConnectivity{
			PrivateServiceConnectConnectivity: &dmspb.PrivateServiceConnectConnectivity{ServiceAttachment: testAttachment}}
	})
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, psc)))
	p, _ = s.GetConnectionProfile(ctx, &dmspb.GetConnectionProfileRequest{Name: parent + "/connectionProfiles/psc"})
	if p.GetPostgresql().GetCloudSqlId() != "pg1" {
		t.Fatalf("the attachment's instance: %v", p)
	}
	// A MySQL destination takes an attachment too: this one publishes a
	// PostgreSQL instance, which the profile's engine is not.
	my := existingMySQL("mypsc", "")
	_ = editJSON(my.ConnectionProfile.GetMysql(), func(j map[string]any) {
		j["privateServiceConnectConnectivity"] = map[string]any{"serviceAttachment": testAttachment}
	})
	if _, err := s.CreateConnectionProfile(ctx, my); err == nil || !strings.Contains(err.Error(), "not the profile's engine") {
		t.Fatalf("a MySQL profile of a PostgreSQL instance's attachment: %v", err)
	}

	// A seed signs in as the service agent, through the attachment.
	mustOK(t, wait(t, s)(s.CreateConversionWorkspace(ctx, oracleWorkspace("cw"))))
	ws := parent + "/conversionWorkspaces/cw"
	mustOK(t, wait(t, s)(s.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: ws,
		SeedFrom: &dmspb.SeedConversionWorkspaceRequest_DestinationConnectionProfile{DestinationConnectionProfile: parent + "/connectionProfiles/psc"}})))
	f.mu.Lock()
	logins := strings.Join(f.logins, ",")
	f.mu.Unlock()
	if logins == "" || strings.Trim(strings.ReplaceAll(logins, want, ""), ",") != "" {
		t.Fatalf("the seed's sign-ins: %q", logins)
	}
	// Once the attachment publishes nothing, the seed fails to reach it.
	s.opts.ServiceAttachment = func(string) (PSCInstance, bool) { return PSCInstance{}, false }
	if _, err := s.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: ws,
		SeedFrom: &dmspb.SeedConversionWorkspaceRequest_DestinationConnectionProfile{DestinationConnectionProfile: parent + "/connectionProfiles/psc"}}); apierror.From(err).Code != codes.FailedPrecondition {
		t.Fatalf("a seed through a closed attachment: %v", err)
	}
}

// TestRegionalCloudSQLDestination checks a REGIONAL ("Multiple zones
// (Highly available)") Cloud SQL destination's settings (#2257).
func TestRegionalCloudSQLDestination(t *testing.T) {
	ctx := context.Background()
	s := testServer(t, "", newFake())
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, pgSource("src", "pw"))))
	same := cloudSQLDest("same", "src", "POSTGRES_14")
	st := same.ConnectionProfile.GetCloudsql().GetSettings()
	st.AvailabilityType, st.Zone, st.SecondaryZone = dmspb.CloudSqlSettings_REGIONAL, "us-central1-a", "us-central1-a"
	if _, err := s.CreateConnectionProfile(ctx, same); apierror.From(err).Code != codes.InvalidArgument || !strings.Contains(err.Error(), "different zones") {
		t.Fatalf("the same primary and secondary zone: %v", err)
	}
	zonal := cloudSQLDest("zonal", "src", "POSTGRES_14")
	zonal.ConnectionProfile.GetCloudsql().GetSettings().SecondaryZone = "us-central1-b"
	if _, err := s.CreateConnectionProfile(ctx, zonal); apierror.From(err).Code != codes.InvalidArgument {
		t.Fatalf("a ZONAL destination's secondary zone: %v", err)
	}
	ha := cloudSQLDest("ha", "src", "POSTGRES_14")
	st = ha.ConnectionProfile.GetCloudsql().GetSettings()
	st.AvailabilityType, st.Zone, st.SecondaryZone = dmspb.CloudSqlSettings_REGIONAL, "us-central1-a", "us-central1-b"
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, ha)))
}
