package redisadmin

import (
	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Instance tags (#2457). Memorystore for Redis' Instance.tags (input only,
// immutable; redis.googleapis.com v1 and v1beta1 discovery, revision
// 20261016) are "Resource Manager tags to bind to this instance" (the
// field's own description): a map of tag keys, {parent ID}/{short name} or
// tagKeys/{ID}, to their values, a short name or tagValues/{ID}. So a
// create binds them in Resource Manager, on the instance's full resource
// name //redis.googleapis.com/projects/P/locations/L/instances/I, where
// ListTagBindings and ListEffectiveTags read them, as Filestore's and
// Secret Manager's tags at creation are; a key or value that does not
// exist refuses the create (INVALID_ARGUMENT) before anything is made, and
// a delete removes the bindings with the instance. Get answers no tags,
// the field being input only. Memorystore for Valkey's Instance has no
// tags field (memorystore.googleapis.com v1 and v1beta, read 2026-12-03),
// so it binds none.

// RedisFullResourcePrefix is the service part of an instance's full name.
const RedisFullResourcePrefix = "//redis.googleapis.com/"

// TagBinder binds tags through Resource Manager.
type TagBinder interface {
	// BindTags binds each key's value to resource, a full resource name;
	// with validateOnly it only checks that it could.
	BindTags(resource string, tags map[string]string, validateOnly bool) error
	// UnbindTags removes every binding on resource.
	UnbindTags(resource string) error
}

// SetTags makes a create's tags Resource Manager's tag bindings, through
// the binder tags() returns, read at each call; nil, or nil from it,
// refuses tags (UNIMPLEMENTED), the instance not being made without them.
func (s *Server) SetTags(tags func() TagBinder) { s.tags = tags }

func (s *Server) tagBinder() TagBinder {
	if s.tags == nil {
		return nil
	}
	return s.tags()
}

// checkInstanceTags checks that a new instance's tags can be bound.
func (s *Server) checkInstanceTags(name string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	b := s.tagBinder()
	if b == nil {
		return apierror.Unimplemented("tags need Resource Manager's tag bindings, which this instance does not serve; " +
			"the instance would be made without its tags, so the request is refused")
	}
	return b.BindTags(RedisFullResourcePrefix+name, tags, true)
}

// bindInstanceTags binds a made instance's tags.
func (s *Server) bindInstanceTags(name string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	b := s.tagBinder()
	if b == nil {
		return apierror.Unimplemented("tags need Resource Manager's tag bindings, which this instance does not serve")
	}
	return b.BindTags(RedisFullResourcePrefix+name, tags, false)
}

// unbindInstanceTags drops a deleted instance's bindings.
func (s *Server) unbindInstanceTags(name string) {
	if b := s.tagBinder(); b != nil {
		_ = b.UnbindTags(RedisFullResourcePrefix + name)
	}
}
