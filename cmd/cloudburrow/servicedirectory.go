package main

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/grpchttp"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
)

// Service Directory (servicedirectory.googleapis.com, #2357), served on
// the Compute Engine port: its JSON under /servicedirectory/ and its gRPC
// beside the other networking APIs' (computegrpc.go). Cloud DNS's Service
// Directory zones answer from its namespaces (sdDirectory).

// newServiceDirectory is the API, its records in state.
func newServiceDirectory(state string, changed func()) (*servicedirectory.Server, error) {
	return servicedirectory.New(servicedirectory.Options{State: state,
		ProjectNumber: func(project string) string { return strconv.FormatInt(resource.ProjectNumber(project), 10) },
		Changed:       changed})
}

// sdDirectory is the Service Directory as Cloud DNS's zones read it.
type sdDirectory struct{ s *servicedirectory.Server }

func (d sdDirectory) Namespace(url string) (string, string, bool) { return d.s.LookupNamespace(url) }

func (d sdDirectory) Deleted(name string) string {
	if t := d.s.DeletedAt(name); !t.IsZero() {
		return t.UTC().Format(time.RFC3339Nano)
	}
	return ""
}

func (d sdDirectory) Services(name string) []dns.SDService {
	var out []dns.SDService
	for _, v := range d.s.Directory(name) {
		svc := dns.SDService{ID: v.ID}
		for _, e := range v.Endpoints {
			svc.Endpoints = append(svc.Endpoints, dns.SDEndpoint{ID: e.ID, Address: e.Address, Port: int(e.Port)})
		}
		out = append(out, svc)
	}
	return out
}

// useServiceDirectoryIAM enforces IAM on Service Directory's calls, gRPC
// and JSON, with its namespaces' and services' own policies, when the
// instance enforces it (`up --iam-enforcement=on`).
func (s *computeService) useServiceDirectoryIAM(e *iameval.Enforcer) {
	if s == nil || e == nil {
		return
	}
	s.sdInterpose = e.Interceptor(iameval.ServiceDirectory)
	s.sdWrapJSON = jsonEnforcer(e, iameval.ServiceDirectory, servicedirectory.Mixins())
	s.sdAuthorize = forwardingRuleSDChecks(e)
	e.Policies[iameval.ServiceDirectory.Name] = iameval.GRPCPolicyGetter(func() func(context.Context, *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
		sd := s.serviceDirectory
		if sd == nil {
			return nil
		}
		return sd.GetIamPolicy
	})
}

// forwardingRuleSDChecks checks the Service Directory and Cloud DNS
// permissions a forwarding rule's registration asks of its caller
// (#2357 round 3, compute/sdcheck.go): a Service Directory permission
// with the namespaces' and services' own policies, a Cloud DNS one on
// the project or network. A denial is Compute Engine's JSON, as its
// other field-level checks answer.
func forwardingRuleSDChecks(e *iameval.Enforcer) compute.SDAuthorizer {
	return func(w http.ResponseWriter, r *http.Request, checks []compute.SDCheck) bool {
		bearer := iameval.Bearer(r.Header.Get("Authorization"))
		for _, c := range checks {
			svc := iameval.Compute
			if strings.HasPrefix(c.Permission, "servicedirectory.") {
				svc = iameval.ServiceDirectory
			}
			if err := e.Authorize(r.Context(), svc, bearer, c.Permission, c.Resource); err != nil {
				if status.Code(err) == codes.PermissionDenied {
					// Compute Engine's wording, as its own checks deny.
					err = iameval.Compute.Deny(c.Permission, c.Resource)
				}
				iameval.WriteJSONStatus(w, err)
				return false
			}
		}
		return true
	}
}

// serviceDirectoryGRPC is the API's gRPC server, with IAM enforcement's
// interceptor when it is on.
func (s *computeService) serviceDirectoryGRPC(sd *servicedirectory.Server) *grpc.Server {
	var opts []grpc.ServerOption
	if s.sdInterpose != nil {
		opts = append(opts, grpc.ChainUnaryInterceptor(s.sdInterpose))
	}
	g := grpchttp.NewServer(opts...)
	sd.Register(g)
	return g
}

// serviceDirectoryREST is the JSON API under /servicedirectory/.
func (s *computeService) serviceDirectoryREST(sd *servicedirectory.Server) http.Handler {
	return servicedirectory.NewRESTHandler(sd, s.sdWrapJSON)
}

// computeSD is Service Directory and Cloud DNS as Compute Engine's
// forwarding rules register in them (#2357, compute/sdregister.go).
type computeSD struct {
	sd  *servicedirectory.Server
	dns *dns.Server
}

func (c computeSD) RegisterOwned(owner string, regs []compute.SDRegistration) error {
	out := make([]servicedirectory.Registration, 0, len(regs))
	for _, r := range regs {
		g := servicedirectory.Registration{Namespace: r.Namespace, CreateNamespace: r.CreateNamespace, NamespaceOwner: r.NamespaceOwner,
			Service: r.Service, OwnService: r.OwnService}
		for _, e := range r.Endpoints {
			g.Endpoints = append(g.Endpoints, servicedirectory.Endpoint{Name: e.ID, Address: e.Address, Port: int32(e.Port), Network: e.Network})
		}
		out = append(out, g)
	}
	return c.sd.RegisterOwned(owner, out)
}

func (c computeSD) UnregisterOwned(owner string) error { return c.sd.UnregisterOwned(owner) }

func (c computeSD) DropNamespace(owner string) error { return c.sd.DropNamespace(owner) }

func (c computeSD) NamespaceExists(name string) bool {
	_, err := c.sd.GetNamespace(name)
	return err == nil
}

func (c computeSD) NamespaceServices(namespace string) map[string]string {
	return c.sd.NamespaceServices(namespace)
}

func (c computeSD) PrivateZones(network string) []string {
	if c.dns == nil {
		return nil
	}
	return c.dns.PrivateZones(network, "")
}

func (c computeSD) ZoneExists(project, name string) bool {
	if c.dns == nil {
		return false
	}
	_, err := c.dns.GetZone(project, name)
	return err == nil
}

func (c computeSD) CreateZone(project, name, dnsName, network, namespace string) error {
	if c.dns == nil {
		return nil
	}
	_, err := c.dns.CreateZone(project, &dnsv1.ManagedZone{Name: name, DnsName: dnsName, Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{
			Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: network}}},
		ServiceDirectoryConfig: &dnsv1.ManagedZoneServiceDirectoryConfig{
			Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{NamespaceUrl: servicedirectory.URLPrefix + namespace}}})
	return err
}

func (c computeSD) DeleteZone(project, name string) error {
	if c.dns == nil {
		return nil
	}
	return c.dns.DeleteZone(project, name)
}
