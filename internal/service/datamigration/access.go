package datamigration

import (
	"regexp"
	"strconv"
	"strings"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// How Database Migration Service signs in to and reaches a destination
// profile's server (#2257), as Google documents it:
//
//   - IAM database authentication: PostgreSqlConnectionProfile's
//     enableIamAuthentication, "If true, Database Migration Service will
//     use IAM database authentication to connect to the database"
//     (https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.connectionProfiles),
//     and gcloud's --enable-iam-authentication: "The username will be
//     overridden by the DMS service agent principal. This flag is only
//     supported for PostgreSQL Destinations."
//     (https://docs.cloud.google.com/sdk/gcloud/reference/database-migration/connection-profiles/create/postgresql,
//     both read 2026-12-01). The principal is the project's Database
//     Migration Service service agent,
//     service-PROJECT_NUMBER@gcp-sa-datamigration.iam.gserviceaccount.com;
//     it signs in to the Cloud SQL instance or AlloyDB cluster as its IAM
//     database user, so that user must exist, the instance's IAM
//     authentication flag be on and the agent hold its login permission,
//     as for any IAM sign-in. A conversion workspace's seed and apply sign
//     in so.
//   - Private Service Connect: privateServiceConnectConnectivity's
//     serviceAttachment, "A service attachment that exposes a database",
//     projects/{project}/regions/{region}/serviceAttachments/{name}. gcloud's
//     --host with --psc-service-attachment is, "For Cloud SQL PSC enabled
//     instance - the dns_name field (e.g <uid>.<region>.sql.goog.)", and
//     "For Cloud SQL PSA instance (vpc peering) - the private ip of the
//     instance" (.../connection-profiles/create/mysql, read 2026-12-01).
//     The first is served: a Cloud SQL instance created with Private
//     Service Connect enabled publishes its service attachment
//     (pscServiceAttachmentLink), and the profile's server is that
//     instance. The second needs the bastion VM Google's guide builds (a
//     Dante SOCKS server behind a producer forwarding rule), which is not
//     run (docs/gaps.md).

// dmsAgentDomain is Database Migration Service's service agent domain.
const dmsAgentDomain = "gcp-sa-datamigration.iam.gserviceaccount.com"

// ServiceAgent is project's Database Migration Service service agent,
// the principal an IAM-authenticated profile signs in as.
func ServiceAgent(project string) string {
	return "service-" + strconv.FormatInt(resource.ProjectNumber(project), 10) + "@" + dmsAgentDomain
}

// PSCInstance is the Cloud SQL instance a service attachment publishes.
type PSCInstance struct {
	Project, Instance, DNSName, DatabaseVersion string
}

// attachmentRE is a service attachment's resource name.
var attachmentRE = regexp.MustCompile(`^projects/([^/]+)/regions/([^/]+)/serviceAttachments/([^/]+)$`)

// pscOf is a mysql or postgresql profile's service attachment, "" for
// none.
func pscOf(p *dmspb.ConnectionProfile) string {
	switch {
	case p.GetPostgresql() != nil:
		return p.GetPostgresql().GetPrivateServiceConnectConnectivity().GetServiceAttachment()
	case p.GetMysql() != nil:
		return nestedStr(p.GetMysql(), "private_service_connect_connectivity", "service_attachment")
	}
	return ""
}

// hasPSC is whether a mysql or postgresql profile sets
// privateServiceConnectConnectivity.
func hasPSC(p *dmspb.ConnectionProfile) bool {
	switch {
	case p.GetPostgresql() != nil:
		return p.GetPostgresql().GetPrivateServiceConnectConnectivity() != nil
	case p.GetMysql() != nil:
		return has(p.GetMysql(), "private_service_connect_connectivity")
	}
	return false
}

// iamAuth is whether a profile signs in with IAM database authentication.
func iamAuth(p *dmspb.ConnectionProfile) bool {
	return p.GetPostgresql() != nil && boolField(p.GetPostgresql(), "enable_iam_authentication")
}

// checkAccess validates and completes a mysql or postgresql profile's IAM
// authentication and Private Service Connect connectivity; the caller
// holds mu. An IAM profile's username becomes the service agent's, and
// its password is dropped; a Private Service Connect destination that
// names no instance takes the one its attachment publishes.
func (s *Server) checkAccess(project string, p *dmspb.ConnectionProfile) error {
	kind := "mysql"
	var m proto.Message = p.GetMysql()
	if p.GetPostgresql() != nil {
		kind, m = "postgresql", p.GetPostgresql()
	}
	if m == nil || m.ProtoReflect() == nil || !m.ProtoReflect().IsValid() {
		return nil
	}
	if hasPSC(p) {
		link := pscOf(p)
		if link == "" {
			return apierror.InvalidArgument("connection_profile.%s.private_service_connect_connectivity.service_attachment is required", kind)
		}
		if attachmentRE.FindStringSubmatch(link) == nil {
			return apierror.InvalidArgument("connection_profile.%s.private_service_connect_connectivity.service_attachment %q must be projects/{project}/regions/{region}/serviceAttachments/{service_attachment}", kind, link)
		}
		if has(m, "private_connectivity") || has(m, "static_service_ip_connectivity") || has(m, "forward_ssh_connectivity") {
			return apierror.InvalidArgument("connection_profile.%s: private_service_connect_connectivity cannot be set with another connectivity", kind)
		}
		if str(p, "role") == "SOURCE" || (str(p, "role") != "DESTINATION" && !existingDestination(p)) {
			// A homogeneous source behind a service attachment (Google
			// documents Private Service Connect for its destinations and
			// its SQL Server and Oracle sources).
			return unimplemented("a MySQL or PostgreSQL source through Private Service Connect",
				"a service attachment reaches a destination profile's Cloud SQL instance; reach a source directly, through forward SSH, reverse SSH or a VPC peering private connection (docs/gaps.md)")
		}
		in, ok := s.attachment(link)
		cloudSQL, id := existingID(p)
		switch {
		case ok && id == "":
			if kind == "postgresql" {
				p.GetPostgresql().CloudSqlId = in.Instance
			} else {
				p.GetMysql().CloudSqlId = in.Instance
			}
		case ok && (!cloudSQL || id != in.Instance):
			return apierror.InvalidArgument("connection_profile.%s.private_service_connect_connectivity.service_attachment %s publishes the Cloud SQL instance %s, not the profile's %s", kind, link, in.Instance, id)
		case !ok && id == "":
			return apierror.InvalidArgument("connection_profile.%s: the service attachment %s publishes no Cloud SQL instance of this server; name the destination with cloud_sql_id", kind, link)
		}
		if ok && in.Project != project {
			return apierror.InvalidArgument("connection_profile.%s: the Cloud SQL instance %s the service attachment publishes is in project %s, not %s", kind, in.Instance, in.Project, project)
		}
		// The host "should be ... the dns_name field". UNVERIFIED (re-read 2026-12-01): Google
		// documents no refusal of another host; one would not reach the
		// instance through the attachment, so it is refused here.
		host := p.GetMysql().GetHost()
		if kind == "postgresql" {
			host = p.GetPostgresql().GetHost()
		}
		if ok && host != "" && !strings.EqualFold(strings.TrimSuffix(host, "."), strings.TrimSuffix(in.DNSName, ".")) {
			return apierror.InvalidArgument("connection_profile.%s.host %q is not the dns_name %s of the Cloud SQL instance %s the service attachment publishes", kind, host, in.DNSName, in.Instance)
		}
	}
	if iamAuth(p) {
		pg := p.GetPostgresql()
		if str(p, "role") == "SOURCE" || !existingDestination(p) {
			// "This flag is only supported for PostgreSQL Destinations."
			return apierror.InvalidArgument("connection_profile.postgresql.enable_iam_authentication is only supported for PostgreSQL destinations: name the destination's cloud_sql_id or alloydb_cluster_id with role DESTINATION")
		}
		// "The username will be overridden by the DMS service agent
		// principal."
		pg.Username, pg.Password = ServiceAgent(project), ""
	}
	return nil
}

// attachment resolves a service attachment to the Cloud SQL instance it
// publishes.
func (s *Server) attachment(link string) (PSCInstance, bool) {
	if s.opts.ServiceAttachment == nil {
		return PSCInstance{}, false
	}
	return s.opts.ServiceAttachment(link)
}

// checkReach checks a destination profile's server is reached as it
// says, before a seed or an apply; the caller holds mu. A Private Service
// Connect profile's attachment must still publish its instance.
func (s *Server) checkReach(p *dmspb.ConnectionProfile) error {
	if !hasPSC(p) {
		return nil
	}
	link := pscOf(p)
	in, ok := s.attachment(link)
	_, id := existingID(p)
	if !ok {
		return failedPrecondition("the destination %s cannot be reached: the service attachment %s publishes no Cloud SQL instance of this server (a bastion VM's attachment for a private services access instance is not served: docs/gaps.md)", p.GetName(), link)
	}
	if in.Instance != id {
		return failedPrecondition("the destination %s cannot be reached: the service attachment %s publishes the Cloud SQL instance %s, not %s", p.GetName(), link, in.Instance, id)
	}
	return nil
}

// SetIAMAuthentication sets a postgresql profile's enableIamAuthentication
// (#2257), which clouddmspb v1.16.1 lacks.
func SetIAMAuthentication(m *dmspb.PostgreSqlConnectionProfile) {
	_ = overlay.Set(m, "enable_iam_authentication", protoreflect.ValueOfBool(true))
}

// SetPSC sets a mysql profile's privateServiceConnectConnectivity, which
// clouddmspb v1.16.1 lacks.
func SetPSC(m *dmspb.MySqlConnectionProfile, attachment string) error {
	return editJSON(m, func(j map[string]any) {
		j["privateServiceConnectConnectivity"] = map[string]any{"serviceAttachment": attachment}
	})
}

// IAMAuthentication reports whether a profile signs in with IAM database
// authentication, and PSCAttachment its service attachment, for the
// console.
func IAMAuthentication(p *dmspb.ConnectionProfile) bool { return iamAuth(p) }

// PSCAttachment is a mysql or postgresql profile's service attachment.
func PSCAttachment(p *dmspb.ConnectionProfile) string { return pscOf(p) }
