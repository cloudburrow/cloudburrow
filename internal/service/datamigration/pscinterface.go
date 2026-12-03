package datamigration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Private Service Connect interfaces (#2257 round 6): a private
// connection whose pscInterfaceConfig names a Compute Engine network
// attachment in the consumer's VPC network, as the REST reference of
// projects.locations.privateConnections, gcloud's `private-connections
// create --network-attachment` and Google's "Create a private
// connectivity configuration" guides (sqlserver-to-alloydb,
// oracle-to-alloydb; read 2026-12-02) describe it:
//
//   - networkAttachment is "Fully qualified name of the Network Attachment
//     that DMS will connect to", projects/{project}/regions/{region}/networkAttachments/{name};
//   - "Database Migration Service is a fully-regional product": the
//     attachment is in the private connection's region;
//   - "Database Migration Service automatically adds the producer project
//     to the Accepted projects list of your network attachment";
//   - validateOnly is "For PSC Interface only - get the tenant project
//     before creating the resource" (the discovery document).
//
// The interface's address is taken in the attachment's subnet and listed
// in its connectionEndpoints; a source profile names the private
// connection in privateConnectivity, and its server is reached over the
// instance's network as through a VPC peering private connection.
// CloudBurrow's choices (UNVERIFIED, re-read 2026-12-02): the tenant project's ID
// (tenantProject), validateOnly's answer (the tenant project in the
// operation's statusMessage, nothing created), and the errors' wording.

// validateOnlyKey carries privateConnections.create's validateOnly query
// parameter, which clouddmspb's CreatePrivateConnectionRequest lacks, from
// the JSON API to CreatePrivateConnection.
type validateOnlyKey struct{}

// validateOnlyQuery takes validateOnly off a privateConnections.create
// request's query into its context.
func validateOnlyQuery(r *http.Request) (*http.Request, error) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/privateConnections") {
		return r, nil
	}
	q := r.URL.Query()
	v, ok := q["validateOnly"]
	if !ok {
		return r, nil
	}
	if len(v) != 1 {
		return nil, apierror.InvalidArgument("query parameter %q is repeated", "validateOnly")
	}
	on, err := strconv.ParseBool(v[0])
	if err != nil {
		return nil, apierror.InvalidArgument("Invalid value at 'validate_only' (TYPE_BOOL), %q", v[0])
	}
	q.Del("validateOnly")
	out := r.Clone(context.WithValue(r.Context(), validateOnlyKey{}, on))
	out.URL.RawQuery = q.Encode()
	return out, nil
}

func validateOnlyOf(ctx context.Context) bool {
	on, _ := ctx.Value(validateOnlyKey{}).(bool)
	return on
}

var networkAttachmentRE = regexp.MustCompile(`^projects/([^/]+)/regions/([^/]+)/networkAttachments/([^/]+)$`)

// tenantProject is the producer project Database Migration Service
// connects a consumer project's interfaces from: Google's are its own
// tenant projects, whose IDs it does not document.
func tenantProject(project string) string {
	h := sha256.Sum256([]byte("datamigration-tenant:" + project))
	return "dms-tp-" + hex.EncodeToString(h[:])[:12]
}

// TenantProject is project's producer project, for the console.
func TenantProject(project string) string { return tenantProject(project) }

// attachmentOf is a private connection's network attachment, "" for a
// VPC peering one.
func attachmentOf(pc *dmspb.PrivateConnection) string {
	return nestedStr(pc, "psc_interface_config", "network_attachment")
}

// NetworkAttachmentOf is attachmentOf, for the console.
func NetworkAttachmentOf(pc *dmspb.PrivateConnection) string { return attachmentOf(pc) }

// releaseInterface closes a private connection's interface; the caller
// holds mu.
func (s *Server) releaseInterface(pc *dmspb.PrivateConnection) {
	if a := attachmentOf(pc); a != "" && s.opts.ReleaseNetworkAttachment != nil {
		s.opts.ReleaseNetworkAttachment(a, pc.GetName())
	}
}

func (s *Server) createInterface(req *dmspb.CreatePrivateConnectionRequest, pc *dmspb.PrivateConnection, validateOnly bool) (*longrunningpb.Operation, error) {
	project, location, err := checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	link := attachmentOf(pc)
	m := networkAttachmentRE.FindStringSubmatch(link)
	if m == nil {
		return nil, apierror.InvalidArgument("private_connection.psc_interface_config.network_attachment %q must be projects/{project}/regions/{region}/networkAttachments/{network_attachment}", link)
	}
	if m[2] != location {
		return nil, apierror.InvalidArgument("private_connection.psc_interface_config.network_attachment %s is in the region %s, not the private connection's %s: a private connection and its network attachment must be in one region", link, m[2], location)
	}
	tenant := tenantProject(project)
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	name := req.GetParent() + "/privateConnections/" + req.GetPrivateConnectionId()
	if _, ok := s.privates[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	if validateOnly {
		op, err := s.startOp(req.GetParent(), "create", name, "")
		if err != nil {
			return nil, err
		}
		if a, e := anypb.New(&dmspb.OperationMetadata{CreateTime: ts(s.now()), EndTime: ts(s.now()), Target: name, Verb: "create", ApiVersion: "v1",
			StatusMessage: "Validated; allow the tenant project " + tenant + " in the network attachment " + link}); e == nil {
			op.Metadata = a
		}
		op.Done = true
		out := clone(pc)
		out.Name = name
		if a, e := anypb.New(out); e == nil {
			op.Result = &longrunningpb.Operation_Response{Response: a}
		}
		return clone(op), s.save()
	}
	now := ts(s.now())
	pc.Name, pc.CreateTime, pc.UpdateTime, pc.State, pc.Error = name, now, now, dmspb.PrivateConnection_CREATED, nil
	if s.opts.NetworkAttachment != nil {
		if _, err := s.opts.NetworkAttachment(link, tenant, name); err != nil {
			if !req.GetSkipValidation() {
				return nil, failedPrecondition("the private connection cannot connect to the network attachment %s: %v", link, err)
			}
			// Created without its checks, it records why it failed.
			pc.State, pc.Error = dmspb.PrivateConnection_FAILED, statusOf(failedPrecondition("the network attachment %s: %v", link, err))
		}
	}
	s.privates[name] = pc
	return s.done(req.GetParent(), "create", name, req.GetRequestId(), clone(pc))
}

// SetNetworkAttachment makes pc a Private Service Connect interface's
// private connection on the network attachment link, for the console.
func SetNetworkAttachment(pc *dmspb.PrivateConnection, link string) error {
	pc.Connectivity = nil
	b, err := overlay.Marshal(pc)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	m["pscInterfaceConfig"] = map[string]any{"networkAttachment": link}
	if b, err = json.Marshal(m); err != nil {
		return err
	}
	proto.Reset(pc)
	return overlay.Unmarshal(b, pc)
}
