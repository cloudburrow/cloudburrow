package datastream

import (
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// protoName is a field mask path segment's proto name: camelCase (the
// JSON form) becomes snake_case.
func protoName(s string) protoreflect.Name {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsUpper(r) {
			b.WriteByte('_')
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return protoreflect.Name(b.String())
}

// applyPath copies the field path names from src to dst (a oneof member
// replaces its siblings); its first segment must be one of allowed.
func applyPath(dst, src proto.Message, path string, allowed []string) error {
	segs := strings.Split(path, ".")
	top := string(protoName(segs[0]))
	ok := false
	for _, a := range allowed {
		if a == top {
			ok = true
			break
		}
	}
	if !ok {
		return apierror.InvalidArgument("update_mask path %q is not a field that can be updated", path)
	}
	d, s := dst.ProtoReflect(), src.ProtoReflect()
	for i, seg := range segs {
		fd := d.Descriptor().Fields().ByName(protoName(seg))
		if fd == nil {
			return apierror.InvalidArgument("update_mask path %q names no field", path)
		}
		if i == len(segs)-1 {
			if s.Has(fd) {
				d.Set(fd, s.Get(fd))
			} else {
				d.Clear(fd)
			}
			return nil
		}
		if fd.Message() == nil || fd.IsList() || fd.IsMap() {
			return apierror.InvalidArgument("update_mask path %q goes below a field that is not a message", path)
		}
		if !s.Has(fd) {
			// The request leaves the parent unset: the field is cleared.
			if d.Has(fd) {
				sub := d.Mutable(fd).Message()
				return clearPath(sub, segs[i+1:], path)
			}
			return nil
		}
		d = d.Mutable(fd).Message()
		s = s.Get(fd).Message()
	}
	return nil
}

func clearPath(m protoreflect.Message, segs []string, path string) error {
	for i, seg := range segs {
		fd := m.Descriptor().Fields().ByName(protoName(seg))
		if fd == nil {
			return apierror.InvalidArgument("update_mask path %q names no field", path)
		}
		if i == len(segs)-1 {
			m.Clear(fd)
			return nil
		}
		if !m.Has(fd) {
			return nil
		}
		m = m.Mutable(fd).Message()
	}
	return nil
}
