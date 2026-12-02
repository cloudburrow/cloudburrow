package sqladmin

import (
	"encoding/json"
	"fmt"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Tags at creation (#1524). DatabaseInstance.tags is "Input only.
// Immutable. Tag keys and tag values that are bound to this instance",
// each key a namespaced name ("123/environment") or a permanent ID and
// each value a short name or ID (the v1 reference), and `gcloud sql
// instances create --tags=tagKeys/1234=tagValues/5678` sends it
// (https://docs.cloud.google.com/sql/docs/mysql/manage-tags, read
// 2026-11-30). The bindings are Resource Manager's, on the instance's full
// resource name, //sqladmin.googleapis.com/projects/PROJECT/instances/NAME,
// so `gcloud resource-manager tags bindings list --parent=... --location=`
// and ListEffectiveTags read them, and they can be attached and detached
// there afterwards. instances.get returns no tags, the field being input
// only, and the instance's bindings go when it is deleted.

// FullResourcePrefix is the service part of an instance's full resource
// name.
const FullResourcePrefix = "//sqladmin.googleapis.com/"

// TagBinder binds tags through Resource Manager.
type TagBinder interface {
	// BindTags binds each key's value to resource, a full resource name;
	// with validateOnly it only checks that it could.
	BindTags(resource string, tags map[string]string, validateOnly bool) error
	// UnbindTags removes every binding on resource.
	UnbindTags(resource string) error
}

// SetTagBinder serves DatabaseInstance.tags through b, a function since
// Resource Manager's registry opens after the Admin API is built. Without
// it, an instance with tags is refused 501.
func (s *Server) SetTagBinder(b func() TagBinder) {
	s.emu.Lock()
	defer s.emu.Unlock()
	s.tags = b
}

func (s *Server) tagBinder() TagBinder {
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.tags == nil {
		return nil
	}
	return s.tags()
}

// InstanceResourceName is an instance's full resource name, the parent of
// its tag bindings.
func InstanceResourceName(project, instance string) string {
	return FullResourcePrefix + "projects/" + project + "/instances/" + instance
}

// instanceTags is a request's tags, nil when it has none.
func instanceTags(whole map[string]any) (map[string]string, error) {
	v, ok := whole["tags"]
	if !ok || v == nil {
		return nil, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, Errorf(http.StatusBadRequest, "Invalid value for tags: it is a map from tag keys to tag values.")
	}
	out := make(map[string]string, len(m))
	for k, x := range m {
		str, ok := x.(string)
		if !ok || k == "" || str == "" {
			b, _ := json.Marshal(x)
			return nil, Errorf(http.StatusBadRequest, "Invalid value for tags[%q]: %s.", k, b)
		}
		out[k] = str
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// checkTags checks a new instance's tags against Resource Manager before
// the instance is kept: an unknown key or value, or a value of another
// key, refuses the insert.
func (s *Server) checkTags(project, name string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	b := s.tagBinder()
	if b == nil {
		return unimplemented("tags", "they are Resource Manager's tag bindings, and this instance does not serve "+
			"Resource Manager; the instance would be made without them")
	}
	if err := b.BindTags(InstanceResourceName(project, name), tags, true); err != nil {
		return grpcAnswer("Invalid tags", err)
	}
	return nil
}

// bindTags binds a kept instance's tags.
func (s *Server) bindTags(project, name string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	b := s.tagBinder()
	if b == nil {
		return unimplemented("tags", "Resource Manager is not served")
	}
	if err := b.BindTags(InstanceResourceName(project, name), tags, false); err != nil {
		return grpcAnswer("Invalid tags", err)
	}
	return nil
}

// unbindTags drops a deleted instance's bindings.
func (s *Server) unbindTags(project, name string) {
	if b := s.tagBinder(); b != nil {
		_ = b.UnbindTags(InstanceResourceName(project, name))
	}
}

// tagsImmutable refuses tags on instances.patch and update: the field is
// immutable, and bindings are changed through Resource Manager.
// UNVERIFIED (re-read 2026-11-30, manage-tags): the wording; the reference
// documents the field as immutable.
func tagsImmutable(whole map[string]any) error {
	if v, ok := whole["tags"]; ok && !notSet(v) {
		return Errorf(http.StatusBadRequest, "Invalid request: tags is immutable: it is set by instances.insert; attach and "+
			"detach tags with Resource Manager's tag bindings (gcloud resource-manager tags bindings create --parent=%sprojects/PROJECT/instances/INSTANCE).",
			FullResourcePrefix)
	}
	return nil
}

// grpcAnswer is the answer for another service's gRPC error, its status
// kept and its message prefixed by what.
func grpcAnswer(what string, err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	codeOf := map[codes.Code]struct {
		http int
		name string
	}{
		codes.InvalidArgument: {http.StatusBadRequest, "INVALID_ARGUMENT"}, codes.FailedPrecondition: {http.StatusBadRequest, "FAILED_PRECONDITION"},
		codes.NotFound: {http.StatusNotFound, "NOT_FOUND"}, codes.PermissionDenied: {http.StatusForbidden, "PERMISSION_DENIED"},
		codes.ResourceExhausted: {http.StatusTooManyRequests, "RESOURCE_EXHAUSTED"}, codes.AlreadyExists: {http.StatusConflict, "ALREADY_EXISTS"},
		codes.Unimplemented: {http.StatusNotImplemented, "UNIMPLEMENTED"}, codes.Unavailable: {http.StatusServiceUnavailable, "UNAVAILABLE"},
	}
	c, ok := codeOf[st.Code()]
	if !ok {
		c.http, c.name = http.StatusInternalServerError, "INTERNAL"
	}
	return &apiError{code: c.http, status: c.name, msg: fmt.Sprintf("%s: %s", what, st.Message())}
}
