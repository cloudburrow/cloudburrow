package workstations

import (
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// snake is a field mask path in proto (snake_case) form: the JSON API's
// lowerCamelCase paths are accepted too.
func snake(path string) string {
	var b strings.Builder
	for _, r := range path {
		if unicode.IsUpper(r) {
			b.WriteByte('_')
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// applyMask copies the fields paths name from src to dst. Each path must be
// one of allowed (or a field under one); any other is INVALID_ARGUMENT,
// naming why when immutable says so.
func applyMask(dst, src proto.Message, paths []string, allowed []string, immutable map[string]bool) error {
	if len(paths) == 0 {
		return apierror.InvalidArgument("update_mask is required")
	}
	for _, raw := range paths {
		p := snake(strings.TrimSpace(raw))
		if p == "*" {
			return apierror.InvalidArgument("update_mask %q is not supported: name each field to update", raw)
		}
		ok := false
		for _, a := range allowed {
			if p == a || strings.HasPrefix(p, a+".") {
				ok = true
				break
			}
		}
		if !ok {
			for imm := range immutable {
				if p == imm || strings.HasPrefix(p, imm+".") || strings.HasPrefix(imm, p+".") {
					return apierror.InvalidArgument("field %q is immutable", raw)
				}
			}
			return apierror.InvalidArgument("update_mask path %q is not a field that can be updated", raw)
		}
		if err := copyPath(dst.ProtoReflect(), src.ProtoReflect(), strings.Split(p, ".")); err != nil {
			return apierror.InvalidArgument("update_mask path %q: %v", raw, err)
		}
	}
	return nil
}

type maskError string

func (e maskError) Error() string { return string(e) }

func copyPath(dst, src protoreflect.Message, parts []string) error {
	fd := dst.Descriptor().Fields().ByName(protoreflect.Name(parts[0]))
	if fd == nil {
		return maskError("no field " + parts[0])
	}
	if len(parts) == 1 {
		if src.Has(fd) {
			dst.Set(fd, src.Get(fd))
		} else {
			dst.Clear(fd)
		}
		return nil
	}
	if fd.Message() == nil || fd.IsList() || fd.IsMap() {
		return maskError(parts[0] + " has no fields")
	}
	if !src.Has(fd) {
		if dst.Has(fd) {
			return copyPath(dst.Mutable(fd).Message(), src.Get(fd).Message(), parts[1:])
		}
		return nil
	}
	return copyPath(dst.Mutable(fd).Message(), src.Get(fd).Message(), parts[1:])
}
