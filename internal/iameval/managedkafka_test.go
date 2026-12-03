package iameval

import (
	"slices"
	"strings"
	"testing"

	_ "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	_ "cloud.google.com/go/managedkafka/schemaregistry/apiv1/schemaregistrypb"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/cloudburrow/cloudburrow/internal/iamroles"
)

// TestManagedKafkaTable (#2358 round 6): every method of the three
// services has a row, naming a string request field it has and a
// permission Google's index names.
func TestManagedKafkaTable(t *testing.T) {
	names := iamroles.Names()
	n := 0
	for name, svc := range Services {
		if svc != ManagedKafka {
			continue
		}
		n++
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
		if err != nil {
			t.Fatalf("no service %s", name)
		}
		ms := d.(protoreflect.ServiceDescriptor).Methods()
		for i := 0; i < ms.Len(); i++ {
			full := "/" + name + "/" + string(ms.Get(i).Name())
			m, ok := ManagedKafka.Methods[full]
			if !ok {
				t.Errorf("%s has no row", full)
				continue
			}
			if _, ok := slices.BinarySearch(names, m.Permission); !ok {
				t.Errorf("%s: %s is not in Google's permission index", full, m.Permission)
			}
			if !hasPath(ms.Get(i).Input(), strings.Split(m.Field, ".")) {
				t.Errorf("%s: request has no string field %s", full, m.Field)
			}
		}
	}
	if n != 3 || len(ManagedKafka.Methods) != 62 {
		t.Errorf("%d services, %d rows; want 3 and 62", n, len(ManagedKafka.Methods))
	}
}
