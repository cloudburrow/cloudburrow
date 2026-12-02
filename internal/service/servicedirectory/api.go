package servicedirectory

import (
	"context"
	"strconv"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/paging"
)

// What the two versions share: records for the filters, paging in the
// order_by's order, the IAM methods and ResolveService's limits.

func nsRecord(n *Namespace) record {
	return record{strs: map[string]string{"name": n.Name}, maps: map[string]map[string]string{"labels": n.Labels}}
}

// svcRecord reads a service; annotations is the version's word for them
// (annotations in v1, metadata in v1beta1).
func svcRecord(v *Service, annotations string) record {
	return record{strs: map[string]string{"name": v.Name}, maps: map[string]map[string]string{annotations: v.Annotations}}
}

func epRecord(e *Endpoint, annotations string) record {
	return record{strs: map[string]string{"name": e.Name, "address": e.Address},
		ints: map[string]int64{"port": int64(e.Port)}, maps: map[string]map[string]string{annotations: e.Annotations}}
}

// pageOf pages items, already filtered and ordered, by offset: the token
// names its listing (scope), so one from another listing is refused.
func pageOf[T any](scope string, items []T, token string, size int32) ([]T, string, error) {
	start := 0
	if token != "" {
		after, err := paging.DecodeToken(scope, token)
		if err != nil {
			return nil, "", apierror.InvalidArgument("invalid page_token")
		}
		n, err := strconv.Atoi(after)
		if err != nil || n < 0 {
			return nil, "", apierror.InvalidArgument("invalid page_token")
		}
		start = n
	}
	if size < 0 {
		return nil, "", apierror.InvalidArgument("page_size must not be negative")
	}
	n := int(size)
	if n == 0 {
		n = DefaultPageSize
	}
	if n > paging.MaxPageSize {
		n = paging.MaxPageSize
	}
	if start >= len(items) {
		return nil, "", nil
	}
	end := start + n
	next := ""
	if end < len(items) {
		next = paging.EncodeToken(scope, strconv.Itoa(end))
	} else {
		end = len(items)
	}
	return items[start:end], next, nil
}

// listOf filters and orders items for a list or ResolveService.
func listOf[T any](items []T, filterField, filterSrc, orderBy string, orderFields []string, rec func(T) record) ([]T, error) {
	f, err := compileFilter(filterField, filterSrc, "port")
	if err != nil {
		return nil, err
	}
	keys, err := compileOrder(orderBy, orderFields...)
	if err != nil {
		return nil, err
	}
	var out []T
	for _, it := range items {
		if f.match(rec(it)) {
			out = append(out, it)
		}
	}
	sortRecords(out, keys, rec)
	return out, nil
}

// maskPaths are a FieldMask's paths, with the version's word for
// annotations made the store's.
func maskPaths(m *fieldmaskpb.FieldMask, annotations string) []string {
	var out []string
	for _, p := range m.GetPaths() {
		if p == annotations {
			p = "annotations"
		}
		out = append(out, p)
	}
	return out
}

// resolveLimit is ResolveService's max_endpoints as Google applies it.
func resolveLimit(n int32) int {
	switch {
	case n < 1:
		return DefaultResolveEndpoints
	case n > MaxResolveEndpoints:
		return MaxResolveEndpoints
	}
	return int(n)
}

func (s *Server) getIamPolicy(req *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	cur, err := s.Policy(req.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(cur, req.GetOptions())
}

func (s *Server) setIamPolicy(req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	next, err := s.SetPolicy(req.GetResource(), func(cur *iampolicy.Stored) (iampolicy.Stored, error) {
		// Service Directory is not among "Services that allow conditions"
		// (docs.cloud.google.com/iam/docs/resource-types-with-conditional-roles,
		// read 2026-12-01): a conditional binding is refused.
		return iampolicy.Set(cur, req)
	})
	if err != nil {
		return nil, err
	}
	return next.Proto(), nil
}

func (s *Server) testIamPermissions(req *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	if err := s.CheckResource(req.GetResource()); err != nil {
		return nil, err
	}
	return iampolicy.Permissions(req), nil
}

// GetIamPolicy is a namespace's or a service's policy, for the IAM
// enforcer, which reads resource policies through it.
func (s *Server) GetIamPolicy(_ context.Context, req *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return s.getIamPolicy(req)
}
