package servicedirectory

import (
	"context"

	"cloud.google.com/go/iam/apiv1/iampb"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// V1 is google.cloud.servicedirectory.v1's RegistrationService and
// LookupService over a Server. v1 calls the services' and endpoints'
// metadata annotations, and shows no create or update times.
type V1 struct {
	sdpb.UnimplementedRegistrationServiceServer
	s *Server
}

// V1Lookup is v1's LookupService.
type V1Lookup struct {
	sdpb.UnimplementedLookupServiceServer
	s *Server
}

func v1Namespace(n *Namespace) *sdpb.Namespace {
	return &sdpb.Namespace{Name: n.Name, Labels: n.Labels, Uid: n.UID}
}

func v1Service(v *Service) *sdpb.Service {
	return &sdpb.Service{Name: v.Name, Annotations: v.Annotations, Uid: v.UID}
}

func v1Endpoint(e *Endpoint) *sdpb.Endpoint {
	return &sdpb.Endpoint{Name: e.Name, Address: e.Address, Port: e.Port, Annotations: e.Annotations, Network: e.Network, Uid: e.UID}
}

func (a *V1) CreateNamespace(_ context.Context, req *sdpb.CreateNamespaceRequest) (*sdpb.Namespace, error) {
	if req.GetNamespace() == nil {
		return nil, apierror.InvalidArgument("namespace is required")
	}
	n, err := a.s.CreateNamespace(req.GetParent(), req.GetNamespaceId(), &Namespace{Labels: req.GetNamespace().GetLabels()})
	if err != nil {
		return nil, err
	}
	return v1Namespace(n), nil
}

func (a *V1) ListNamespaces(_ context.Context, req *sdpb.ListNamespacesRequest) (*sdpb.ListNamespacesResponse, error) {
	all, err := a.s.ListNamespaces(req.GetParent())
	if err != nil {
		return nil, err
	}
	items, err := listOf(all, "filter", req.GetFilter(), req.GetOrderBy(), []string{"name"}, nsRecord)
	if err != nil {
		return nil, err
	}
	page, next, err := pageOf("v1/namespaces|"+req.GetParent()+"|"+req.GetFilter()+"|"+req.GetOrderBy(), items, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	out := &sdpb.ListNamespacesResponse{NextPageToken: next}
	for _, n := range page {
		out.Namespaces = append(out.Namespaces, v1Namespace(n))
	}
	return out, nil
}

func (a *V1) GetNamespace(_ context.Context, req *sdpb.GetNamespaceRequest) (*sdpb.Namespace, error) {
	n, err := a.s.GetNamespace(req.GetName())
	if err != nil {
		return nil, err
	}
	return v1Namespace(n), nil
}

func (a *V1) UpdateNamespace(_ context.Context, req *sdpb.UpdateNamespaceRequest) (*sdpb.Namespace, error) {
	in := req.GetNamespace()
	if in == nil {
		return nil, apierror.InvalidArgument("namespace is required")
	}
	n, err := a.s.UpdateNamespace(&Namespace{Name: in.GetName(), Labels: in.GetLabels()}, maskPaths(req.GetUpdateMask(), "annotations"))
	if err != nil {
		return nil, err
	}
	return v1Namespace(n), nil
}

func (a *V1) DeleteNamespace(_ context.Context, req *sdpb.DeleteNamespaceRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, a.s.DeleteNamespace(req.GetName())
}

func (a *V1) CreateService(_ context.Context, req *sdpb.CreateServiceRequest) (*sdpb.Service, error) {
	if req.GetService() == nil {
		return nil, apierror.InvalidArgument("service is required")
	}
	v, err := a.s.CreateService(req.GetParent(), req.GetServiceId(), &Service{Annotations: req.GetService().GetAnnotations()})
	if err != nil {
		return nil, err
	}
	return v1Service(v), nil
}

func (a *V1) ListServices(_ context.Context, req *sdpb.ListServicesRequest) (*sdpb.ListServicesResponse, error) {
	all, err := a.s.ListServices(req.GetParent())
	if err != nil {
		return nil, err
	}
	items, err := listOf(all, "filter", req.GetFilter(), req.GetOrderBy(), []string{"name"}, func(v *Service) record { return svcRecord(v, "annotations") })
	if err != nil {
		return nil, err
	}
	page, next, err := pageOf("v1/services|"+req.GetParent()+"|"+req.GetFilter()+"|"+req.GetOrderBy(), items, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	out := &sdpb.ListServicesResponse{NextPageToken: next}
	for _, v := range page {
		out.Services = append(out.Services, v1Service(v))
	}
	return out, nil
}

func (a *V1) GetService(_ context.Context, req *sdpb.GetServiceRequest) (*sdpb.Service, error) {
	v, err := a.s.GetService(req.GetName())
	if err != nil {
		return nil, err
	}
	return v1Service(v), nil
}

func (a *V1) UpdateService(_ context.Context, req *sdpb.UpdateServiceRequest) (*sdpb.Service, error) {
	in := req.GetService()
	if in == nil {
		return nil, apierror.InvalidArgument("service is required")
	}
	v, err := a.s.UpdateService(&Service{Name: in.GetName(), Annotations: in.GetAnnotations()}, maskPaths(req.GetUpdateMask(), "annotations"))
	if err != nil {
		return nil, err
	}
	return v1Service(v), nil
}

func (a *V1) DeleteService(_ context.Context, req *sdpb.DeleteServiceRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, a.s.DeleteService(req.GetName())
}

func (a *V1) CreateEndpoint(_ context.Context, req *sdpb.CreateEndpointRequest) (*sdpb.Endpoint, error) {
	in := req.GetEndpoint()
	if in == nil {
		return nil, apierror.InvalidArgument("endpoint is required")
	}
	e, err := a.s.CreateEndpoint(req.GetParent(), req.GetEndpointId(), &Endpoint{Address: in.GetAddress(), Port: in.GetPort(),
		Annotations: in.GetAnnotations(), Network: in.GetNetwork()})
	if err != nil {
		return nil, err
	}
	return v1Endpoint(e), nil
}

func (a *V1) ListEndpoints(_ context.Context, req *sdpb.ListEndpointsRequest) (*sdpb.ListEndpointsResponse, error) {
	all, err := a.s.ListEndpoints(req.GetParent())
	if err != nil {
		return nil, err
	}
	items, err := listOf(all, "filter", req.GetFilter(), req.GetOrderBy(), []string{"name", "address", "port"},
		func(e *Endpoint) record { return epRecord(e, "annotations") })
	if err != nil {
		return nil, err
	}
	page, next, err := pageOf("v1/endpoints|"+req.GetParent()+"|"+req.GetFilter()+"|"+req.GetOrderBy(), items, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	out := &sdpb.ListEndpointsResponse{NextPageToken: next}
	for _, e := range page {
		out.Endpoints = append(out.Endpoints, v1Endpoint(e))
	}
	return out, nil
}

func (a *V1) GetEndpoint(_ context.Context, req *sdpb.GetEndpointRequest) (*sdpb.Endpoint, error) {
	e, err := a.s.GetEndpoint(req.GetName())
	if err != nil {
		return nil, err
	}
	return v1Endpoint(e), nil
}

func (a *V1) UpdateEndpoint(_ context.Context, req *sdpb.UpdateEndpointRequest) (*sdpb.Endpoint, error) {
	in := req.GetEndpoint()
	if in == nil {
		return nil, apierror.InvalidArgument("endpoint is required")
	}
	e, err := a.s.UpdateEndpoint(&Endpoint{Name: in.GetName(), Address: in.GetAddress(), Port: in.GetPort(), Annotations: in.GetAnnotations(),
		Network: in.GetNetwork()}, maskPaths(req.GetUpdateMask(), "annotations"))
	if err != nil {
		return nil, err
	}
	return v1Endpoint(e), nil
}

func (a *V1) DeleteEndpoint(_ context.Context, req *sdpb.DeleteEndpointRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, a.s.DeleteEndpoint(req.GetName())
}

func (a *V1) GetIamPolicy(_ context.Context, req *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return a.s.getIamPolicy(req)
}

func (a *V1) SetIamPolicy(_ context.Context, req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	return a.s.setIamPolicy(req)
}

func (a *V1) TestIamPermissions(_ context.Context, req *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	return a.s.testIamPermissions(req)
}

func (l *V1Lookup) ResolveService(_ context.Context, req *sdpb.ResolveServiceRequest) (*sdpb.ResolveServiceResponse, error) {
	v, eps, err := l.s.Resolve(req.GetName())
	if err != nil {
		return nil, err
	}
	eps, err = listOf(eps, "endpoint_filter", req.GetEndpointFilter(), "", []string{"name"}, func(e *Endpoint) record { return epRecord(e, "annotations") })
	if err != nil {
		return nil, err
	}
	if n := resolveLimit(req.GetMaxEndpoints()); len(eps) > n {
		eps = eps[:n]
	}
	out := v1Service(v)
	for _, e := range eps {
		out.Endpoints = append(out.Endpoints, v1Endpoint(e))
	}
	return &sdpb.ResolveServiceResponse{Service: out}, nil
}
